package clientservice

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/pdphttp"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/telemetry"
)

const maxPieceSize = 64 << 20

type providerRoute struct {
	ServiceURL   string
	RetrievalURL string
}

type Config struct {
	Chain                                           evm.Config
	Client                                          common.Address
	Token, ProviderServiceURL, ProviderRetrievalURL string
}

type service struct {
	chainConfig evm.Config
	client      string
	payer       common.Address
	tokenDigest [32]byte
	provider    string
	pieceSource *pdphttp.PieceSource
	db          *store.Store
	chain       *evm.Adapter
	obs         *telemetry.Instruments
}

func New(cfg Config, db *store.Store, chain *evm.Adapter, obs *telemetry.Instruments) (http.Handler, error) {
	provider, err := json.Marshal(providerRoute{cfg.ProviderServiceURL, cfg.ProviderRetrievalURL})
	if err != nil {
		return nil, err
	}
	pieceSource, err := pdphttp.NewPieceSource(cfg.ProviderRetrievalURL, 2*time.Second)
	if err != nil {
		return nil, errors.New("invalid Curio retrieval endpoint")
	}
	a := &service{chainConfig: cfg.Chain, client: cfg.Client.Hex(), payer: cfg.Client, tokenDigest: sha256.Sum256([]byte(cfg.Token)), provider: string(provider), pieceSource: pieceSource, db: db, chain: chain, obs: obs}
	return pdphttp.NewHandler(a), nil
}

func (a *service) authenticate(token string) error {
	digest := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(digest[:], a.tokenDigest[:]) != 1 {
		return apiError(http.StatusUnauthorized, "invalid client credentials")
	}
	return nil
}

func (a *service) Preflight(ctx context.Context, token, key string, req pdphttp.PreflightRequest) (response pdphttp.PreflightResponse, err error) {
	ctx, done := a.obs.Stage(ctx, "upload_preflight")
	defer func() { done(err) }()
	if err := a.authenticate(token); err != nil {
		return response, err
	}
	if len(key) > 128 {
		return response, apiError(http.StatusBadRequest, "invalid idempotency key")
	}
	if req.PieceCID != "" {
		piece, err := evm.DecodePieceCID(req.PieceCID)
		if err != nil || piece.RawSize <= 0 {
			return response, apiError(http.StatusBadRequest, "expected a PieceCIDv2")
		}
		size := uint64(piece.RawSize)
		if req.Size != nil && *req.Size != size {
			return response, apiError(http.StatusBadRequest, "size does not match PieceCID")
		}
		req.PieceCID = piece.CID
		req.Size = &size
	}
	if req.Size != nil && (*req.Size < 127 || *req.Size > maxPieceSize) {
		return response, apiError(http.StatusBadRequest, "piece size outside devnet bounds")
	}
	binding, err := json.Marshal(req)
	if err != nil {
		return response, err
	}
	upload, err := a.db.CreateUpload(ctx, a.client, key, a.provider, binding)
	if errors.Is(err, store.ErrConflict) {
		return response, apiError(http.StatusConflict, "upload key already used with different parameters")
	}
	if err != nil {
		return response, unavailable()
	}
	var route providerRoute
	if err := json.Unmarshal([]byte(upload.Provider), &route); err != nil {
		return response, err
	}
	return pdphttp.PreflightResponse{UploadID: upload.ID, ServiceURL: route.ServiceURL}, nil
}

func (a *service) CreateAndAdd(ctx context.Context, token string, req pdphttp.CreateRequest) (string, error) {
	if err := a.authenticate(token); err != nil {
		return "", err
	}
	if !common.IsHexAddress(req.RecordKeeper) || common.HexToAddress(req.RecordKeeper) != a.chainConfig.FWSS {
		return "", apiError(http.StatusBadRequest, "unexpected record keeper")
	}
	return a.commit(ctx, nil, req.AddRequest)
}

func (a *service) AddPieces(ctx context.Context, token string, dataset uint64, req pdphttp.AddRequest) (string, error) {
	if err := a.authenticate(token); err != nil {
		return "", err
	}
	if dataset == 0 {
		return "", apiError(http.StatusBadRequest, "invalid dataset ID")
	}
	return a.commit(ctx, new(big.Int).SetUint64(dataset), req)
}

func (a *service) commit(ctx context.Context, dataset *big.Int, body pdphttp.AddRequest) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 9*time.Second)
	defer cancel()
	if len(body.Pieces) == 0 || len(body.Pieces) != len(body.UploadIDs) {
		return "", apiError(http.StatusBadRequest, "expected one upload ID per ordered piece")
	}
	payload, err := hex.DecodeString(strings.TrimPrefix(body.ExtraData, "0x"))
	if err != nil || len(payload) == 0 {
		return "", apiError(http.StatusBadRequest, "invalid signed payload")
	}
	req := evm.Request{Payer: a.payer, DataSetID: dataset, ExtraData: payload, PieceCIDs: make([]string, len(body.Pieces))}
	for i, piece := range body.Pieces {
		if len(piece.SubPieces) != 1 || piece.PieceCID != piece.SubPieces[0].SubPieceCID || body.UploadIDs[i] == "" {
			return "", apiError(http.StatusBadRequest, "expected unpacked pieces and their upload IDs")
		}
		req.PieceCIDs[i] = piece.PieceCID
	}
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
	entries, err := a.checkSources(stageCtx, intent.Pieces, body.UploadIDs)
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
	if dataset != nil {
		accept.RoutedDatasetID = dataset.String()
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

func (a *service) checkSources(ctx context.Context, pieces []evm.Piece, ids []string) ([]store.Entry, error) {
	entries := make([]store.Entry, len(pieces))
	checked := make(map[string]struct{}, len(pieces))
	for i, piece := range pieces {
		if piece.RawSize < 127 || piece.RawSize > maxPieceSize {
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
		var bound pdphttp.PreflightRequest
		if err := json.Unmarshal(upload.RequestBinding, &bound); err != nil {
			return nil, err
		}
		if (bound.PieceCID != "" && bound.PieceCID != piece.CID) || (bound.Size != nil && *bound.Size != uint64(piece.RawSize)) {
			return nil, apiError(http.StatusConflict, "piece does not match upload constraints")
		}
		entries[i] = store.Entry{UploadID: upload.ID, PieceCID: piece.CID}
		checkKey := upload.Provider + "\x00" + piece.CID
		if _, ok := checked[checkKey]; ok {
			continue
		}
		source := a.pieceSource
		if upload.Provider != a.provider {
			var route providerRoute
			if err := json.Unmarshal([]byte(upload.Provider), &route); err != nil {
				return nil, err
			}
			source, err = pdphttp.NewPieceSource(route.RetrievalURL, 2*time.Second)
			if err != nil {
				return nil, err
			}
		}
		err = source.Head(ctx, piece.CID, uint64(piece.RawSize))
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

func (a *service) status(ctx context.Context, token, hash string) (store.Admission, error) {
	if err := a.authenticate(token); err != nil {
		return store.Admission{}, err
	}
	op, err := a.db.GetByHash(ctx, hash)
	if errors.Is(err, store.ErrNotFound) || (err == nil && op.Client != a.client) {
		return op, apiError(http.StatusNotFound, "operation not found")
	}
	if err != nil {
		return op, unavailable()
	}
	return op, nil
}

func (a *service) CreateStatus(ctx context.Context, token, hash string) (pdphttp.CreateStatus, error) {
	op, err := a.status(ctx, token, hash)
	if err != nil {
		return pdphttp.CreateStatus{}, err
	}
	if op.CreateNonce == nil {
		return pdphttp.CreateStatus{}, apiError(http.StatusNotFound, "operation not found")
	}
	out := pdphttp.CreateStatus{CreateMessageHash: op.Signed.Hash, Service: "rhizome", TxStatus: statusName(op)}
	if receipt := op.Receipt; receipt != nil {
		out.OK = &receipt.Success
		if receipt.Success {
			id, pieces, err := includedIDs(receipt)
			if err != nil {
				return out, err
			}
			out.DataSetCreated, out.DataSetID, out.ConfirmedPieceIDs, out.ConfirmedTxHash = true, &id, pieces, op.Signed.Hash
		}
	}
	return out, nil
}

func (a *service) AddStatus(ctx context.Context, token string, dataset uint64, hash string) (pdphttp.AddStatus, error) {
	op, err := a.status(ctx, token, hash)
	if err != nil {
		return pdphttp.AddStatus{}, err
	}
	if op.CreateNonce != nil || op.RoutedDatasetID != strconv.FormatUint(dataset, 10) {
		return pdphttp.AddStatus{}, apiError(http.StatusNotFound, "operation not found")
	}
	out := pdphttp.AddStatus{TxHash: op.Signed.Hash, DataSetID: dataset, PieceCount: len(op.Entries), TxStatus: statusName(op)}
	if receipt := op.Receipt; receipt != nil {
		out.AddMessageOK = &receipt.Success
		if receipt.Success {
			_, pieces, err := includedIDs(receipt)
			if err != nil {
				return out, err
			}
			out.PiecesAdded, out.ConfirmedPieceIDs, out.ConfirmedTxHash = true, pieces, op.Signed.Hash
		}
	}
	return out, nil
}

func includedIDs(receipt *store.Receipt) (uint64, []uint64, error) {
	id, err := strconv.ParseUint(receipt.DatasetID, 10, 64)
	if err != nil {
		return 0, nil, err
	}
	pieces := make([]uint64, len(receipt.PieceIDs))
	for i, value := range receipt.PieceIDs {
		pieces[i], err = strconv.ParseUint(value, 10, 64)
		if err != nil {
			return 0, nil, err
		}
	}
	return id, pieces, nil
}

func statusName(op store.Admission) string {
	if op.Receipt != nil {
		if op.Receipt.Success {
			return "confirmed"
		}
		return "failed"
	}
	return "pending"
}

func apiError(status int, message string) error {
	return &pdphttp.HTTPError{StatusCode: status, Message: message}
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
