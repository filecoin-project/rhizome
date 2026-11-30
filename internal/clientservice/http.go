package clientservice

import (
	"context"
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
	core *service
}

func New(cfg Config, db *store.Store, chain *evm.Adapter, obs *telemetry.Instruments) (http.Handler, error) {
	pieceSource, err := newPieceSource(cfg.Route.RetrievalURL)
	if err != nil {
		return nil, errors.New("invalid Curio retrieval endpoint")
	}
	core := &service{chainConfig: cfg.Chain, client: cfg.Client.Hex(), payer: cfg.Client,
		providerID: cfg.ProviderID, route: cfg.Route, pieceSource: pieceSource, db: db, chain: chain, obs: obs}
	return pdphttp.NewHandler(&httpAdapter{core: core}), nil
}

func (a *httpAdapter) Preflight(ctx context.Context, req pdphttp.PreflightRequest) (response pdphttp.PreflightResponse, err error) {
	ctx, done := a.core.obs.StartStep(ctx, "upload_preflight")
	defer func() { done(err) }()
	constraints, err := uploadConstraints(req)
	if err != nil {
		return response, err
	}
	core := a.core
	upload, err := core.db.CreateUpload(ctx, core.client, core.providerID, core.route, constraints)
	if err != nil {
		return response, apiError(http.StatusServiceUnavailable, errUnavailable.Error())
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
		return store.UploadConstraints{}, apiError(http.StatusBadRequest, errPieceSize.Error())
	}
	return constraints, nil
}

func (a *httpAdapter) CreateAndAdd(ctx context.Context, req pdphttp.CreateRequest) (string, error) {
	if !common.IsHexAddress(req.RecordKeeper) || common.HexToAddress(req.RecordKeeper) != a.core.chainConfig.FWSS {
		return "", apiError(http.StatusBadRequest, "unexpected record keeper")
	}
	return a.commitAdd(ctx, nil, req.AddRequest)
}

func (a *httpAdapter) AddPieces(ctx context.Context, dataset uint64, req pdphttp.AddRequest) (string, error) {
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
	op, err := a.core.admit(ctx, req, body.UploadIDs)
	if err != nil {
		return "", admissionHTTPError(err)
	}
	return a.waitHash(ctx, op)
}

func (a *httpAdapter) waitHash(ctx context.Context, op acceptedOperation) (string, error) {
	telemetry.TagOperation(ctx, op.id)
	if op.signed {
		return op.hash, nil
	}

	timer := time.NewTicker(100 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", apiError(http.StatusServiceUnavailable, "operation saved; resend the original signed request to recover its transaction hash")
		case <-timer.C:
			hash, err := a.core.db.FirstHash(ctx, op.id)
			if err != nil {
				return "", apiError(http.StatusServiceUnavailable, errUnavailable.Error())
			}
			if hash != "" {
				return hash, nil
			}
		}
	}
}

func admissionHTTPError(err error) error {
	switch err {
	case errSignedPayload, errAuthorization, errPieceSize, errUploadID, errUnknownUpload:
		return apiError(http.StatusBadRequest, err.Error())
	case errNonceConflict, errUploadConstraints, errSourceLength:
		return apiError(http.StatusConflict, err.Error())
	case errSimulation:
		return apiError(http.StatusUnprocessableEntity, err.Error())
	case errUnavailable, errSourceUnconfirmed:
		return apiError(http.StatusServiceUnavailable, err.Error())
	default:
		return err
	}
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

func (a *httpAdapter) CreateStatus(ctx context.Context, hash string) (pdphttp.CreateStatus, error) {
	op, err := a.status(ctx, hash)
	if err != nil {
		return pdphttp.CreateStatus{}, err
	}
	if !op.Create {
		return pdphttp.CreateStatus{}, apiError(http.StatusNotFound, "operation not found")
	}
	out := pdphttp.CreateStatus{CreateMessageHash: op.Hash, Service: "rhizome", TxStatus: statusName(op.Success), OK: op.Success}
	if op.Success != nil && *op.Success {
		id, err := strconv.ParseUint(op.DatasetID, 10, 64)
		if err != nil {
			return out, err
		}
		pieces, err := parsePieceIDs(op.PieceIDs)
		if err != nil {
			return out, err
		}
		out.DataSetCreated, out.DataSetID, out.ConfirmedPieceIDs, out.ConfirmedTxHash = true, &id, pieces, op.Hash
	}
	return out, nil
}

func (a *httpAdapter) AddStatus(ctx context.Context, dataset uint64, hash string) (pdphttp.AddStatus, error) {
	op, err := a.status(ctx, hash)
	if err != nil {
		return pdphttp.AddStatus{}, err
	}
	if op.Create || op.DatasetID != strconv.FormatUint(dataset, 10) {
		return pdphttp.AddStatus{}, apiError(http.StatusNotFound, "operation not found")
	}
	out := pdphttp.AddStatus{TxHash: op.Hash, DataSetID: dataset, PieceCount: op.PieceCount, TxStatus: statusName(op.Success), AddMessageOK: op.Success}
	if op.Success != nil && *op.Success {
		pieces, err := parsePieceIDs(op.PieceIDs)
		if err != nil {
			return out, err
		}
		out.PiecesAdded, out.ConfirmedPieceIDs, out.ConfirmedTxHash = true, pieces, op.Hash
	}
	return out, nil
}

func (a *httpAdapter) status(ctx context.Context, hash string) (store.AdmissionStatus, error) {
	op, err := a.core.db.StatusByHash(ctx, hash)
	if errors.Is(err, store.ErrNotFound) || (err == nil && op.Client != a.core.client) {
		return op, apiError(http.StatusNotFound, "operation not found")
	}
	if err != nil {
		return op, apiError(http.StatusServiceUnavailable, errUnavailable.Error())
	}
	return op, nil
}

func parsePieceIDs(pieceIDs []string) ([]uint64, error) {
	pieces := make([]uint64, len(pieceIDs))
	for i, value := range pieceIDs {
		id, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			return nil, err
		}
		pieces[i] = id
	}
	return pieces, nil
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
