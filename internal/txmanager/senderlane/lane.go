// Package senderlane owns outstanding EVM transaction reservations and the
// consumed nonce floor for each chain and sender.
package senderlane

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/txmanager/internal/sender"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var (
	ErrBusy      = errors.New("sender has an outstanding reservation")
	ErrExhausted = errors.New("sender nonce exhausted")
)

// Ensure installs a lane key that work records can reference without reserving it.
func Ensure(ctx context.Context, tx pgx.Tx, chainID, address string) error {
	return sender.New(tx).EnsureLane(ctx, sender.EnsureLaneParams{ChainID: chainID, Sender: address})
}

// Locked is a sender lane held for the duration of a caller's transaction.
// Mutations must run under the caller's work fence and in the transaction
// that records the corresponding work transition.
type Locked struct {
	queries         sender.Queries
	chainID, sender string
	floor           uint64
	owner           pgtype.UUID
}

func Lock(ctx context.Context, tx pgx.Tx, chainID, address string) (*Locked, error) {
	lane := Locked{queries: *sender.New(tx), chainID: chainID, sender: address}
	row, err := lane.queries.LockLane(ctx, sender.LockLaneParams{ChainID: chainID, Sender: address})
	if err != nil {
		return nil, err
	}
	lane.owner = row.HolderID
	if row.NonceFloor.Valid {
		n, err := postgres.NumericToUint64(row.NonceFloor)
		if err != nil {
			return nil, fmt.Errorf("read sender nonce floor: %w", err)
		}
		lane.floor = n
	}
	return &lane, nil
}

// Reserve assigns a fresh nonce. Work that already has an assigned nonce
// replays that assignment without trying to acquire the lane again.
func (l *Locked) Reserve(ctx context.Context, owner pgtype.UUID, chainNext uint64) (uint64, error) {
	if l.owner.Valid {
		return 0, ErrBusy
	}
	nonce := max(chainNext, l.floor)
	if nonce == math.MaxUint64 {
		return nonce, ErrExhausted
	}
	err := l.queries.ReserveLane(ctx, sender.ReserveLaneParams{
		ChainID: l.chainID, Sender: l.sender, HolderID: owner,
	})
	if err == nil {
		l.owner = owner
	}
	return nonce, err
}

// Consume retires an included owner's reservation and records the next nonce
// floor. A historical attempt can be included again after a reorg, but it
// already advanced the floor and must not clear the current holder.
func (l *Locked) Consume(ctx context.Context, owner pgtype.UUID, nonce pgtype.Numeric) error {
	if l.owner != owner {
		return nil
	}
	n, err := postgres.NumericToUint64(nonce)
	if err != nil {
		return fmt.Errorf("read assigned sender nonce: %w", err)
	}
	err = l.queries.ConsumeLane(ctx, sender.ConsumeLaneParams{ChainID: l.chainID, Sender: l.sender, Nonce: nonce})
	if err == nil {
		l.owner = pgtype.UUID{}
		l.floor = max(l.floor, n+1)
	}
	return err
}

// Release retires an owner that definitely did not escape without advancing
// the floor. No other request's reservation may be released.
func (l *Locked) Release(ctx context.Context, owner pgtype.UUID) error {
	if l.owner != owner {
		return nil
	}
	err := l.queries.ReleaseLane(ctx, sender.ReleaseLaneParams{ChainID: l.chainID, Sender: l.sender})
	if err == nil {
		l.owner = pgtype.UUID{}
	}
	return err
}
