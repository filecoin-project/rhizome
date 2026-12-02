package clientservice

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/clientservice/internal/admission"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type NonceKey struct {
	ChainID int64
	Payer   string
	Nonce   uint256.Int
}

type Entry struct {
	UploadID, PieceCID string
	// Trusted source observation passed to Accept, not retained in the entry.
	ProviderID                  ProviderID
	ProviderScope, RetrievalURL string
	ObservedAt, RetainedUntil   time.Time
}

type Acceptance struct {
	Client          string
	FWSS            string
	ClientDatasetID uint256.Int
	DatasetID       *uint64 // Nil for create-and-add.
	RequiredProfile  string
	AppendCreation  *txmanager.AppendCreation
	observedBasis    *txmanager.Basis
	// MinimumSourceUntil is the acceptance gate, not durable request identity.
	MinimumSourceUntil time.Time
	Payee           string
	AddNonce        NonceKey
	CreateNonce     *NonceKey
	// Binding is the canonical authorized meaning, excluding interchangeable
	// signatures and transport-only upload IDs. Call retains the exact first calldata.
	Binding []byte

	Entries []Entry
	Call    txmanager.Call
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
	DatasetRef pgtype.UUID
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
	owner, id, err := s.transactions.FWSSOwner(ctx, key.ChainID, key.Payer, key.Nonce)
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
	if saved.Client != a.Client || saved.FWSS != a.FWSS || saved.Payee != a.Payee || saved.ClientDatasetID != a.ClientDatasetID ||
		!sameDataset(saved.DatasetID, a.DatasetID) || saved.AddNonce != a.AddNonce ||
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

func sameDataset(a, b *uint64) bool {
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
	if a.Call.GasLimit == 0 || len(a.Call.Data) == 0 || a.MinimumSourceUntil.IsZero() {
		return Admission{}, fmt.Errorf("%w: accepted intent requires gas, calldata and a staged-source deadline", ErrInvalid)
	}
	entries := admission.CreateEntriesParams{
		UploadIds: make([]pgtype.UUID, len(a.Entries)), PieceCids: make([][]byte, len(a.Entries)),
		ProviderIds: make([]string, len(a.Entries)), ProviderScopes: make([]string, len(a.Entries)),
	}
	pieces := make([]string, len(a.Entries))
	for i, entry := range a.Entries {
		if err := entries.UploadIds[i].Scan(entry.UploadID); err != nil {
			return Admission{}, ErrNotFound
		}
		if entry.ObservedAt.IsZero() || !entry.RetainedUntil.After(entry.ObservedAt) {
			return Admission{}, fmt.Errorf("%w: entry %d lacks validated parked-source evidence", ErrInvalid, i)
		}
		piece, err := piececid.ParseText(entry.PieceCID)
		if err != nil {
			return Admission{}, fmt.Errorf("%w: entry %d: %w", ErrInvalid, i, err)
		}
		entries.PieceCids[i], pieces[i] = piece.Bytes, entry.PieceCID
		entries.ProviderIds[i], entries.ProviderScopes[i] = string(entry.ProviderID), entry.ProviderScope
	}
	var admissionID, datasetRef pgtype.UUID
	err = s.begin(ctx, func(tx pgx.Tx) error {
		basis, err := s.transactions.LockBasis(ctx, tx, a.AddNonce.ChainID)
		if err != nil {
			return err
		}
		if a.observedBasis != nil && *a.observedBasis != basis {
			return fmt.Errorf("%w: append chain basis changed before acceptance", ErrNotFound)
		}
		q := s.q.WithTx(tx)
		ref, err := bindDataset(ctx, q, a)
		if err != nil {
			return err
		}
		datasetRef = ref
		ids, err := q.AllocateAdmissionIDs(ctx)
		if err != nil {
			return err
		}
		admissionID = ids.AdmissionID
		var createNonce *uint256.Int
		if a.CreateNonce != nil {
			createNonce = &a.CreateNonce.Nonce
		}
		insert := admission.CreateAdmissionParams{
			ID: admissionID, TransactionRequestID: ids.TransactionRequestID, Client: a.Client,
			ChainID: a.AddNonce.ChainID, Fwss: a.FWSS, Payer: a.AddNonce.Payer,
			AddNonce: a.AddNonce.Nonce, CreateNonce: createNonce,
			ClientDatasetID: a.ClientDatasetID, DatasetID: a.DatasetID, ClientDatasetRef: datasetRef,
			Binding: a.Binding, EntryCount: int32(len(a.Entries)), Payee: a.Payee,
		}
		if err := q.CreateAdmission(ctx, insert); err != nil {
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
		if err := s.acceptProtection(ctx, tx, pieces, a); err != nil {
			return err
		}
		if err := claimNonces(ctx, tx, admissionID, a); err != nil {
			return err
		}
		var precondition *txmanager.AppendPrecondition
		if a.AppendCreation != nil {
			precondition = &txmanager.AppendPrecondition{Creation: *a.AppendCreation, ClientDatasetID: a.ClientDatasetID,
				Payer: common.HexToAddress(a.AddNonce.Payer), Payee: common.HexToAddress(a.Payee)}
		}
		requestID, err := s.transactions.Enqueue(ctx, tx, ids.TransactionRequestID, txmanager.CallerClient,
			admissionID, datasetRef, a.Call, a.FWSS, int32(len(a.Entries)), a.DatasetID, precondition)
		if err != nil {
			return err
		}
		if requestID != ids.TransactionRequestID {
			return ErrConflict
		}
		if s.registerProofWork != nil {
			return s.registerProofWork(ctx, tx, datasetRef, a.AddNonce.ChainID)
		}
		return nil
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
	ordered := make([]Entry, len(a.Entries))
	for i, entry := range a.Entries {
		ordered[i] = Entry{UploadID: entries.UploadIds[i].String(), PieceCID: entry.PieceCID}
	}
	a.Entries = ordered
	a.MinimumSourceUntil, a.observedBasis = time.Time{}, nil
	return Admission{ID: admissionID.String(), DatasetRef: datasetRef, Acceptance: a, State: StateAccepted}, nil
}

func (s *Store) CurrentAdmissionBasis(ctx context.Context, chainID int64) (txmanager.Basis, error) {
	return s.transactions.CurrentBasis(ctx, chainID)
}

func claimNonces(ctx context.Context, tx pgx.Tx, id pgtype.UUID, a Acceptance) error {
	// The canonical binding commits to both typed authorizations, their roles,
	// and exact signed semantics. Do not bind interchangeable signature bytes.
	digest := sha256.Sum256(a.Binding)
	var claims [2]txmanager.FWSSClaim
	claims[0] = txmanager.FWSSClaim{ChainID: a.AddNonce.ChainID, Payer: a.AddNonce.Payer,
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
	DatasetID     *uint64
	PieceIDs      []uint64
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
	if request.Outcome.Stopped || request.Outcome.Canceled {
		status.Success = new(false)
	} else if receipt := request.Outcome.Receipt; receipt != nil {
		status.Success = &receipt.Success
		if receipt.Success {
			status.ConfirmedHash = receipt.TxHash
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
	a := Admission{ID: row.ID.String(), DatasetRef: row.ClientDatasetRef, State: State(request.State), Signed: request.Signed, Receipt: request.Outcome.Receipt,
		Acceptance: Acceptance{
			Client: row.Client, FWSS: row.Fwss, Payee: row.Payee, ClientDatasetID: row.ClientDatasetID, DatasetID: row.DatasetID, Binding: row.Binding,
			RequiredProfile: row.RequiredProfile, AppendCreation: request.AppendCreation,
			Call: request.Call, AddNonce: NonceKey{ChainID: row.ChainID, Payer: row.Payer, Nonce: row.AddNonce},
		}}
	if row.CreateNonce != nil {
		key := a.AddNonce
		key.Nonce = *row.CreateNonce
		a.CreateNonce = &key
	}
	entries, err := s.q.AdmissionEntries(ctx, id)
	if err != nil {
		return Admission{}, err
	}
	a.Entries = make([]Entry, len(entries))
	for i, entry := range entries {
		piece, err := piececid.ParseBinary(entry.PieceCid)
		if err != nil {
			return Admission{}, err
		}
		a.Entries[i] = Entry{UploadID: entry.UploadID, PieceCID: piece.String()}
	}
	return a, nil
}

func (k NonceKey) normalize() (NonceKey, error) {
	var err error
	if k.ChainID <= 0 {
		return k, fmt.Errorf("%w: chain ID must be positive", ErrInvalid)
	}
	if k.Payer, err = hexWord(k.Payer, 40); err != nil {
		return k, err
	}
	return k, nil
}

func (a Acceptance) normalize() (Acceptance, error) {
	if a.Client == "" || len(a.Binding) == 0 || len(a.Entries) == 0 || len(a.Entries) > math.MaxInt32 {
		return a, fmt.Errorf("%w: acceptance needs a client, binding and supported entry count", ErrInvalid)
	}
	var err error
	if a.FWSS, err = hexWord(a.FWSS, 40); err != nil {
		return a, err
	}
	if a.Payee, err = hexWord(a.Payee, 40); err != nil {
		return a, err
	}
	if a.AddNonce, err = a.AddNonce.normalize(); err != nil {
		return a, err
	}
	if a.RequiredProfile != placementprofile.Standard {
		return a, fmt.Errorf("%w: unsupported dataset placement profile", ErrInvalid)
	}
	if a.CreateNonce != nil {
		key, err := a.CreateNonce.normalize()
		if err != nil {
			return a, err
		}
		if key.ChainID != a.AddNonce.ChainID || key.Payer != a.AddNonce.Payer ||
			key.Nonce == a.AddNonce.Nonce || key.Nonce != a.ClientDatasetID {
			return a, fmt.Errorf("%w: creation claim must match dataset ID and use a distinct nonce in the same scope", ErrInvalid)
		}
		a.CreateNonce = &key
		if a.DatasetID != nil || a.AppendCreation != nil {
			return a, fmt.Errorf("%w: creation cannot target an existing dataset", ErrInvalid)
		}
	} else if a.DatasetID == nil || *a.DatasetID == 0 || a.AppendCreation == nil ||
		!a.AppendCreation.RequestID.Valid || a.AppendCreation.Block.BlockHash == (common.Hash{}) {
		return a, fmt.Errorf("%w: append needs a positive dataset ID and exact creation", ErrInvalid)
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
	return a, nil
}
