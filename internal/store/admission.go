package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/filecoin-project/rhizome/internal/db"
	"github.com/filecoin-project/rhizome/internal/db/admission"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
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
	GasLimit                       uint64
	Data                           []byte
}

type Acceptance struct {
	Client, ClientDatasetID, DatasetID string // DatasetID is empty for create-and-add.
	AddNonce                           NonceKey
	CreateNonce                        *NonceKey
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
	Signed  *txmanager.SignedTx
	Receipt *txmanager.Receipt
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
	return readAdmission(ctx, s.q, admission.ReadAdmissionParams{
		ChainID: key.ChainID, Fwss: key.FWSS, Payer: key.Payer, Nonce: key.Nonce,
	})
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
		saved.DatasetID != a.DatasetID || saved.AddNonce != a.AddNonce ||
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
	var admissionID pgtype.UUID
	uploads := make([]pgtype.UUID, len(a.Entries))
	pieces := make([]string, len(a.Entries))
	for i, entry := range a.Entries {
		if err := uploads[i].Scan(entry.UploadID); err != nil {
			return Admission{}, ErrNotFound
		}
		pieces[i] = entry.PieceCID
	}
	err = s.begin(ctx, func(tx pgx.Tx) error {
		if err := senderlane.Ensure(ctx, tx, a.Call.ChainID, a.Call.Sender); err != nil {
			return err
		}
		q := s.q.WithTx(tx)
		id, err := q.CreateAdmission(ctx, admission.CreateAdmissionParams{
			Client: a.Client, ClientDatasetID: a.ClientDatasetID, DatasetID: a.DatasetID, Binding: a.Binding,
			EntryCount: int32(len(a.Entries)), ChainID: a.Call.ChainID, Sender: a.Call.Sender, Target: a.Call.Target,
			Value: a.Call.Value, GasLimit: db.NumericFromUint64(a.Call.GasLimit), Calldata: a.Call.Data,
			PreflightBlockHash: a.PreflightBlockHash, PreflightBlockNumber: db.NumericFromUint64(a.PreflightBlockNumber),
		})
		if err != nil {
			return err
		}
		admissionID = id
		if err := claimNonces(ctx, q, id, a.AddNonce, a.CreateNonce); err != nil {
			return err
		}
		err = q.CreateEntries(ctx, admission.CreateEntriesParams{AdmissionID: id, Client: a.Client, UploadIds: uploads, PieceCids: pieces})
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.ConstraintName == "entries_upload_fk" {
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
	return Admission{ID: admissionID.String(), Acceptance: a, State: StateAccepted}, nil
}

func claimNonces(ctx context.Context, q *admission.Queries, id pgtype.UUID, add NonceKey, create *NonceKey) error {
	var createNonce string
	expected := int64(1)
	if create != nil {
		createNonce = create.Nonce
		expected++
	}
	// One INSERT, ordered by nonce within the shared chain/FWSS/payer scope.
	// The ordering prevents deadlocks with a concurrent overlapping pair.
	count, err := q.ClaimNonces(ctx, admission.ClaimNoncesParams{
		ChainID: add.ChainID, Fwss: add.FWSS, Payer: add.Payer, AdmissionID: id, AddNonce: add.Nonce, CreateNonce: createNonce,
	})
	if err == nil && count != expected {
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
	hash, err := s.q.FirstHash(ctx, uid)
	return hash, notFound(err)
}

func (s *Store) GetAdmission(ctx context.Context, id string) (Admission, error) {
	var uid pgtype.UUID
	if err := uid.Scan(id); err != nil {
		return Admission{}, ErrNotFound
	}
	return readAdmission(ctx, s.q, admission.ReadAdmissionParams{ID: uid})
}

// AdmissionStatus is the public status projection of a signed admission.
// Success is nil until a current receipt is recorded. DatasetID is the append
// target or, for create-and-add, the ID from the current successful receipt.
type AdmissionStatus struct {
	Client     string
	Hash       string
	Create     bool
	PieceCount int
	Success    *bool
	DatasetID  string
	PieceIDs   []string
}

func (s *Store) StatusByHash(ctx context.Context, hash string) (AdmissionStatus, error) {
	hash, err := hexWord(hash, 64)
	if err != nil {
		return AdmissionStatus{}, ErrNotFound
	}
	row, err := s.q.StatusByHash(ctx, hash)
	if err != nil {
		return AdmissionStatus{}, notFound(err)
	}
	status := AdmissionStatus{
		Client: row.Client, Hash: row.SignedHash.String, Create: row.IsCreate,
		PieceCount: int(row.EntryCount),
		DatasetID:  row.DatasetID, PieceIDs: row.PieceIds,
	}
	if row.Success.Valid {
		success := row.Success.Bool
		status.Success = &success
	}
	return status, nil
}

// The joined columns form one snapshot of current mutable state. Entries and
// nonce claims are immutable after acceptance, so fetching entries separately is safe.
func readAdmission(ctx context.Context, q *admission.Queries, params admission.ReadAdmissionParams) (Admission, error) {
	row, err := q.ReadAdmission(ctx, params)
	if err != nil {
		return Admission{}, notFound(err)
	}
	a := Admission{ID: row.ID.String(), State: State(row.State), Acceptance: Acceptance{
		Client: row.Client, ClientDatasetID: row.ClientDatasetID, DatasetID: row.DatasetID, Binding: row.Binding,
		Call:               Call{ChainID: row.ChainID, Sender: row.Sender, Target: row.Target, Value: row.Value, Data: row.Calldata},
		PreflightBlockHash: row.PreflightBlockHash,
		AddNonce:           NonceKey{ChainID: row.ChainID, FWSS: row.Fwss, Payer: row.Payer, Nonce: row.AddNonce},
	}}
	if a.Call.GasLimit, err = db.NumericToUint64(row.GasLimit); err != nil {
		return Admission{}, fmt.Errorf("read gas limit: %w", err)
	}
	if a.PreflightBlockNumber, err = db.NumericToUint64(row.PreflightBlockNumber); err != nil {
		return Admission{}, fmt.Errorf("read preflight block number: %w", err)
	}
	if row.CreateNonce != "" {
		key := a.AddNonce
		key.Nonce = row.CreateNonce
		a.CreateNonce = &key
	}
	if row.SignedHash.Valid {
		a.Signed = &txmanager.SignedTx{Hash: row.SignedHash.String, Raw: row.SignedBytes}
	}
	if row.BlockHash.Valid {
		number, err := db.NumericToUint64(row.BlockNumber)
		if err != nil {
			return Admission{}, fmt.Errorf("read receipt block number: %w", err)
		}
		a.Receipt = &txmanager.Receipt{BlockHash: row.BlockHash.String, BlockNumber: number, Success: row.Success.Bool,
			DatasetID: row.ReceiptDatasetID, PieceIDs: row.PieceIds, Raw: row.Raw}
	}
	entries, err := q.AdmissionEntries(ctx, row.ID)
	if err != nil {
		return Admission{}, err
	}
	a.Entries = make([]Entry, len(entries))
	for i, entry := range entries {
		a.Entries[i] = Entry{UploadID: entry.UploadID, PieceCID: entry.PieceCid}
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
		if a.DatasetID != "" {
			return a, fmt.Errorf("%w: creation cannot target an existing dataset", ErrInvalid)
		}
	} else {
		if a.DatasetID, err = uint256(a.DatasetID); err != nil {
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
