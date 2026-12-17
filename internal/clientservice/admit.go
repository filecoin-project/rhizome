package clientservice

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5/pgtype"
)

var (
	errSignedPayload = errors.New("invalid signed payload")
	errAuthorization = errors.New("invalid request authorization")
	errSimulation    = errors.New("contract preflight reverted")
	errNonceConflict = errors.New("authorization nonce already belongs to another request")
	errUnavailable   = errors.New("dependency unavailable; retry the original request")
	errBackendFunds  = errors.New("known backend funding shortfall; retry later")
	errBackendSPs    = errors.New("insufficient eligible backend providers; retry later")
)

// A nonce lookup locates a prior admission; the request's signed authorization
// must still match it.
func (a *service) admit(ctx context.Context, req evm.Request, uploadIDs []string) (AcceptedAdmission, error) {
	nonce, err := req.ExtractAddNonce()
	if err != nil {
		return AcceptedAdmission{}, errSignedPayload
	}
	key := a.nonceKey(nonce)

	prior, err := a.recoverAccepted(ctx, req, key)
	nonceClaimed := errors.Is(err, ErrConflict)
	if !nonceClaimed && !errors.Is(err, ErrNotFound) {
		return prior, err
	}

	input, failure := a.prepareAcceptance(ctx, req, key, uploadIDs, nonceClaimed)
	if failure == nil {
		stepCtx, stepDone := a.obs.StartStep(ctx, "persist_commit")
		op, err := a.db.Accept(stepCtx, input)
		stepDone(err)
		switch {
		case err == nil:
			return op, nil
		case errors.Is(err, ErrConflict):
			// Accept ruled out exact replay and rechecked any append pin.
			return AcceptedAdmission{}, errNonceConflict
		case errors.Is(err, storage.ErrStagedSourceUnavailable):
			failure = errSourceUnconfirmed
		case errors.Is(err, txmanager.ErrCreationNotFound):
			failure = ErrNotFound
		default:
			failure = errUnavailable
		}
	}

	// A concurrent acceptance supersedes a failed fresh check only when the
	// caller authenticates the same request.
	if !nonceClaimed {
		prior, err := a.recoverAccepted(ctx, req, key)
		if !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrConflict) {
			return prior, err
		}
	}
	return AcceptedAdmission{}, failure
}

func (a *service) prepareAcceptance(ctx context.Context, req evm.Request, key NonceKey, uploadIDs []string, nonceClaimed bool) (Acceptance, error) {
	if nonceClaimed && req.DataSetID == nil {
		if _, err := a.chain.VerifySignedRequest(req, nil); err != nil {
			return Acceptance{}, classifyChainError(err)
		}
		return Acceptance{}, errNonceConflict
	}

	var basis *txmanager.Basis
	if req.DataSetID != nil && !nonceClaimed {
		current, err := a.db.CurrentAdmissionBasis(ctx, key.ChainID)
		if err != nil {
			return Acceptance{}, errUnavailable
		}
		basis = &current
	}

	stepCtx, stepDone := a.obs.StartStep(ctx, "verify_commit_authorization")
	intent, creationRequestID, err := a.verifyAuthorizationAgainstChain(stepCtx, req)
	stepDone(err)
	if err != nil {
		return Acceptance{}, classifyChainError(err)
	}
	if nonceClaimed {
		// The applicable creation authenticates the collision. Only fresh
		// admissions need simulation to establish liveness.
		return Acceptance{}, errNonceConflict
	}

	var gas uint64
	if intent.Append != nil {
		// The applicable creation proves identity, not present liveness.
		// Simulate before contacting providers or refreshing staged sources.
		gas, err = a.estimateGas(ctx, intent)
		if viewErr := a.checkAppendView(ctx, intent.View); viewErr != nil {
			return Acceptance{}, viewErr
		}
		if err != nil {
			return Acceptance{}, classifyChainError(err)
		}
	}

	stepCtx, stepDone = a.obs.StartStep(ctx, "verify_source")
	minimumUntil := a.minimumSourceDeadline()
	entries, err := a.checkSources(stepCtx, intent.Pieces, uploadIDs, minimumUntil)
	stepDone(err)
	if err != nil {
		return Acceptance{}, err
	}

	if intent.Append == nil {
		gas, err = a.estimateGas(ctx, intent)
		if err != nil {
			return Acceptance{}, classifyChainError(err)
		}
	}
	evidence, err := a.checkBackendEvidence(ctx, intent.RequiredProfile)
	slog.DebugContext(ctx, "client admission preflight", "chain_id", key.ChainID, "fwss", a.deployment.FWSS,
		"block_hash", intent.View.BlockHash, "block_number", intent.View.BlockNumber,
		"backend_funding", evidence.Funding, "backend_capacity", evidence.Capacity)
	if err != nil {
		return Acceptance{}, err
	}

	if intent.Append != nil {
		if err := a.checkAppendView(ctx, intent.View); err != nil {
			return Acceptance{}, err
		}
	}

	accept := Acceptance{
		AdmissionData: AdmissionData{
			Client: a.client, FWSS: a.deployment.FWSS, Payee: a.cfg.Chain.Payee.Hex(), ClientDatasetID: intent.ClientDataSetID,
			AddNonce: key, Binding: intent.Binding, DatasetID: req.DataSetID,
			RequiredProfile: intent.RequiredProfile,
			Call: txmanager.Call{ChainID: key.ChainID, Sender: a.cfg.Chain.Sender.Hex(), Target: a.cfg.Chain.Verifier.Hex(),
				Value: intent.Value, Data: intent.Calldata, GasLimit: gas},
		},
		Entries: entries, MinimumSourceUntil: minimumUntil, observedBasis: basis,
	}
	if intent.CreateNonce != nil {
		createKey := a.nonceKey(*intent.CreateNonce)
		accept.CreateNonce = &createKey
	}
	if pin := intent.Append; pin != nil {
		accept.AppendCreation = &txmanager.AppendCreation{RequestID: creationRequestID, Block: pin.Creation}
	}
	return accept, nil
}

func (a *service) estimateGas(ctx context.Context, intent evm.Authorization) (uint64, error) {
	stepCtx, stepDone := a.obs.StartStep(ctx, "estimate_commit_gas")
	gas, err := a.chain.EstimateGasLimit(stepCtx, intent.Calldata, intent.Value, intent.View)
	stepDone(err)
	return gas, err
}

func (a *service) checkAppendView(ctx context.Context, view evm.View) error {
	canonical, err := a.chain.Canonical(ctx, view.BlockNumber, view.BlockHash)
	if err != nil {
		return errUnavailable
	}
	if !canonical {
		return ErrNotFound
	}
	return nil
}

func (a *service) nonceKey(nonce uint256.Int) NonceKey {
	return NonceKey{ChainID: a.deployment.ChainID, Payer: a.payer.Hex(), Nonce: nonce}
}

func (a *service) checkBackendEvidence(ctx context.Context, profile string) (BackendEvidence, error) {
	var evidence BackendEvidence
	if a.cfg.BackendEvidence != nil {
		evidence = a.cfg.BackendEvidence()
	}
	if evidence.Funding != KnownShortfall && evidence.Funding != Sufficient {
		evidence.Funding = Unknown
	}
	if evidence.Capacity != KnownShortfall && evidence.Capacity != Sufficient {
		evidence.Capacity = Unknown
	}
	if evidence.Funding == KnownShortfall {
		return evidence, errBackendFunds
	}
	if evidence.Capacity == KnownShortfall {
		return evidence, errBackendSPs
	}
	if assess := a.cfg.HasEnoughEligibleDestinations; assess != nil {
		enough, err := assess(ctx, profile)
		if err != nil {
			return evidence, errUnavailable
		}
		if !enough {
			evidence.Capacity = KnownShortfall
			return evidence, errBackendSPs
		}
	}
	return evidence, nil
}

func (a *service) verifyAuthorizationAgainstChain(ctx context.Context, req evm.Request) (evm.Authorization, pgtype.UUID, error) {
	if req.DataSetID == nil {
		intent, err := a.chain.VerifyAuthorizationAgainstChain(ctx, req, nil)
		return intent, pgtype.UUID{}, err
	}
	route := appendRoute{Deployment: a.deployment, client: a.client, payer: strings.ToLower(a.payer.Hex()),
		payee: strings.ToLower(a.cfg.Chain.Payee.Hex()), sender: strings.ToLower(a.cfg.Chain.Sender.Hex()),
		target: strings.ToLower(a.cfg.Chain.Verifier.Hex())}
	creation, err := a.db.publishedAppendCreation(ctx, route, *req.DataSetID)
	if err != nil {
		return evm.Authorization{}, pgtype.UUID{}, err
	}
	intent, err := a.chain.VerifyAuthorizationAgainstChain(ctx, req, &evm.AppendBinding{
		DatasetID: *req.DataSetID, ClientDatasetID: creation.clientID, Payer: a.payer,
		Payee: a.cfg.Chain.Payee, Creation: creation.pin.Block,
	})
	intent.RequiredProfile = creation.profile
	return intent, creation.pin.RequestID, err
}

func (a *service) recoverAccepted(ctx context.Context, req evm.Request, key NonceKey) (AcceptedAdmission, error) {
	prior, err := a.db.findByNonce(ctx, key)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
		return AcceptedAdmission{}, err
	}
	if err != nil {
		return AcceptedAdmission{}, errUnavailable
	}
	if prior.Role != "add" || prior.Client != a.client || prior.FWSS != a.deployment.FWSS ||
		!sameOptional(prior.DatasetID, req.DataSetID) {
		return AcceptedAdmission{}, ErrConflict
	}

	var retained *uint256.Int
	if req.DataSetID != nil {
		retained = &prior.ClientDatasetID
	}
	intent, err := a.chain.VerifySignedRequest(req, retained)
	if err != nil || intent.AddNonce != key.Nonce || !bytes.Equal(prior.Binding, intent.Binding) {
		// A retained binding only grants exact replay. Authenticate the
		// submitted route normally before disclosing a nonce collision.
		return AcceptedAdmission{}, ErrConflict
	}
	return prior.AcceptedAdmission, nil
}

func classifyChainError(err error) error {
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, evm.ErrDataSetNotLive):
		return ErrNotFound
	case errors.Is(err, evm.ErrInvalidRequest):
		return errAuthorization
	case errors.Is(err, evm.ErrSimulationRejected):
		return errSimulation
	default:
		return errUnavailable
	}
}
