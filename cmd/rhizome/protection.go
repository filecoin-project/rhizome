package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/backend"
	"github.com/filecoin-project/rhizome/internal/piececid"
	"github.com/filecoin-project/rhizome/internal/providerio"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func claimBackendNonce(binding storage.Binding) func(context.Context, pgx.Tx, string, uint64, []string, []byte) error {
	return func(ctx context.Context, tx pgx.Tx, id string, nonce uint64, pieces []string, digest []byte) error {
		var operation pgtype.UUID
		if err := operation.Scan(id); err != nil {
			return err
		}
		role := "add"
		if len(pieces) == 0 {
			role = "create"
		}
		return txmanager.ClaimFWSS(ctx, tx, "storage", operation, []txmanager.FWSSClaim{{
			ChainID: binding.ChainID, FWSS: binding.FWSS, Payer: binding.Payer,
			Nonce: strconv.FormatUint(nonce, 10), Role: role, AuthorizationDigest: digest,
		}})
	}
}

type providerOperations struct {
	commit    *backend.Client
	staging   *providerio.Client
	retrieval string
}

func (p providerOperations) Prepare(ctx context.Context, intent storage.Intent) ([]byte, error) {
	var op backend.Operation
	var err error
	if intent.Creation == nil {
		op, err = p.commit.PrepareCreate(ctx, intent.Nonce)
	} else {
		op, err = p.commit.PrepareAdd(ctx, backendInclusion(intent.Creation), intent.Nonce, intent.PieceCIDs)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(op)
}

func (p providerOperations) Submit(ctx context.Context, request []byte, creation *storage.Inclusion) (string, error) {
	var op backend.Operation
	if err := json.Unmarshal(request, &op); err != nil {
		return "", err
	}
	if op.Kind == backend.Add {
		if creation == nil || !creation.Success || !creation.Finalized || !creation.ProviderTracked ||
			creation.DataSetID != op.DataSetID || creation.ClientDataSetID != op.ClientDataSetID {
			return "", backend.ErrDatasetNotReady
		}
		// Refresh chain evidence without changing the saved authorization,
		// request body, or destination identity.
		op.CreationBlockHash = common.HexToHash(creation.BlockHash)
		op.CreationBlockNumber = creation.BlockNumber
	}
	hash, err := p.commit.Submit(ctx, op)
	if err != nil {
		return "", err
	}
	return hash.Hex(), nil
}

func (p providerOperations) Observe(ctx context.Context, request []byte, originalHash string, previous *storage.Inclusion) (storage.Observation, error) {
	var op backend.Operation
	if err := json.Unmarshal(request, &op); err != nil {
		return storage.Observation{}, err
	}
	var observed storage.Observation
	if previous != nil {
		canonical, err := p.commit.Canonical(ctx, backendInclusion(previous))
		if err != nil {
			return observed, err
		}
		if !canonical {
			observed.Orphaned = true
			return observed, nil
		}
	}
	var hash common.Hash
	if originalHash != "" {
		if err := hash.UnmarshalText([]byte(originalHash)); err != nil {
			return observed, err
		}
	}
	inclusion, err := p.commit.Observe(ctx, op, hash)
	if err != nil {
		return observed, err
	}
	if inclusion != nil {
		observed.Inclusion = &storage.Inclusion{
			TxHash: inclusion.TxHash.Hex(), BlockHash: inclusion.BlockHash.Hex(), BlockNumber: inclusion.BlockNumber,
			DataSetID: inclusion.DataSetID, ClientDataSetID: inclusion.ClientDataSetID, PieceIDs: inclusion.PieceIDs,
			Success: inclusion.Success, Finalized: inclusion.Finalized, ProviderTracked: inclusion.ProviderTracked,
		}
		if !inclusion.Success && originalHash != "" {
			// A reverted send did not consume the FWSS authorization; reissue
			// only when Curio also reports that the saved attempt is retryable.
			observed.Retryable, _ = p.commit.ProviderRetryable(ctx, op, hash)
		}
		return observed, nil
	}
	if originalHash != "" {
		observed.Retryable, err = p.commit.ProviderRetryable(ctx, op, hash)
	}
	return observed, err
}

func backendInclusion(i *storage.Inclusion) *backend.Inclusion {
	return &backend.Inclusion{
		TxHash: common.HexToHash(i.TxHash), BlockHash: common.HexToHash(i.BlockHash), BlockNumber: i.BlockNumber,
		DataSetID: i.DataSetID, ClientDataSetID: i.ClientDataSetID, PieceIDs: i.PieceIDs,
		Success: i.Success, Finalized: i.Finalized, ProviderTracked: i.ProviderTracked,
	}
}

func (p providerOperations) Pull(ctx context.Context, request storage.PullRequest) (storage.PullResult, error) {
	wire := providerio.PullRequest{TransferID: request.ID, PieceCID: request.PieceCID, SourceURL: request.SourceURL, MaxSize: request.ByteLimit}
	// Consult the stable operation first. Only an attributed missing record
	// permits reissuing the same authorized pull; timeouts remain unknown.
	out, err := p.staging.PullStatus(ctx, wire)
	var status *providerio.HTTPError
	if errors.As(err, &status) && status.StatusCode == http.StatusNotFound {
		out, err = p.staging.Pull(ctx, wire)
	}
	if err != nil {
		return storage.PullResult{}, err
	}
	switch out.State {
	case providerio.PullParked:
		return storage.PullResult{PieceCID: out.PieceCID, StagingReference: out.StagingRef,
			RetrievalURL: strings.TrimRight(p.retrieval, "/") + "/" + out.PieceCID, RetainedUntil: out.RetainedUntil}, nil
	case providerio.PullFailed, providerio.PullExpired:
		return storage.PullResult{DefinitiveFailure: true}, nil
	default:
		return storage.PullResult{}, nil
	}
}

func (p providerOperations) Refresh(ctx context.Context, request storage.RefreshRequest) (storage.RefreshResult, error) {
	out, err := p.staging.Refresh(ctx, providerio.RefreshRequest{PieceCID: request.PieceCID,
		StagingRef: request.StagingReference, RetainUntil: request.RetainUntil})
	if err != nil {
		return storage.RefreshResult{}, err
	}
	if out.RetainedUntil.IsZero() {
		return storage.RefreshResult{}, errors.New("provider returned no guaranteed retention deadline")
	}
	return storage.RefreshResult{RetainedUntil: out.RetainedUntil}, nil
}

func runClaims(claims, drain context.Context, run func(context.Context) error, onError func(error)) {
	// SQL-only work does not need a separate drain context. Its transaction
	// either committed or the durable wake is still due.
	for claims.Err() == nil && drain.Err() == nil {
		if err := run(claims); err != nil && claims.Err() == nil {
			onError(err)
		}
		select {
		case <-claims.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func protectionStatus(db *storage.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		piece, err := piececid.ParseText(r.PathValue("pieceCID"))
		if err != nil {
			http.Error(w, "invalid PieceCID", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		progress, err := db.Progress(ctx, piece.String())
		if err != nil {
			http.Error(w, "protection evidence unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(progress)
	}
}
