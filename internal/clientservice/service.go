package clientservice

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"net/http"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/pdphttp"
	"github.com/filecoin-project/rhizome/internal/piececid"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/telemetry"
	"github.com/filecoin-project/rhizome/internal/witness"
)

type Config struct {
	Chain      evm.Config
	Client     common.Address
	Token      string
	ProviderID store.ProviderID
	Route      store.ProviderRoute
}

type service struct {
	chainConfig evm.Config
	client      string
	payer       common.Address
	providerID  store.ProviderID
	route       store.ProviderRoute
	pieceSource *pdphttp.PieceSource
	db          *store.Store
	chain       *evm.Adapter
	obs         *telemetry.Instruments
}

func (a *service) preflight(ctx context.Context, key string, constraints store.UploadConstraints) (store.Upload, error) {
	upload, err := a.db.CreateUpload(ctx, a.client, key, a.providerID, a.route, constraints)
	if errors.Is(err, store.ErrConflict) {
		return upload, apiError(http.StatusConflict, "upload key already used with different parameters")
	}
	if err != nil {
		return upload, unavailable()
	}
	return upload, nil
}

func (a *service) commit(ctx context.Context, req evm.Request, uploadIDs []string) (string, error) {
	nonce, err := evm.RequestAddNonce(req)
	if err != nil {
		return "", apiError(http.StatusBadRequest, "invalid signed payload")
	}
	key := a.nonceKey(nonce)
	if prior, err := a.replay(ctx, req, key); !errors.Is(err, store.ErrNotFound) {
		if err != nil {
			return "", err
		}
		return a.waitHash(ctx, prior)
	}
	stageCtx, finishAuthorize := a.obs.Stage(ctx, "authorize_commit")
	intent, err := a.chain.Authorize(stageCtx, req)
	finishAuthorize(err)
	if err != nil {
		return a.retryBeforeFailure(ctx, req, key, chainError(err))
	}
	stageCtx, finishSource := a.obs.Stage(ctx, "verify_source")
	entries, err := a.checkSources(stageCtx, intent.Pieces, uploadIDs)
	finishSource(err)
	if err != nil {
		return a.retryBeforeFailure(ctx, req, key, err)
	}
	stageCtx, finishSimulate := a.obs.Stage(ctx, "simulate_commit")
	gas, err := a.chain.Preflight(stageCtx, intent.Calldata, intent.Value, intent.View)
	finishSimulate(err)
	if err != nil {
		return a.retryBeforeFailure(ctx, req, key, chainError(err))
	}
	accept := store.Acceptance{
		Client: a.client, ClientDatasetID: intent.ClientDataSetID.String(), AddNonce: key, Binding: intent.Binding, Entries: entries,
		PreflightBlockHash: intent.View.BlockHash.Hex(), PreflightBlockNumber: intent.View.BlockNumber,
		Call: store.Call{ChainID: key.ChainID, Sender: a.chainConfig.Sender.Hex(), Target: a.chainConfig.Verifier.Hex(), Value: intent.Value.String(), Data: intent.Calldata, GasLimit: gas},
	}
	if intent.CreateNonce != nil {
		createKey := a.nonceKey(intent.CreateNonce)
		accept.CreateNonce = &createKey
	}
	if req.DataSetID != nil {
		accept.RoutedDatasetID = req.DataSetID.String()
	}
	stageCtx, finishAccept := a.obs.Stage(ctx, "persist_commit")
	op, err := a.db.Accept(stageCtx, accept)
	finishAccept(err)
	if errors.Is(err, store.ErrConflict) {
		return "", nonceConflict()
	}
	if err != nil {
		return "", unavailable()
	}
	return a.waitHash(ctx, op)
}

func (a *service) checkSources(ctx context.Context, pieces []piececid.Piece, ids []string) ([]store.Entry, error) {
	entries := make([]store.Entry, len(pieces))
	type sourceKey struct{ retrievalURL, cid string }
	checked := make(map[sourceKey]struct{}, len(pieces))
	for i, piece := range pieces {
		size := piece.RawSize()
		if size < 127 || size > witness.MaxRawSize {
			return nil, apiError(http.StatusBadRequest, "piece size outside devnet bounds")
		}
		if len(ids[i]) != 36 {
			return nil, apiError(http.StatusBadRequest, "invalid upload ID")
		}
		upload, err := a.db.GetUpload(ctx, a.client, ids[i])
		if errors.Is(err, store.ErrNotFound) {
			return nil, apiError(http.StatusBadRequest, "unknown upload ID")
		}
		if err != nil {
			return nil, unavailable()
		}
		bound := upload.Constraints
		cid := piece.String()
		if (bound.PieceCID != "" && bound.PieceCID != cid) || (bound.Size != nil && *bound.Size != uint64(size)) {
			return nil, apiError(http.StatusConflict, "piece does not match upload constraints")
		}
		entries[i] = store.Entry{UploadID: upload.ID, PieceCID: cid}
		checkKey := sourceKey{upload.Route.RetrievalURL, cid}
		if _, ok := checked[checkKey]; ok {
			continue
		}
		source := a.pieceSource
		if upload.Route.RetrievalURL != a.route.RetrievalURL {
			source, err = pdphttp.NewPieceSource(upload.Route.RetrievalURL, 2*time.Second)
			if err != nil {
				return nil, err
			}
		}
		err = source.Head(ctx, cid, uint64(size))
		if errors.Is(err, pdphttp.ErrPieceSizeMismatch) {
			return nil, apiError(http.StatusConflict, "provider length does not match the signed piece")
		}
		if err != nil {
			return nil, apiError(http.StatusServiceUnavailable, "provider has not confirmed the staged piece")
		}
		checked[checkKey] = struct{}{}
	}
	return entries, nil
}

func (a *service) nonceKey(nonce *big.Int) store.NonceKey {
	return store.NonceKey{ChainID: a.chainConfig.ChainID.String(), FWSS: a.chainConfig.FWSS.Hex(), Payer: a.payer.Hex(), Nonce: nonce.String()}
}

func (a *service) replay(ctx context.Context, req evm.Request, key store.NonceKey) (store.Admission, error) {
	prior, err := a.db.FindByNonce(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		return prior, err
	}
	if err != nil {
		return prior, unavailable()
	}
	var retained *big.Int
	if req.DataSetID != nil {
		var ok bool
		retained, ok = new(big.Int).SetString(prior.ClientDatasetID, 10)
		if !ok {
			return prior, errors.New("invalid retained dataset identity")
		}
	}
	intent, err := a.chain.AuthorizeReplay(req, retained)
	if errors.Is(err, evm.ErrInvalidRequest) && req.DataSetID != nil && prior.RoutedDatasetID != req.DataSetID.String() {
		// A different route can have a different client-chosen identifier.
		// Only expose the collision to a caller who also authorized that request.
		intent, err = a.chain.Authorize(ctx, req)
	}
	if err != nil {
		return prior, chainError(err)
	}
	if prior.Client != a.client || prior.AddNonce.Nonce != key.Nonce || !bytes.Equal(prior.Binding, intent.Binding) {
		return prior, nonceConflict()
	}
	return prior, nil
}

func (a *service) retryBeforeFailure(ctx context.Context, req evm.Request, key store.NonceKey, failure error) (string, error) {
	prior, err := a.replay(ctx, req, key)
	if errors.Is(err, store.ErrNotFound) {
		return "", failure
	}
	if err != nil {
		return "", err
	}
	return a.waitHash(ctx, prior)
}

func (a *service) waitHash(ctx context.Context, op store.Admission) (string, error) {
	telemetry.TagOperation(ctx, op.ID)
	if op.Signed != nil {
		return op.Signed.Hash, nil
	}
	timer := time.NewTicker(100 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", apiError(http.StatusServiceUnavailable, "operation saved; replay the original signed request for its transaction hash")
		case <-timer.C:
			hash, err := a.db.FirstHash(ctx, op.ID)
			if err != nil {
				return "", unavailable()
			}
			if hash != "" {
				return hash, nil
			}
		}
	}
}

func (a *service) status(ctx context.Context, hash string) (store.AdmissionStatus, error) {
	op, err := a.db.StatusByHash(ctx, hash)
	if errors.Is(err, store.ErrNotFound) || (err == nil && op.Client != a.client) {
		return op, apiError(http.StatusNotFound, "operation not found")
	}
	if err != nil {
		return op, unavailable()
	}
	return op, nil
}

func unavailable() error {
	return apiError(http.StatusServiceUnavailable, "dependency unavailable; retry the original request")
}

func nonceConflict() error {
	return apiError(http.StatusConflict, "authorization nonce already belongs to another request")
}

func chainError(err error) error {
	switch {
	case errors.Is(err, evm.ErrInvalidRequest):
		return apiError(http.StatusBadRequest, "invalid request authorization")
	case errors.Is(err, evm.ErrSimulationRejected):
		return apiError(http.StatusUnprocessableEntity, "contract preflight reverted")
	default:
		return unavailable()
	}
}
