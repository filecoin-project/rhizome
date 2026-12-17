package clientservice

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/clientservice/internal/admission"
	"github.com/filecoin-project/rhizome/internal/platform/assert"
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/filecoin-project/rhizome/internal/storage"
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

// Entry retains one signed occurrence, including its original upload attribution.
type Entry struct {
	UploadID string
	PieceCID []byte // Canonical binary PieceCIDv2, read-only.
}

// AcceptanceEntry pairs a signed occurrence with its direct upload observation.
// Occurrences of the same piece at one provider can share an observation.
type AcceptanceEntry struct {
	Entry
	Source *storage.StagedSource
}

// AdmissionData holds the request data shared by acceptance and recovery.
type AdmissionData struct {
	Client          string
	FWSS            string
	ClientDatasetID uint256.Int
	DatasetID       *uint64 // Nil for create-and-add.
	RequiredProfile string
	AppendCreation  *txmanager.AppendCreation
	Payee           string
	AddNonce        NonceKey
	CreateNonce     *NonceKey
	// Binding is the canonical authorized meaning, excluding interchangeable
	// signatures and transport-only upload IDs. Call retains the exact first calldata.
	Binding []byte

	Call txmanager.Call
}

type Acceptance struct {
	AdmissionData
	Entries            []AcceptanceEntry
	MinimumSourceUntil time.Time
	observedBasis      *txmanager.Basis
}

// AcceptedAdmission identifies durable work. FirstHash is empty until signing commits.
type AcceptedAdmission struct {
	ID         string
	DatasetRef pgtype.UUID
	FirstHash  string
}

type admissionReplay struct {
	AcceptedAdmission
	Client, FWSS, Role string
	ClientDatasetID    uint256.Int
	DatasetID          *uint64
	Binding            []byte
}

// findByNonce returns the route needed to authenticate a nonce lookup. Only
// a Client add claim can recover the admission after authentication.
func (s *Store) findByNonce(ctx context.Context, key NonceKey) (admissionReplay, error) {
	key, err := key.normalize()
	if err != nil {
		return admissionReplay{}, err
	}
	claim, err := s.clientClaim(ctx, key)
	if err != nil {
		return admissionReplay{}, err
	}
	row, err := s.q.ReadAdmissionReplay(ctx, claim.ID)
	if err != nil {
		return admissionReplay{}, notFound(err)
	}
	return admissionReplay{
		AcceptedAdmission: AcceptedAdmission{ID: claim.ID.String(), DatasetRef: row.ClientDatasetRef, FirstHash: row.FirstHash},
		Client:            row.Client, FWSS: row.Fwss, ClientDatasetID: row.ClientDatasetID, DatasetID: row.DatasetID,
		Role: claim.Role, Binding: row.Binding,
	}, nil
}

func (s *Store) clientClaim(ctx context.Context, key NonceKey) (txmanager.FWSSNonceOwner, error) {
	claim, err := s.transactions.FWSSOwner(ctx, key.ChainID, key.Payer, key.Nonce)
	if err == nil && claim.Module != txmanager.CallerClient {
		err = ErrConflict
	}
	return claim, notFound(err)
}

func (s *Store) lookupAcceptance(ctx context.Context, a AdmissionData, pieces [][]byte) (AcceptedAdmission, error) {
	claim, err := s.clientClaim(ctx, a.AddNonce)
	if err != nil {
		return AcceptedAdmission{}, err
	}
	if claim.Role != "add" {
		return AcceptedAdmission{}, ErrConflict
	}
	saved, err := s.q.ReadAdmissionForConflict(ctx, claim.ID)
	if err != nil {
		return AcceptedAdmission{}, notFound(err)
	}
	var createNonce *uint256.Int
	if a.CreateNonce != nil {
		createNonce = &a.CreateNonce.Nonce
	}
	if saved.Client != a.Client || saved.ChainID != a.Call.ChainID || saved.Fwss != a.FWSS || saved.Payee != a.Payee ||
		saved.ClientDatasetID != a.ClientDatasetID || !sameOptional(saved.DatasetID, a.DatasetID) ||
		saved.Payer != a.AddNonce.Payer || saved.AddNonce != a.AddNonce.Nonce || !sameOptional(saved.CreateNonce, createNonce) ||
		!bytes.Equal(saved.Binding, a.Binding) || saved.Target != a.Call.Target || saved.Value != a.Call.Value {
		return AcceptedAdmission{}, ErrConflict
	}
	ordered, err := s.q.AdmissionPieces(ctx, claim.ID)
	if err != nil {
		return AcceptedAdmission{}, err
	}
	if !slices.EqualFunc(ordered, pieces, bytes.Equal) {
		return AcceptedAdmission{}, ErrConflict
	}
	return AcceptedAdmission{ID: claim.ID.String(), DatasetRef: saved.ClientDatasetRef, FirstHash: saved.FirstHash}, nil
}

func sameOptional[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Accept is database-only. Callers validate authority, admission policy, and
// source evidence before calling it. An equivalent replay retains the original intent.
func (s *Store) Accept(ctx context.Context, input Acceptance) (AcceptedAdmission, error) {
	n := len(input.Entries)
	a, err := input.AdmissionData.normalize(n)
	if err != nil {
		return AcceptedAdmission{}, err
	}
	if a.Call.GasLimit == 0 || len(a.Call.Data) == 0 || input.MinimumSourceUntil.IsZero() {
		return AcceptedAdmission{}, fmt.Errorf("%w: accepted intent requires gas, calldata and a staged-source deadline", ErrInvalid)
	}
	entries, sources, err := acceptanceEntries(input.Entries)
	if err != nil {
		return AcceptedAdmission{}, err
	}
	var admissionID, datasetRef pgtype.UUID
	err = s.begin(ctx, func(tx pgx.Tx) error {
		basis, err := s.transactions.LockBasis(ctx, tx, a.AddNonce.ChainID)
		if err != nil {
			return err
		}
		if input.observedBasis != nil && *input.observedBasis != basis {
			return txmanager.ErrCreationNotFound
		}
		q := s.q.WithTx(tx)
		ref, err := bindDataset(ctx, q, a)
		if err != nil {
			return err
		}
		datasetRef = ref
		var createNonce *uint256.Int
		if a.CreateNonce != nil {
			createNonce = &a.CreateNonce.Nonce
		}
		insert := admission.CreateAdmissionParams{
			Client: a.Client, ChainID: a.AddNonce.ChainID, ClientDatasetRef: datasetRef,
			AddNonce: a.AddNonce.Nonce, CreateNonce: createNonce, Binding: a.Binding,
		}
		admissionID, err = q.CreateAdmission(ctx, insert)
		// bindDataset inserted the matching create row or locked the append row in this transaction.
		assert.That(ctx, !errors.Is(err, pgx.ErrNoRows), "bound dataset satisfies the admission insert predicates",
			"dataset_ref", datasetRef.String())
		if err != nil {
			return err
		}
		entries.AdmissionID = admissionID
		count, err := q.CreateEntries(ctx, entries)
		if err != nil {
			return err
		}
		if count != int64(n) {
			return ErrNotFound
		}
		if err := s.storage.ScheduleProtection(ctx, tx, entries.PieceCids, a.RequiredProfile); err != nil {
			return err
		}
		if err := s.storage.AcceptStagedSources(ctx, tx, sources, input.MinimumSourceUntil); err != nil {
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
		if err := s.transactions.EnqueueClient(ctx, tx, admissionID, datasetRef,
			a.Call, a.FWSS, int32(n), a.DatasetID, precondition); err != nil {
			return err
		}
		if a.CreateNonce != nil && s.registerProofWork != nil {
			return s.registerProofWork(ctx, tx, datasetRef, a.AddNonce.ChainID)
		}
		return nil
	})
	if errors.Is(err, ErrConflict) {
		// Resolve exact replay first; it does not depend on the current publication.
		saved, lookupErr := s.lookupAcceptance(ctx, a, entries.PieceCids)
		if !errors.Is(lookupErr, ErrNotFound) && !errors.Is(lookupErr, ErrConflict) {
			return saved, lookupErr
		}
		if a.AppendCreation != nil {
			// A nonce winner can stop acceptance before enqueue checks the route.
			// Recheck the original pin without repeating preflight.
			scope := txmanager.ExecutionScope{ChainID: a.Call.ChainID, FWSS: a.FWSS, Sender: a.Call.Sender, Target: a.Call.Target}
			creation, err := s.transactions.PublishedAppendCreation(ctx, scope, a.Client, a.AddNonce.Payer, a.Payee, *a.DatasetID)
			if err != nil {
				return AcceptedAdmission{}, err
			}
			if creation.Pin != *a.AppendCreation || creation.ClientDatasetID != a.ClientDatasetID {
				return AcceptedAdmission{}, txmanager.ErrCreationNotFound
			}
		}
		return AcceptedAdmission{}, ErrConflict
	}
	if err != nil {
		return AcceptedAdmission{}, err
	}
	return AcceptedAdmission{ID: admissionID.String(), DatasetRef: datasetRef}, nil
}

func acceptanceEntries(entries []AcceptanceEntry) (admission.CreateEntriesParams, []*storage.StagedSource, error) {
	rows := admission.CreateEntriesParams{
		UploadIds: make([]pgtype.UUID, len(entries)), PieceCids: make([][]byte, len(entries)),
		ProviderIds: make([]string, len(entries)),
	}
	var sources []*storage.StagedSource
	seen := make(map[*storage.StagedSource]struct{})
	for i, entry := range entries {
		if err := rows.UploadIds[i].Scan(entry.UploadID); err != nil || rows.UploadIds[i].String() != entry.UploadID {
			return rows, nil, ErrNotFound
		}
		source := entry.Source
		if source == nil || !bytes.Equal(entry.PieceCID, source.PieceCID) || source.Reference != "" ||
			source.ObservedAt.IsZero() || !source.RetainedUntil.After(source.ObservedAt) {
			return rows, nil, fmt.Errorf("%w: entry %d lacks matching direct-upload evidence", ErrInvalid, i)
		}
		// CreateEntries joins each upload against this provider, client and chain.
		rows.ProviderIds[i], rows.PieceCids[i] = source.ProviderID, entry.PieceCID
		// Different observations of the same key can carry different guarantees.
		if _, ok := seen[source]; !ok {
			seen[source] = struct{}{}
			sources = append(sources, source)
		}
	}
	return rows, sources, nil
}

func (s *Store) CurrentAdmissionBasis(ctx context.Context, chainID int64) (txmanager.Basis, error) {
	return s.transactions.CurrentBasis(ctx, chainID)
}

func claimNonces(ctx context.Context, tx pgx.Tx, id pgtype.UUID, a AdmissionData) error {
	var claims [2]txmanager.FWSSClaim
	claims[0] = txmanager.FWSSClaim{ChainID: a.AddNonce.ChainID, Payer: a.AddNonce.Payer,
		Nonce: a.AddNonce.Nonce, Role: "add"}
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
	hash, err := s.transactions.FirstHash(ctx, uid)
	return hash, notFound(err)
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
	row, err := s.q.StatusAdmission(ctx, admission.StatusAdmissionParams{Hash: hash,
		ChainID: deployment.ChainID, Fwss: deployment.FWSS})
	if err != nil {
		return AdmissionStatus{}, notFound(err)
	}
	request, err := s.transactions.GetRequest(ctx, row.ID)
	if err != nil {
		return AdmissionStatus{}, notFound(err)
	}
	assert.That(ctx, request.Signed != nil, "admission found by attempt hash has an original signed attempt", "admission_id", row.ID)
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

func (a AdmissionData) normalize(entryCount int) (AdmissionData, error) {
	if a.Client == "" || len(a.Binding) == 0 || entryCount == 0 || entryCount > math.MaxInt32 {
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
