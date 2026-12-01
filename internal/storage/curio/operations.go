package curio

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/curio/commitment"
	"github.com/filecoin-project/rhizome/internal/platform/curio/staging"
	"github.com/filecoin-project/rhizome/internal/storage"
)

// Operations adapts Curio commitment and staging calls to Storage effects.
type Operations struct {
	commit    *commitment.Client
	staging   *staging.Client
	retrieval string
}

func NewOperations(commit *commitment.Client, staging *staging.Client, retrieval string) Operations {
	return Operations{commit: commit, staging: staging, retrieval: retrieval}
}

func (p Operations) Prepare(ctx context.Context, intent storage.Intent) ([]byte, error) {
	var op commitment.Operation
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

func (p Operations) Submit(ctx context.Context, request []byte, creation *storage.Inclusion) (string, error) {
	var op commitment.Operation
	if err := json.Unmarshal(request, &op); err != nil {
		return "", err
	}
	if op.Kind == commitment.Add {
		if creation == nil || !creation.Success || !creation.Finalized || !creation.ProviderTracked ||
			creation.DataSetID != op.DataSetID || creation.ClientDataSetID != op.ClientDataSetID {
			return "", commitment.ErrDatasetNotReady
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

func (p Operations) Observe(ctx context.Context, request []byte, originalHash string, previous *storage.Inclusion) (storage.Observation, error) {
	var op commitment.Operation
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

func backendInclusion(i *storage.Inclusion) *commitment.Inclusion {
	return &commitment.Inclusion{
		TxHash: common.HexToHash(i.TxHash), BlockHash: common.HexToHash(i.BlockHash), BlockNumber: i.BlockNumber,
		DataSetID: i.DataSetID, ClientDataSetID: i.ClientDataSetID, PieceIDs: i.PieceIDs,
		Success: i.Success, Finalized: i.Finalized, ProviderTracked: i.ProviderTracked,
	}
}

func (p Operations) Pull(ctx context.Context, request storage.PullRequest) (storage.PullResult, error) {
	wire := staging.PullRequest{TransferID: request.ID, PieceCID: request.PieceCID, SourceURL: request.SourceURL, MaxSize: request.ByteLimit}
	// Consult the stable operation first. Only an attributed missing record
	// permits reissuing the same authorized pull; timeouts remain unknown.
	out, err := p.staging.PullStatus(ctx, wire)
	var status *staging.HTTPError
	if errors.As(err, &status) && status.StatusCode == http.StatusNotFound {
		out, err = p.staging.Pull(ctx, wire)
	}
	if err != nil {
		return storage.PullResult{}, err
	}
	switch out.State {
	case staging.PullParked:
		return storage.PullResult{PieceCID: out.PieceCID, StagingReference: out.StagingRef,
			RetrievalURL: strings.TrimRight(p.retrieval, "/") + "/" + out.PieceCID, RetainedUntil: out.RetainedUntil}, nil
	case staging.PullFailed, staging.PullExpired:
		return storage.PullResult{DefinitiveFailure: true}, nil
	default:
		return storage.PullResult{}, nil
	}
}

func (p Operations) Refresh(ctx context.Context, request storage.RefreshRequest) (storage.RefreshResult, error) {
	out, err := p.staging.Refresh(ctx, staging.RefreshRequest{PieceCID: request.PieceCID,
		StagingRef: request.StagingReference, RetainUntil: request.RetainUntil})
	if err != nil {
		return storage.RefreshResult{}, err
	}
	if out.RetainedUntil.IsZero() {
		return storage.RefreshResult{}, errors.New("provider returned no guaranteed retention deadline")
	}
	return storage.RefreshResult{RetainedUntil: out.RetainedUntil}, nil
}
