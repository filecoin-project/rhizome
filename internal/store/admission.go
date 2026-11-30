package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

type NonceKey struct {
	ChainID, FWSS, Payer, Nonce string
}

type Entry struct {
	UploadID, PieceCID string
}

type Call struct {
	ChainID, Sender, Target, Value string
	GasLimit                      uint64
	Data                          []byte
}

type Acceptance struct {
	Client, ClientDatasetID, RoutedDatasetID string
	AddNonce                                NonceKey
	CreateNonce                             *NonceKey
	// Binding is the canonical authorized meaning, excluding interchangeable
	// signatures and transport-only upload IDs. Call retains the exact first calldata.
	Binding []byte

	PreflightBlockHash   string
	PreflightBlockNumber uint64
	Entries              []Entry
	Call                 Call
}

type State string

const (
	StateAccepted  State = "accepted"
	StateSigned    State = "signed"
	StateSubmitted State = "submitted"
	StateConfirmed State = "confirmed"
	StateReverted  State = "reverted"
)

type Admission struct {
	ID string
	Acceptance
	State   State
	Signed  *SignedTx
	Receipt *Receipt
}

// FindByNonce returns the owner in the shared FWSS nonce space. It does not
// authenticate the caller or establish that a request is an equivalent replay.
func (s *Store) FindByNonce(ctx context.Context, key NonceKey) (Admission, error) {
	key, err := key.normalize()
	if err != nil {
		return Admission{}, err
	}
	return s.findByNonce(ctx, key)
}

func (s *Store) findByNonce(ctx context.Context, key NonceKey) (Admission, error) {
	return readAdmission(ctx, s.pool, `WHERE a.id = (
		SELECT admission_id FROM rhizome_fwss_nonce_claims
		WHERE chain_id = $1::text::numeric AND fwss = $2 AND payer = $3 AND nonce = $4::text::numeric
	)`, key.ChainID, key.FWSS, key.Payer, key.Nonce)
}

func (s *Store) LookupAcceptance(ctx context.Context, a Acceptance) (Admission, error) {
	a, err := a.normalize()
	if err != nil {
		return Admission{}, err
	}
	return s.lookupAcceptance(ctx, a)
}

func (s *Store) lookupAcceptance(ctx context.Context, a Acceptance) (Admission, error) {
	saved, err := s.findByNonce(ctx, a.AddNonce)
	if err != nil {
		return Admission{}, err
	}
	if saved.Client != a.Client || saved.ClientDatasetID != a.ClientDatasetID ||
		saved.RoutedDatasetID != a.RoutedDatasetID || saved.AddNonce != a.AddNonce ||
		!sameCreateNonce(saved.CreateNonce, a.CreateNonce) || !bytes.Equal(saved.Binding, a.Binding) ||
		saved.Call.ChainID != a.Call.ChainID || saved.Call.Target != a.Call.Target || saved.Call.Value != a.Call.Value ||
		len(saved.Entries) != len(a.Entries) {
		return Admission{}, ErrConflict
	}
	for i, entry := range saved.Entries {
		if entry.PieceCID != a.Entries[i].PieceCID {
			return Admission{}, ErrConflict
		}
	}
	return saved, nil
}

func sameCreateNonce(a, b *NonceKey) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Accept is database-only. Callers validate authority, admission policy, and
// source evidence before calling it. An equivalent replay retains the original intent.
func (s *Store) Accept(ctx context.Context, a Acceptance) (Admission, error) {
	a, err := a.normalize()
	if err != nil {
		return Admission{}, err
	}
	a.PreflightBlockHash, err = hexWord(a.PreflightBlockHash, 64)
	if err != nil {
		return Admission{}, err
	}
	if a.Call.GasLimit == 0 || len(a.Call.Data) == 0 {
		return Admission{}, fmt.Errorf("%w: accepted intent requires gas limit and calldata", ErrInvalid)
	}
	var id pgtype.UUID
	var admissionID string
	uploads := make([]pgtype.UUID, len(a.Entries))
	pieces := make([]string, len(a.Entries))
	for i, entry := range a.Entries {
		if err := uploads[i].Scan(entry.UploadID); err != nil {
			return Admission{}, ErrNotFound
		}
		pieces[i] = entry.PieceCID
	}
	err = s.begin(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO rhizome_senders (chain_id, sender)
			VALUES ($1::text::numeric, $2) ON CONFLICT DO NOTHING`, a.Call.ChainID, a.Call.Sender); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO rhizome_admissions
			(client, client_dataset_id, routed_dataset_id, binding, entry_count, chain_id, sender, target,
			 value, gas_limit, calldata, preflight_block_hash, preflight_block_number)
			VALUES ($1, $2::text::numeric, nullif($3, '')::numeric, $4, $5, $6::text::numeric, $7, $8,
			        $9::text::numeric, $10::text::numeric, $11, $12, $13::text::numeric)
			RETURNING id, id::text`, a.Client, a.ClientDatasetID, a.RoutedDatasetID, a.Binding, len(a.Entries), a.Call.ChainID,
			a.Call.Sender, a.Call.Target, a.Call.Value, strconv.FormatUint(a.Call.GasLimit, 10), a.Call.Data,
			a.PreflightBlockHash, strconv.FormatUint(a.PreflightBlockNumber, 10)).Scan(&id, &admissionID); err != nil {
			return err
		}
		if err := claimNonces(ctx, tx, id, a.AddNonce, a.CreateNonce); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO rhizome_entries (admission_id, client, entry_index, upload_id, piece_cid)
			SELECT $1, $2, n - 1, upload_id, piece_cid
			FROM unnest($3::uuid[], $4::text[]) WITH ORDINALITY AS e(upload_id, piece_cid, n)`, id, a.Client, uploads, pieces)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.ConstraintName == "rhizome_entries_upload_fk" {
			return ErrNotFound
		}
		return err
	})
	if errors.Is(err, ErrConflict) {
		// A uniqueness conflict rolled back all attempted claims and entries. Read
		// the winner in a new snapshot, treating a create-only collision as conflict.
		saved, lookupErr := s.lookupAcceptance(ctx, a)
		if errors.Is(lookupErr, ErrNotFound) {
			return Admission{}, ErrConflict
		}
		return saved, lookupErr
	}
	if err != nil {
		return Admission{}, err
	}
	return Admission{ID: admissionID, Acceptance: a, State: StateAccepted}, nil
}

func claimNonces(ctx context.Context, tx pgx.Tx, id pgtype.UUID, add NonceKey, create *NonceKey) error {
	var createNonce string
	expected := int64(1)
	if create != nil {
		createNonce = create.Nonce
		expected++
	}
	// One INSERT, ordered by nonce within the shared chain/FWSS/payer scope.
	// The ordering prevents deadlocks with a concurrent overlapping pair.
	tag, err := tx.Exec(ctx, `INSERT INTO rhizome_fwss_nonce_claims (chain_id, fwss, payer, nonce, admission_id, role)
		SELECT $1::text::numeric, $2, $3, nonce, $4, role
		FROM (VALUES ($5::text::numeric, 'add'), (nullif($6, '')::numeric, 'create')) AS n(nonce, role)
		WHERE nonce IS NOT NULL ORDER BY nonce ON CONFLICT (chain_id, fwss, payer, nonce) DO NOTHING`,
		add.ChainID, add.FWSS, add.Payer, id, add.Nonce, createNonce)
	if err == nil && tag.RowsAffected() != expected {
		return ErrConflict
	}
	return err
}

// FirstHash returns the stable response alias, empty until signing commits.
func (s *Store) FirstHash(ctx context.Context, id string) (string, error) {
	var uid pgtype.UUID
	if err := uid.Scan(id); err != nil {
		return "", ErrNotFound
	}
	var hash string
	err := s.pool.QueryRow(ctx, `SELECT coalesce(signed_hash, '') FROM rhizome_admissions WHERE id = $1`, uid).Scan(&hash)
	return hash, notFound(err)
}

func (s *Store) GetAdmission(ctx context.Context, id string) (Admission, error) {
	var uid pgtype.UUID
	if err := uid.Scan(id); err != nil {
		return Admission{}, ErrNotFound
	}
	return readAdmission(ctx, s.pool, `WHERE a.id = $1`, uid)
}

// AdmissionStatus is the public status projection of a signed admission.
// Success is nil until a current receipt is recorded.
type AdmissionStatus struct {
	Client          string
	Hash            string
	Create          bool
	RoutedDatasetID string
	PieceCount      int
	Success         *bool
	DatasetID       string
	PieceIDs        []string
}

func (s *Store) StatusByHash(ctx context.Context, hash string) (AdmissionStatus, error) {
	hash, err := hexWord(hash, 64)
	if err != nil {
		return AdmissionStatus{}, ErrNotFound
	}
	var status AdmissionStatus
	err = s.pool.QueryRow(ctx, `SELECT a.client, a.signed_hash, c.admission_id IS NOT NULL,
		coalesce(a.routed_dataset_id::text, ''), a.entry_count,
		r.success, coalesce(r.dataset_id::text, ''), r.piece_ids
		FROM rhizome_admissions AS a
		LEFT JOIN rhizome_fwss_nonce_claims AS c ON c.admission_id = a.id AND c.role = 'create'
		LEFT JOIN rhizome_receipts AS r ON r.admission_id = a.id AND r.block_hash = a.receipt_block_hash
		WHERE a.signed_hash = $1`, hash).Scan(
		&status.Client, &status.Hash, &status.Create, &status.RoutedDatasetID, &status.PieceCount,
		&status.Success, &status.DatasetID, &status.PieceIDs)
	if err != nil {
		return AdmissionStatus{}, notFound(err)
	}
	return status, nil
}

type querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// The joined columns form one snapshot of current mutable state. Entries and
// nonce claims are immutable after acceptance, so fetching entries separately is safe.
func readAdmission(ctx context.Context, db querier, predicate string, args ...any) (Admission, error) {
	var a Admission
	var signed SignedTx
	var receipt Receipt
	var signedHash, blockHash, blockNumber, datasetID, createNonce *string
	var success *bool
	var id pgtype.UUID
	var count int
	var gasLimit, preflightBlockNumber string
	err := db.QueryRow(ctx, `SELECT
		a.id, a.id::text, a.client, a.client_dataset_id::text, coalesce(a.routed_dataset_id::text, ''), a.binding, a.entry_count,
		a.chain_id::text, a.sender, a.target, a.value::text, a.gas_limit::text, a.calldata,
		a.preflight_block_hash, a.preflight_block_number::text, a.state,
		a.signed_hash, a.signed_bytes,
		n.fwss, n.payer, n.nonce::text, c.nonce::text,
		r.block_hash, r.block_number::text, r.success, r.dataset_id::text, r.piece_ids, r.raw
		FROM rhizome_admissions AS a
		JOIN rhizome_fwss_nonce_claims AS n ON n.admission_id = a.id AND n.role = 'add'
		LEFT JOIN rhizome_fwss_nonce_claims AS c ON c.admission_id = a.id AND c.role = 'create'
		LEFT JOIN rhizome_receipts AS r ON r.admission_id = a.id AND r.block_hash = a.receipt_block_hash
		`+predicate, args...).Scan(
		&id, &a.ID, &a.Client, &a.ClientDatasetID, &a.RoutedDatasetID, &a.Binding, &count,
		&a.Call.ChainID, &a.Call.Sender, &a.Call.Target, &a.Call.Value, &gasLimit, &a.Call.Data,
		&a.PreflightBlockHash, &preflightBlockNumber, &a.State,
		&signedHash, &signed.Raw,
		&a.AddNonce.FWSS, &a.AddNonce.Payer, &a.AddNonce.Nonce, &createNonce,
		&blockHash, &blockNumber, &success, &datasetID, &receipt.PieceIDs, &receipt.Raw)
	if err != nil {
		return Admission{}, notFound(err)
	}
	if a.Call.GasLimit, err = strconv.ParseUint(gasLimit, 10, 64); err != nil {
		return Admission{}, fmt.Errorf("read gas limit: %w", err)
	}
	if a.PreflightBlockNumber, err = strconv.ParseUint(preflightBlockNumber, 10, 64); err != nil {
		return Admission{}, fmt.Errorf("read preflight block number: %w", err)
	}
	a.AddNonce.ChainID = a.Call.ChainID
	if createNonce != nil {
		key := a.AddNonce
		key.Nonce = *createNonce
		a.CreateNonce = &key
	}
	if signedHash != nil {
		signed.Hash = *signedHash
		a.Signed = &signed
	}
	if blockHash != nil {
		receipt.BlockHash = *blockHash
		receipt.BlockNumber, err = strconv.ParseUint(*blockNumber, 10, 64)
		if err != nil {
			return Admission{}, fmt.Errorf("read receipt block number: %w", err)
		}
		receipt.Success = *success
		if datasetID != nil {
			receipt.DatasetID = *datasetID
		}
		a.Receipt = &receipt
	}
	rows, err := db.Query(ctx, `SELECT upload_id::text, piece_cid FROM rhizome_entries
		WHERE admission_id = $1 ORDER BY entry_index`, id)
	if err != nil {
		return Admission{}, err
	}
	defer rows.Close()
	a.Entries = make([]Entry, 0, count)
	for rows.Next() {
		var entry Entry
		if err := rows.Scan(&entry.UploadID, &entry.PieceCID); err != nil {
			return Admission{}, err
		}
		a.Entries = append(a.Entries, entry)
	}
	if err := rows.Err(); err != nil {
		return Admission{}, err
	}
	return a, nil
}

func (k NonceKey) normalize() (NonceKey, error) {
	var err error
	if k.ChainID, err = uint256(k.ChainID); err != nil {
		return k, err
	}
	if k.FWSS, err = hexWord(k.FWSS, 40); err != nil {
		return k, err
	}
	if k.Payer, err = hexWord(k.Payer, 40); err != nil {
		return k, err
	}
	k.Nonce, err = uint256(k.Nonce)
	return k, err
}

func (a Acceptance) normalize() (Acceptance, error) {
	if a.Client == "" || len(a.Binding) == 0 || len(a.Entries) == 0 {
		return a, fmt.Errorf("%w: acceptance needs a client, binding and entries", ErrInvalid)
	}
	var err error
	if a.ClientDatasetID, err = uint256(a.ClientDatasetID); err != nil {
		return a, err
	}
	if a.AddNonce, err = a.AddNonce.normalize(); err != nil {
		return a, err
	}
	if a.CreateNonce != nil {
		key, err := a.CreateNonce.normalize()
		if err != nil {
			return a, err
		}
		if key.ChainID != a.AddNonce.ChainID || key.FWSS != a.AddNonce.FWSS || key.Payer != a.AddNonce.Payer ||
			key.Nonce == a.AddNonce.Nonce || key.Nonce != a.ClientDatasetID {
			return a, fmt.Errorf("%w: creation claim must match dataset ID and use a distinct nonce in the same scope", ErrInvalid)
		}
		a.CreateNonce = &key
		if a.RoutedDatasetID != "" {
			return a, fmt.Errorf("%w: creation cannot have an existing dataset route", ErrInvalid)
		}
	} else {
		if a.RoutedDatasetID, err = uint256(a.RoutedDatasetID); err != nil {
			return a, err
		}
	}
	if a.Call.ChainID, err = uint256(a.Call.ChainID); err != nil {
		return a, err
	}
	if a.Call.ChainID != a.AddNonce.ChainID {
		return a, fmt.Errorf("%w: call and nonce chain ID differ", ErrInvalid)
	}
	if a.Call.Sender, err = hexWord(a.Call.Sender, 40); err != nil {
		return a, err
	}
	if a.Call.Target, err = hexWord(a.Call.Target, 40); err != nil {
		return a, err
	}
	a.Call.Value, err = uint256(a.Call.Value)
	return a, err
}
