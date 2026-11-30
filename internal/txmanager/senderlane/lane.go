// Package senderlane owns outstanding EVM transaction reservations and the
// consumed nonce floor for each chain and sender.
package senderlane

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/filecoin-project/rhizome/internal/db"
	"github.com/filecoin-project/rhizome/internal/db/sender"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var (
	ErrBusy      = errors.New("sender has an outstanding reservation")
	ErrExhausted = errors.New("sender nonce exhausted")
)

type Kind string

const (
	Admission Kind = "admission"
	Proof     Kind = "proof"
)

type Owner struct {
	Kind Kind
	ID   pgtype.UUID
}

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
	owner           Owner
}

func Lock(ctx context.Context, tx pgx.Tx, chainID, address string) (*Locked, error) {
	lane := Locked{queries: *sender.New(tx), chainID: chainID, sender: address}
	row, err := lane.queries.LockLane(ctx, sender.LockLaneParams{ChainID: chainID, Sender: address})
	if err != nil {
		return nil, err
	}
	lane.owner.ID = row.HolderID
	if row.NonceFloor.Valid {
		n, err := db.NumericToUint64(row.NonceFloor)
		if err != nil {
			return nil, fmt.Errorf("read sender nonce floor: %w", err)
		}
		lane.floor = n
	}
	if row.HolderKind.Valid {
		lane.owner.Kind = Kind(row.HolderKind.String)
	}
	return &lane, nil
}

// Reserve assigns a fresh nonce. Work that already has an assigned nonce
// replays that assignment without trying to acquire the lane again.
func (l *Locked) Reserve(ctx context.Context, owner Owner, chainNext uint64) (uint64, error) {
	if l.owner.ID.Valid {
		return 0, ErrBusy
	}
	nonce := max(chainNext, l.floor)
	if nonce == math.MaxUint64 {
		return nonce, ErrExhausted
	}
	kind := pgtype.Text{String: string(owner.Kind), Valid: true}
	err := l.queries.ReserveLane(ctx, sender.ReserveLaneParams{
		ChainID: l.chainID, Sender: l.sender, HolderKind: kind, HolderID: owner.ID,
	})
	if err == nil {
		l.owner = owner
	}
	return nonce, err
}

// Consume retires an included owner's reservation and records the next nonce
// floor. A historical attempt can be included again after a reorg, but it
// already advanced the floor and must not clear the current holder.
func (l *Locked) Consume(ctx context.Context, owner Owner, nonce pgtype.Numeric) error {
	if l.owner != owner {
		return nil
	}
	n, err := db.NumericToUint64(nonce)
	if err != nil {
		return fmt.Errorf("read assigned sender nonce: %w", err)
	}
	err = l.queries.ConsumeLane(ctx, sender.ConsumeLaneParams{ChainID: l.chainID, Sender: l.sender, Nonce: nonce})
	if err == nil {
		l.owner = Owner{}
		l.floor = max(l.floor, n+1)
	}
	return err
}

// Release retires an owner that definitely did not escape without advancing
// the floor. No other owner may be released, including one of a different kind.
func (l *Locked) Release(ctx context.Context, owner Owner) error {
	if l.owner != owner {
		return nil
	}
	err := l.queries.ReleaseLane(ctx, sender.ReleaseLaneParams{ChainID: l.chainID, Sender: l.sender})
	if err == nil {
		l.owner = Owner{}
	}
	return err
}
