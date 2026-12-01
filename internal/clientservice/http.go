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
	"github.com/filecoin-project/rhizome/internal/platform/curio/staging"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/protocol/pdphttp"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"

	"github.com/filecoin-project/rhizome/internal/platform/devnetwitness"
	"github.com/filecoin-project/rhizome/internal/platform/telemetry"
)

type httpAdapter struct {
	core *service
}

func (a *httpAdapter) Preflight(ctx context.Context, req pdphttp.PreflightRequest) (response pdphttp.PreflightResponse, err error) {
	ctx, done := a.core.obs.StartStep(ctx, "upload_preflight")
	defer func() { done(err) }()
	constraints, err := uploadConstraints(req)
	if err != nil {
		return response, err
	}
	core := a.core
	cfg := core.cfg
	if cfg.Assessment == nil || cfg.LookupUpload == nil || cfg.GrantSigner == nil || cfg.GrantTTL <= time.Second ||
		cfg.Refresh == nil || cfg.MinimumRetention <= 0 {
		return response, apiError(http.StatusServiceUnavailable, "direct upload is not configured")
	}
	id, eligible := cfg.Assessment.SelectUpload()
	if !eligible {
		return response, apiError(http.StatusServiceUnavailable, "no eligible direct upload provider")
	}
	provider, found := cfg.LookupUpload(id)
	validURL := staging.ValidHTTPSURL
	if provider.NativeDevnet {
		validURL = pdphttp.ValidLoopbackURL
	}
	if !found || provider.ID != ProviderID(id) || provider.ID == "" || provider.Audience == "" ||
		!validURL(provider.CreationURL) || !validURL(provider.Route.RetrievalURL) || !validURL(provider.Route.ServiceURL) ||
		provider.MaxSize < 127 || provider.MaxSize > devnetwitness.MaxRawSize {
		return response, apiError(http.StatusServiceUnavailable, "no eligible direct upload provider")
	}
	if constraints.Size != nil && *constraints.Size > provider.MaxSize {
		return response, apiError(http.StatusBadRequest, "piece exceeds the provider upload size limit")
	}
	provider.Route.CreationURL = provider.CreationURL
	constraints.MaxSize = provider.MaxSize
	constraints.CreationDeadline = time.Now().UTC().Add(cfg.GrantTTL).Truncate(time.Second)
	upload, err := core.db.CreateDeploymentUpload(ctx, core.deployment, core.client, provider.ID, provider.Route, constraints)
	if err != nil {
		return response, apiError(http.StatusServiceUnavailable, errUnavailable.Error())
	}
	response = pdphttp.PreflightResponse{
		UploadID: upload.ID, CreationURL: upload.Route.CreationURL,
		MaxSize: upload.Constraints.MaxSize, CreationExpiresAt: upload.Constraints.CreationDeadline,
	}
	if provider.NativeDevnet {
		response.UploadProtocol, response.ServiceURL = pdphttp.CurioPDPStreaming, upload.Route.ServiceURL
		return response, nil
	}
	grant, err := cfg.GrantSigner.UploadCreationGrant(staging.CreationGrant{
		Audience: provider.Audience, UploadID: upload.ID, MaxSize: upload.Constraints.MaxSize,
		Size: upload.Constraints.Size, PieceCID: upload.Constraints.PieceCID, ExpiresAt: upload.Constraints.CreationDeadline,
	})
	if err != nil {
		return response, apiError(http.StatusServiceUnavailable, errUnavailable.Error())
	}
	response.UploadGrant = grant
	return response, nil
}

func uploadConstraints(req pdphttp.PreflightRequest) (UploadConstraints, error) {
	constraints := UploadConstraints{Size: req.Size}
	if req.PieceCID != "" {
		piece, err := piececid.ParseText(req.PieceCID)
		if err != nil {
			return UploadConstraints{}, apiError(http.StatusBadRequest, "expected a PieceCIDv2")
		}
		size := uint64(piece.RawSize())
		if req.Size != nil && *req.Size != size {
			return UploadConstraints{}, apiError(http.StatusBadRequest, "size does not match PieceCID")
		}
		constraints.PieceCID, constraints.Size = piece.String(), &size
	}
	if constraints.Size != nil && (*constraints.Size < 127 || *constraints.Size > devnetwitness.MaxRawSize) {
		return UploadConstraints{}, apiError(http.StatusBadRequest, errPieceSize.Error())
	}
	return constraints, nil
}

func (a *httpAdapter) CreateAndAdd(ctx context.Context, req pdphttp.CreateRequest) (string, error) {
	if !common.IsHexAddress(req.RecordKeeper) || common.HexToAddress(req.RecordKeeper) != a.core.cfg.Chain.FWSS {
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

const commitWait = 9 * time.Second

func (a *httpAdapter) commitAdd(ctx context.Context, dataset *big.Int, body pdphttp.AddRequest) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, commitWait)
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
	case errUnavailable, errSourceUnconfirmed, errBackendFunds, errBackendSPs:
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
		out.DataSetCreated, out.DataSetID, out.ConfirmedPieceIDs, out.ConfirmedTxHash = true, &id, pieces, op.ConfirmedHash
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
		out.PiecesAdded, out.ConfirmedPieceIDs, out.ConfirmedTxHash = true, pieces, op.ConfirmedHash
	}
	return out, nil
}

func (a *httpAdapter) status(ctx context.Context, hash string) (AdmissionStatus, error) {
	op, err := a.core.db.DeploymentStatusByHash(ctx, a.core.deployment, hash)
	if errors.Is(err, ErrNotFound) || (err == nil && op.Client != a.core.client) {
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
