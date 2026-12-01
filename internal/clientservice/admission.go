package clientservice

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/filecoin-project/rhizome/internal/clientservice/internal/admission"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type NonceKey struct {
	ChainID, FWSS, Payer, Nonce string
}

type Entry struct {
	UploadID, PieceCID        string
	ObservedAt, RetainedUntil time.Time
	WitnessReady              bool
}

type Call struct {
	ChainID, Sender, Target, Value string
	GasLimit                       uint64
	Data                           []byte
}

type Acceptance struct {
	Client, ClientDatasetID, DatasetID string // DatasetID is empty for create-and-add.
	Payee                              string
	AddNonce                           NonceKey
	CreateNonce                        *NonceKey
	// Binding is the canonical authorized meaning, excluding interchangeable
	// signatures and transport-only upload IDs. Call retains the exact first calldata.
	Binding []byte

	PreflightBlockHash   string
	PreflightBlockNumber uint64
	BackendFunding       string
	BackendCapacity      string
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
	owner, id, err := s.transactions.FWSSOwner(ctx, key.ChainID, key.FWSS, key.Payer, key.Nonce)
	if err != nil {
		return Admission{}, notFound(err)
	}
	if owner != txmanager.CallerClient {
		return Admission{}, ErrConflict
	}
	return s.readAdmission(ctx, id)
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
	if saved.Client != a.Client || saved.Payee != a.Payee || saved.ClientDatasetID != a.ClientDatasetID ||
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
	if a.BackendFunding == "" {
		a.BackendFunding = "unknown"
	}
	if a.BackendCapacity == "" {
		a.BackendCapacity = "unknown"
	}
	entries := admission.CreateEntriesParams{
		UploadIds: make([]pgtype.UUID, len(a.Entries)), PieceCids: make([]string, len(a.Entries)),
		ObservedTimes: make([]pgtype.Timestamptz, len(a.Entries)), RetentionTimes: make([]pgtype.Timestamptz, len(a.Entries)),
	}
	for i, entry := range a.Entries {
		if err := entries.UploadIds[i].Scan(entry.UploadID); err != nil {
			return Admission{}, ErrNotFound
		}
		if !entry.WitnessReady || entry.ObservedAt.IsZero() || !entry.RetainedUntil.After(entry.ObservedAt) {
			return Admission{}, fmt.Errorf("%w: entry %d lacks validated parked-source evidence", ErrInvalid, i)
		}
		entries.PieceCids[i] = entry.PieceCID
		entries.ObservedTimes[i] = timestamp(entry.ObservedAt)
		entries.RetentionTimes[i] = timestamp(entry.RetainedUntil)
	}
	var admissionID pgtype.UUID
	err = s.begin(ctx, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		ids, err := q.AllocateAdmissionIDs(ctx)
		if err != nil {
			return err
		}
		admissionID = ids.AdmissionID
		var createNonce string
		if a.CreateNonce != nil {
			createNonce = a.CreateNonce.Nonce
		}
		if err := q.CreateAdmission(ctx, admission.CreateAdmissionParams{
			ID: admissionID, TransactionRequestID: ids.TransactionRequestID, Client: a.Client,
			ChainID: a.AddNonce.ChainID, Fwss: a.AddNonce.FWSS, Payer: a.AddNonce.Payer,
			AddNonce: a.AddNonce.Nonce, CreateNonce: createNonce, ClientDatasetID: a.ClientDatasetID, DatasetID: a.DatasetID,
			Binding: a.Binding, EntryCount: int32(len(a.Entries)),
			PreflightBlockHash: a.PreflightBlockHash, PreflightBlockNumber: postgres.NumericFromUint64(a.PreflightBlockNumber),
			BackendFunding: a.BackendFunding, BackendCapacity: a.BackendCapacity, Payee: a.Payee,
		}); err != nil {
			return err
		}
		entries.AdmissionID = admissionID
		count, err := q.CreateEntries(ctx, entries)
		if err != nil {
			return err
		}
		if count != int64(len(a.Entries)) {
			return ErrNotFound
		}
		if err := s.acceptInterests(ctx, tx, q, admissionID, entries.PieceCids); err != nil {
			return err
		}
		if err := claimNonces(ctx, tx, admissionID, a); err != nil {
			return err
		}
		requestID, err := s.transactions.Enqueue(ctx, tx, ids.TransactionRequestID, txmanager.CallerClient,
			admissionID, admissionID, txmanager.Call(a.Call), int32(len(a.Entries)), a.DatasetID)
		if err != nil {
			return err
		}
		if requestID != ids.TransactionRequestID {
			return ErrConflict
		}
		return q.RegisterOutcomeWake(ctx, admissionID)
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

func claimNonces(ctx context.Context, tx pgx.Tx, id pgtype.UUID, a Acceptance) error {
	// The canonical binding commits to both typed authorizations, their roles,
	// and exact signed semantics. Do not bind interchangeable signature bytes.
	digest := sha256.Sum256(a.Binding)
	var claims [2]txmanager.FWSSClaim
	claims[0] = txmanager.FWSSClaim{ChainID: a.AddNonce.ChainID, FWSS: a.AddNonce.FWSS, Payer: a.AddNonce.Payer,
		Nonce: a.AddNonce.Nonce, Role: "add", AuthorizationDigest: digest[:]}
	count := 1
	if a.CreateNonce != nil {
		claims[1] = claims[0]
		claims[1].Nonce, claims[1].Role = a.CreateNonce.Nonce, "create"
		count++
	}
	err := txmanager.ClaimFWSS(ctx, tx, txmanager.CallerClient, id, claims[:count])
	if errors.Is(err, txmanager.ErrConflict) {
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
	requestID, err := s.q.AdmissionRequestID(ctx, uid)
	if err != nil {
		return "", notFound(err)
	}
	hash, err := s.transactions.FirstHash(ctx, requestID)
	return hash, notFound(err)
}

func (s *Store) GetAdmission(ctx context.Context, id string) (Admission, error) {
	var uid pgtype.UUID
	if err := uid.Scan(id); err != nil {
		return Admission{}, ErrNotFound
	}
	return s.readAdmission(ctx, uid)
}

// AdmissionStatus is the public status projection of a signed admission.
// Success is nil until a current receipt is recorded. DatasetID is the append
// target or, for create-and-add, the ID from the current successful receipt.
type AdmissionStatus struct {
	Client        string
	Hash          string
	ConfirmedHash string
	Create        bool
	PieceCount    int
	Success       *bool
	DatasetID     string
	PieceIDs      []string
}

func (s *Store) DeploymentStatusByHash(ctx context.Context, deployment Deployment, hash string) (AdmissionStatus, error) {
	deployment, err := deployment.normalize()
	if err != nil {
		return AdmissionStatus{}, ErrNotFound
	}
	return s.statusByHash(ctx, deployment, hash)
}

func (s *Store) statusByHash(ctx context.Context, deployment Deployment, hash string) (AdmissionStatus, error) {
	hash, err := hexWord(hash, 64)
	if err != nil {
		return AdmissionStatus{}, ErrNotFound
	}
	request, err := s.transactions.RequestByHash(ctx, deployment.ChainID, hash)
	if err != nil {
		return AdmissionStatus{}, notFound(err)
	}
	if request.CallerModule != txmanager.CallerClient {
		return AdmissionStatus{}, ErrNotFound
	}
	row, err := s.q.StatusAdmission(ctx, admission.StatusAdmissionParams{ID: request.OperationID,
		ChainID: deployment.ChainID, Fwss: deployment.FWSS})
	if err != nil {
		return AdmissionStatus{}, notFound(err)
	}
	status := AdmissionStatus{Client: row.Client, Hash: request.Signed.Hash, Create: row.IsCreate,
		PieceCount: int(row.EntryCount), DatasetID: row.DatasetID}
	if receipt := request.Outcome.Receipt; receipt != nil {
		status.Success = &receipt.Success
		if receipt.Success {
			status.ConfirmedHash = request.Signed.Hash
			status.DatasetID, status.PieceIDs = receipt.DatasetID, receipt.PieceIDs
		}
	}
	return status, nil
}

func (s *Store) readAdmission(ctx context.Context, id pgtype.UUID) (Admission, error) {
	row, err := s.q.ReadAdmission(ctx, id)
	if err != nil {
		return Admission{}, notFound(err)
	}
	request, err := s.transactions.GetRequest(ctx, row.TransactionRequestID)
	if err != nil {
		return Admission{}, err
	}
	a := Admission{ID: row.ID.String(), State: State(request.State), Signed: request.Signed, Receipt: request.Outcome.Receipt,
		Acceptance: Acceptance{
			Client: row.Client, Payee: row.Payee, ClientDatasetID: row.ClientDatasetID, DatasetID: row.DatasetID, Binding: row.Binding,
			Call: Call(request.Call), PreflightBlockHash: row.PreflightBlockHash,
			AddNonce:       NonceKey{ChainID: row.ChainID, FWSS: row.Fwss, Payer: row.Payer, Nonce: row.AddNonce},
			BackendFunding: row.BackendFunding, BackendCapacity: row.BackendCapacity,
		}}
	if a.PreflightBlockNumber, err = postgres.NumericToUint64(row.PreflightBlockNumber); err != nil {
		return Admission{}, fmt.Errorf("read preflight block number: %w", err)
	}
	if row.CreateNonce != "" {
		key := a.AddNonce
		key.Nonce = row.CreateNonce
		a.CreateNonce = &key
	}
	entries, err := s.q.AdmissionEntries(ctx, id)
	if err != nil {
		return Admission{}, err
	}
	a.Entries = make([]Entry, len(entries))
	for i, entry := range entries {
		a.Entries[i] = Entry{UploadID: entry.UploadID, PieceCID: entry.PieceCid, WitnessReady: entry.WitnessReady,
			ObservedAt: entry.ObservedAt.Time, RetainedUntil: entry.RetainedUntil.Time}
	}
	return a, nil
}

func (k NonceKey) normalize() (NonceKey, error) {
	var err error
	if k.ChainID, err = parseChainID(k.ChainID); err != nil {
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
	if a.Payee, err = hexWord(a.Payee, 40); err != nil {
		return a, err
	}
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
	if a.Call.ChainID, err = parseChainID(a.Call.ChainID); err != nil {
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
