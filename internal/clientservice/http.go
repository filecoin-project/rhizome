package clientservice

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/pdphttp"
	"github.com/filecoin-project/rhizome/internal/piececid"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/telemetry"
	"github.com/filecoin-project/rhizome/internal/witness"
)

type httpAdapter struct {
	core        *service
	tokenDigest [32]byte
}

func New(cfg Config, db *store.Store, chain *evm.Adapter, obs *telemetry.Instruments) (http.Handler, error) {
	pieceSource, err := pdphttp.NewPieceSource(cfg.Route.RetrievalURL, 2*time.Second)
	if err != nil {
		return nil, errors.New("invalid Curio retrieval endpoint")
	}
	core := &service{chainConfig: cfg.Chain, client: cfg.Client.Hex(), payer: cfg.Client,
		providerID: cfg.ProviderID, route: cfg.Route, pieceSource: pieceSource, db: db, chain: chain, obs: obs}
	return pdphttp.NewHandler(&httpAdapter{core: core, tokenDigest: sha256.Sum256([]byte(cfg.Token))}), nil
}

func (a *httpAdapter) authenticate(token string) error {
	digest := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(digest[:], a.tokenDigest[:]) != 1 {
		return apiError(http.StatusUnauthorized, "invalid client credentials")
	}
	return nil
}

func (a *httpAdapter) Preflight(ctx context.Context, token, key string, req pdphttp.PreflightRequest) (response pdphttp.PreflightResponse, err error) {
	ctx, done := a.core.obs.Stage(ctx, "upload_preflight")
	defer func() { done(err) }()
	if err := a.authenticate(token); err != nil {
		return response, err
	}
	if len(key) > 128 {
		return response, apiError(http.StatusBadRequest, "invalid idempotency key")
	}
	constraints, err := uploadConstraints(req)
	if err != nil {
		return response, err
	}
	upload, err := a.core.preflight(ctx, key, constraints)
	if err != nil {
		return response, err
	}
	return pdphttp.PreflightResponse{UploadID: upload.ID, ServiceURL: upload.Route.ServiceURL}, nil
}

func uploadConstraints(req pdphttp.PreflightRequest) (store.UploadConstraints, error) {
	constraints := store.UploadConstraints{Size: req.Size}
	if req.PieceCID != "" {
		piece, err := piececid.ParseText(req.PieceCID)
		if err != nil {
			return store.UploadConstraints{}, apiError(http.StatusBadRequest, "expected a PieceCIDv2")
		}
		size := uint64(piece.RawSize())
		if req.Size != nil && *req.Size != size {
			return store.UploadConstraints{}, apiError(http.StatusBadRequest, "size does not match PieceCID")
		}
		constraints.PieceCID, constraints.Size = piece.String(), &size
	}
	if constraints.Size != nil && (*constraints.Size < 127 || *constraints.Size > witness.MaxRawSize) {
		return store.UploadConstraints{}, apiError(http.StatusBadRequest, "piece size outside devnet bounds")
	}
	return constraints, nil
}

func (a *httpAdapter) CreateAndAdd(ctx context.Context, token string, req pdphttp.CreateRequest) (string, error) {
	if err := a.authenticate(token); err != nil {
		return "", err
	}
	if !common.IsHexAddress(req.RecordKeeper) || common.HexToAddress(req.RecordKeeper) != a.core.chainConfig.FWSS {
		return "", apiError(http.StatusBadRequest, "unexpected record keeper")
	}
	return a.commitAdd(ctx, nil, req.AddRequest)
}

func (a *httpAdapter) AddPieces(ctx context.Context, token string, dataset uint64, req pdphttp.AddRequest) (string, error) {
	if err := a.authenticate(token); err != nil {
		return "", err
	}
	if dataset == 0 {
		return "", apiError(http.StatusBadRequest, "invalid dataset ID")
	}
	return a.commitAdd(ctx, new(big.Int).SetUint64(dataset), req)
}

func (a *httpAdapter) commitAdd(ctx context.Context, dataset *big.Int, body pdphttp.AddRequest) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 9*time.Second)
	defer cancel()
	req, err := addRequest(a.core.payer, dataset, body)
	if err != nil {
		return "", err
	}
	return a.core.commit(ctx, req, body.UploadIDs)
}

func addRequest(payer common.Address, dataset *big.Int, body pdphttp.AddRequest) (evm.Request, error) {
	if len(body.Pieces) == 0 || len(body.Pieces) != len(body.UploadIDs) {
		return evm.Request{}, apiError(http.StatusBadRequest, "expected one upload ID per ordered piece")
	}
	payload, err := hex.DecodeString(strings.TrimPrefix(body.ExtraData, "0x"))
	if err != nil || len(payload) == 0 {
		return evm.Request{}, apiError(http.StatusBadRequest, "invalid signed payload")
	}
	req := evm.Request{Payer: payer, DataSetID: dataset, ExtraData: payload, PieceCIDs: make([]string, len(body.Pieces))}
	for i, piece := range body.Pieces {
		if len(piece.SubPieces) != 1 || piece.PieceCID != piece.SubPieces[0].SubPieceCID || body.UploadIDs[i] == "" {
			return evm.Request{}, apiError(http.StatusBadRequest, "expected unpacked pieces and their upload IDs")
		}
		req.PieceCIDs[i] = piece.PieceCID
	}
	return req, nil
}

func (a *httpAdapter) CreateStatus(ctx context.Context, token, hash string) (pdphttp.CreateStatus, error) {
	if err := a.authenticate(token); err != nil {
		return pdphttp.CreateStatus{}, err
	}
	op, err := a.core.status(ctx, hash)
	if err != nil {
		return pdphttp.CreateStatus{}, err
	}
	if !op.Create {
		return pdphttp.CreateStatus{}, apiError(http.StatusNotFound, "operation not found")
	}
	out := pdphttp.CreateStatus{CreateMessageHash: op.Hash, Service: "rhizome", TxStatus: statusName(op.Success), OK: op.Success}
	if op.Success != nil && *op.Success {
		id, pieces, err := includedIDs(op.DatasetID, op.PieceIDs)
		if err != nil {
			return out, err
		}
		out.DataSetCreated, out.DataSetID, out.ConfirmedPieceIDs, out.ConfirmedTxHash = true, &id, pieces, op.Hash
	}
	return out, nil
}

func (a *httpAdapter) AddStatus(ctx context.Context, token string, dataset uint64, hash string) (pdphttp.AddStatus, error) {
	if err := a.authenticate(token); err != nil {
		return pdphttp.AddStatus{}, err
	}
	op, err := a.core.status(ctx, hash)
	if err != nil {
		return pdphttp.AddStatus{}, err
	}
	if op.Create || op.RoutedDatasetID != strconv.FormatUint(dataset, 10) {
		return pdphttp.AddStatus{}, apiError(http.StatusNotFound, "operation not found")
	}
	out := pdphttp.AddStatus{TxHash: op.Hash, DataSetID: dataset, PieceCount: op.PieceCount, TxStatus: statusName(op.Success), AddMessageOK: op.Success}
	if op.Success != nil && *op.Success {
		_, pieces, err := includedIDs(op.DatasetID, op.PieceIDs)
		if err != nil {
			return out, err
		}
		out.PiecesAdded, out.ConfirmedPieceIDs, out.ConfirmedTxHash = true, pieces, op.Hash
	}
	return out, nil
}

func includedIDs(datasetID string, pieceIDs []string) (uint64, []uint64, error) {
	id, err := strconv.ParseUint(datasetID, 10, 64)
	if err != nil {
		return 0, nil, err
	}
	pieces := make([]uint64, len(pieceIDs))
	for i, value := range pieceIDs {
		pieces[i], err = strconv.ParseUint(value, 10, 64)
		if err != nil {
			return 0, nil, err
		}
	}
	return id, pieces, nil
}

func statusName(success *bool) string {
	if success != nil {
		if *success {
			return "confirmed"
		}
		return "failed"
	}
	return "pending"
}

func apiError(status int, message string) error {
	return &pdphttp.HTTPError{StatusCode: status, Message: message}
}
