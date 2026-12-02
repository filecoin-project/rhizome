// Package clientservice owns client admission, upload routing, and membership.
package clientservice

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/filecoin-project/rhizome/internal/clientservice/internal/admission"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound = errors.New("store: not found")
	ErrConflict = errors.New("store: conflicting request")
	ErrInvalid  = errors.New("store: invalid input or transition")
)

// Storage applies protection demand inside a Client-owned local transaction.
type Storage interface {
	LockPieces(context.Context, pgx.Tx, []string) error
	ApplyInterests(context.Context, pgx.Tx, []storage.Interest) error
}

type Store struct {
	pool         *pgxpool.Pool
	q            *admission.Queries
	transactions *txmanager.Store
	storage      Storage
}

func NewStore(pool *pgxpool.Pool, transactions *txmanager.Store, backend Storage) *Store {
	if backend == nil {
		panic("store: admission requires Storage")
	}
	return &Store{pool: pool, q: admission.New(pool), transactions: transactions, storage: backend}
}

func (s *Store) begin(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, fn)
}

type UploadConstraints struct {
	PieceCID         string
	Size             *uint64
	MaxSize          uint64
	CreationDeadline time.Time
}

type Upload struct {
	ID, Client  string
	ProviderID  ProviderID
	Route       ProviderRoute
	Constraints UploadConstraints
}

// Deployment identifies a client-facing FWSS authorization namespace.
type Deployment struct {
	ChainID int64
	FWSS    string
}

func (d Deployment) normalize() (Deployment, error) {
	if d.ChainID <= 0 {
		return d, fmt.Errorf("%w: chain ID must be positive", ErrInvalid)
	}
	var err error
	d.FWSS, err = hexWord(d.FWSS, 40)
	return d, err
}

// RequiredDeployment identifies the client, selector, and admission payee
// retained by an upload or accepted admission. Uploads have no payee.
type RequiredDeployment struct {
	Deployment
	Client, Payee string
}

// RequiredDeployments returns bindings needed to recover accepted operations
// or use retained uploads after a restart. A creation deadline does not expire
// an upload whose provider resource was already created.
func (s *Store) RequiredDeployments(ctx context.Context) ([]RequiredDeployment, error) {
	rows, err := s.pool.Query(ctx, `SELECT chain_id, fwss, client, payee FROM client_admissions
		UNION SELECT chain_id, fwss, client, '' FROM client_uploads`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var deployments []RequiredDeployment
	for rows.Next() {
		var d RequiredDeployment
		if err := rows.Scan(&d.ChainID, &d.FWSS, &d.Client, &d.Payee); err != nil {
			return nil, err
		}
		deployments = append(deployments, d)
	}
	return deployments, rows.Err()
}

func (s *Store) CreateDeploymentUpload(ctx context.Context, deployment Deployment, client string, providerID ProviderID,
	route ProviderRoute, constraints UploadConstraints) (Upload, error) {
	deployment, err := deployment.normalize()
	if err != nil {
		return Upload{}, err
	}
	if route.CreationURL == "" || constraints.CreationDeadline.IsZero() || constraints.MaxSize == 0 {
		return Upload{}, fmt.Errorf("%w: scoped upload needs creation URL, deadline and size limit", ErrInvalid)
	}
	if constraints.Size != nil && *constraints.Size > constraints.MaxSize {
		return Upload{}, fmt.Errorf("%w: piece exceeds upload size limit", ErrInvalid)
	}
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
	return readUpload(s.q.CreateUpload(ctx, admission.CreateUploadParams{
		Client: client, ChainID: deployment.ChainID, Fwss: deployment.FWSS, ProviderID: string(providerID),
		ServiceUrl: route.ServiceURL, RetrievalUrl: route.RetrievalURL, CreationUrl: route.CreationURL,
		CreationDeadline: timestamp(constraints.CreationDeadline), MaxSize: constraints.MaxSize,
		PieceCid: constraints.PieceCID, PieceSize: size,
	}))
}

func (s *Store) GetDeploymentUpload(ctx context.Context, deployment Deployment, client, id string) (Upload, error) {
	deployment, err := deployment.normalize()
	if err != nil {
		return Upload{}, ErrNotFound
	}
	var uid pgtype.UUID
	if err := uid.Scan(id); err != nil {
		return Upload{}, ErrNotFound
	}
	return readUpload(s.q.UploadByID(ctx, admission.UploadByIDParams{Client: client, ID: uid, ChainID: deployment.ChainID, Fwss: deployment.FWSS}))
}

func readUpload(row admission.ClientUpload, err error) (Upload, error) {
	if err != nil {
		return Upload{}, notFound(err)
	}
	upload := Upload{
		ID: row.ID.String(), Client: row.Client, ProviderID: ProviderID(row.ProviderID),
		Route:       ProviderRoute{ServiceURL: row.ServiceUrl, RetrievalURL: row.RetrievalUrl, CreationURL: row.CreationUrl},
		Constraints: UploadConstraints{PieceCID: row.PieceCid.String, CreationDeadline: row.CreationDeadline.Time, MaxSize: row.MaxSize},
	}
	if row.PieceSize.Valid {
		size := uint64(row.PieceSize.Int64)
		upload.Constraints.Size = &size
	}
	return upload, nil
}

func timestamp(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t, Valid: true}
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
