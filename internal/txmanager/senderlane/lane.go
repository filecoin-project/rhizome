// Package senderlane owns outstanding EVM transaction reservations and the
// consumed nonce floor for each chain and sender.
package senderlane

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

//go:embed schema.sql
var schema string

// Install installs the lane as part of the caller's baseline transaction.
func Install(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, schema, pgx.QueryExecModeSimpleProtocol)
	return err
}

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
func Ensure(ctx context.Context, tx pgx.Tx, chainID, sender string) error {
	_, err := tx.Exec(ctx, `INSERT INTO rhizome_senders (chain_id, sender)
		VALUES ($1::text::numeric, $2) ON CONFLICT DO NOTHING`, chainID, sender)
	return err
}

// ProofHolderSQL selects the current proof owner ID by chain and sender ($1
// and $2). Embed it in a read of proof state to use the same database snapshot.
const ProofHolderSQL = `SELECT holder_id FROM rhizome_senders
	WHERE chain_id = $1::text::numeric AND sender = $2 AND holder_kind = 'proof'`

// Locked is a sender lane held for the duration of a caller's transaction.
// Mutations must run under the caller's work fence and in the transaction
// that records the corresponding work transition.
type Locked struct {
	tx              pgx.Tx
	chainID, sender string
	floor           uint64
	owner           Owner
}

func Lock(ctx context.Context, tx pgx.Tx, chainID, sender string) (*Locked, error) {
	lane := Locked{tx: tx, chainID: chainID, sender: sender}
	var floor, kind *string
	// NO KEY UPDATE permits other work to reference this lane while it is held.
	if err := tx.QueryRow(ctx, `SELECT next_nonce::text, holder_kind, holder_id
		FROM rhizome_senders WHERE chain_id = $1::text::numeric AND sender = $2 FOR NO KEY UPDATE`,
		chainID, sender).Scan(&floor, &kind, &lane.owner.ID); err != nil {
		return nil, err
	}
	if floor != nil {
		n, err := strconv.ParseUint(*floor, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("read sender nonce floor: %w", err)
		}
		lane.floor = n
	}
	if kind != nil {
		lane.owner.Kind = Kind(*kind)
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
	_, err := l.tx.Exec(ctx, `UPDATE rhizome_senders SET holder_kind = $3, holder_id = $4
		WHERE chain_id = $1::text::numeric AND sender = $2`, l.chainID, l.sender, owner.Kind, owner.ID)
	if err == nil {
		l.owner = owner
	}
	return nonce, err
}

// Consume retires an included owner's reservation and records the next nonce
// floor. A historical attempt can be included again after a reorg, but it
// already advanced the floor and must not clear the current holder.
func (l *Locked) Consume(ctx context.Context, owner Owner, nonce string) error {
	if l.owner != owner {
		return nil
	}
	n, err := strconv.ParseUint(nonce, 10, 64)
	if err != nil {
		return fmt.Errorf("read assigned sender nonce: %w", err)
	}
	_, err = l.tx.Exec(ctx, `UPDATE rhizome_senders SET next_nonce = greatest(next_nonce, $3::text::numeric + 1),
		holder_kind = NULL, holder_id = NULL WHERE chain_id = $1::text::numeric AND sender = $2`, l.chainID, l.sender, nonce)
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
	_, err := l.tx.Exec(ctx, `UPDATE rhizome_senders SET holder_kind = NULL, holder_id = NULL
		WHERE chain_id = $1::text::numeric AND sender = $2`, l.chainID, l.sender)
	if err == nil {
		l.owner = Owner{}
	}
	return err
}
