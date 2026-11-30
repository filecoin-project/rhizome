// Package store persists upload routing, accepted admissions, and transaction work.
package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/filecoin-project/rhizome/internal/db/admission"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound   = errors.New("store: not found")
	ErrConflict   = errors.New("store: conflicting request")
	ErrLostClaim  = errors.New("store: work claim expired or superseded")
	ErrSenderBusy = senderlane.ErrBusy
	ErrInvalid    = errors.New("store: invalid input or transition")
)

type Store struct {
	pool *pgxpool.Pool
	q    *admission.Queries
}

func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool, q: admission.New(pool)} }

func (s *Store) begin(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, fn)
}

type UploadConstraints struct {
	PieceCID string
	Size     *uint64
}

func (c UploadConstraints) equal(other UploadConstraints) bool {
	if c.PieceCID != other.PieceCID {
		return false
	}
	if c.Size == nil || other.Size == nil {
		return c.Size == other.Size
	}
	return *c.Size == *other.Size
}

type Upload struct {
	ID, Client, IdempotencyKey string
	ProviderID                 ProviderID
	Route                      ProviderRoute
	Constraints                UploadConstraints
}

func (s *Store) CreateUpload(ctx context.Context, client, idempotencyKey string, providerID ProviderID, route ProviderRoute, constraints UploadConstraints) (Upload, error) {
	if client == "" || providerID == "" || route.ServiceURL == "" || route.RetrievalURL == "" {
		return Upload{}, fmt.Errorf("%w: client, provider and route are required", ErrInvalid)
	}
	var size pgtype.Int8
	if constraints.Size != nil {
		if *constraints.Size > math.MaxInt64 {
			return Upload{}, fmt.Errorf("upload piece size %d exceeds PostgreSQL bigint", *constraints.Size)
		}
		size = pgtype.Int8{Int64: int64(*constraints.Size), Valid: true}
	}
	upload, err := readUpload(s.q.CreateUpload(ctx, admission.CreateUploadParams{
		Client: client, IdempotencyKey: idempotencyKey, ProviderID: string(providerID),
		ServiceUrl: route.ServiceURL, RetrievalUrl: route.RetrievalURL,
		PieceCid: constraints.PieceCID, PieceSize: size,
	}))
	if !errors.Is(err, ErrNotFound) {
		return upload, err
	}

	// Use a new statement snapshot after a concurrent winner commits.
	upload, err = readUpload(s.q.UploadByKey(ctx, admission.UploadByKeyParams{Client: client, IdempotencyKey: idempotencyKey}))
	if err == nil && !upload.Constraints.equal(constraints) {
		return Upload{}, ErrConflict
	}
	return upload, err
}

func (s *Store) GetUpload(ctx context.Context, client, id string) (Upload, error) {
	var uid pgtype.UUID
	if err := uid.Scan(id); err != nil {
		return Upload{}, ErrNotFound
	}
	return readUpload(s.q.UploadByID(ctx, admission.UploadByIDParams{Client: client, ID: uid}))
}

func readUpload(row admission.Upload, err error) (Upload, error) {
	if err != nil {
		return Upload{}, notFound(err)
	}
	upload := Upload{
		ID: row.ID.String(), Client: row.Client, ProviderID: ProviderID(row.ProviderID),
		IdempotencyKey: row.IdempotencyKey.String,
		Route:          ProviderRoute{ServiceURL: row.ServiceUrl, RetrievalURL: row.RetrievalUrl},
		Constraints:    UploadConstraints{PieceCID: row.PieceCid.String},
	}
	if row.PieceSize.Valid {
		size := uint64(row.PieceSize.Int64)
		upload.Constraints.Size = &size
	}
	return upload, nil
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func hexWord(s string, digits int) (string, error) {
	if len(s) == digits+2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		s = s[2:]
	}
	if len(s) != digits || strings.IndexFunc(s, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F')
	}) != -1 {
		return "", fmt.Errorf("%w: expected %d hex digits", ErrInvalid, digits)
	}
	return "0x" + strings.ToLower(s), nil
}

func uint256(s string) (string, error) {
	if len(s) == 0 || len(s) > 78 || strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) != -1 {
		return "", fmt.Errorf("%w: expected unsigned 256-bit decimal", ErrInvalid)
	}
	const maxUint256 = "115792089237316195423570985008687907853269984665640564039457584007913129639935"
	if len(s) == len(maxUint256) && s > maxUint256 {
		return "", fmt.Errorf("%w: decimal exceeds 256 bits", ErrInvalid)
	}
	s = strings.TrimLeft(s, "0")
	if s == "" {
		return "0", nil
	}
	return s, nil
}
