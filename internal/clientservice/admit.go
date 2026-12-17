package clientservice

import (
	"bytes"
	"context"
	"errors"
	"log/slog"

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

	if prior, err := a.recoverAccepted(ctx, req, key); !errors.Is(err, ErrNotFound) {
		return prior, err
	}

	input, failure := a.prepareAcceptance(ctx, req, key, uploadIDs)
	if failure == nil {
		stepCtx, stepDone := a.obs.StartStep(ctx, "persist_commit")
		op, err := a.db.Accept(stepCtx, input)
		stepDone(err)
		switch {
		case err == nil:
			return op, nil
		case errors.Is(err, ErrConflict):
			// Accept already compared the winner after rolling back the write.
			return AcceptedAdmission{}, errNonceConflict
		case errors.Is(err, storage.ErrStagedSourceUnavailable):
			failure = errSourceUnconfirmed
		case errors.Is(err, txmanager.ErrCreationUnpublished):
			failure = txmanager.ErrCreationUnpublished
		default:
			failure = errUnavailable
		}
	}

	// A concurrent acceptance supersedes a failed fresh check only when the
	// caller authenticates the same request.
	prior, err := a.recoverAccepted(ctx, req, key)
	if errors.Is(err, ErrNotFound) {
		return AcceptedAdmission{}, failure
	}
	return prior, err
}

func (a *service) prepareAcceptance(ctx context.Context, req evm.Request, key NonceKey, uploadIDs []string) (Acceptance, error) {
	var basis *txmanager.Basis
	if req.DataSetID != nil {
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

	stepCtx, stepDone = a.obs.StartStep(ctx, "verify_source")
	minimumUntil := a.minimumSourceDeadline()
	entries, err := a.checkSources(stepCtx, intent.Pieces, uploadIDs, minimumUntil)
	stepDone(err)
	if err != nil {
		return Acceptance{}, err
	}

	stepCtx, stepDone = a.obs.StartStep(ctx, "estimate_commit_gas")
	gas, gasErr := a.chain.EstimateGasLimit(stepCtx, intent.Calldata, intent.Value, intent.View)
	stepDone(gasErr)
	if gasErr == nil {
		evidence, err := a.checkBackendEvidence(ctx, intent.RequiredProfile)
		slog.DebugContext(ctx, "client admission preflight", "chain_id", key.ChainID, "fwss", a.deployment.FWSS,
			"block_hash", intent.View.BlockHash, "block_number", intent.View.BlockNumber,
			"backend_funding", evidence.Funding, "backend_capacity", evidence.Capacity)
		if err != nil {
			return Acceptance{}, err
		}
	}

	// A gas failure may mean the pinned view was orphaned, not that the
	// request failed on the canonical branch.
	if intent.Append != nil {
		canonical, err := a.chain.Canonical(ctx, intent.View.BlockNumber, intent.View.BlockHash)
		if err != nil {
			return Acceptance{}, errUnavailable
		}
		if !canonical {
			return Acceptance{}, txmanager.ErrCreationUnpublished
		}
	}
	if gasErr != nil {
		return Acceptance{}, classifyChainError(gasErr)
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
	var requestID pgtype.UUID
	var lookup evm.CreationLookup
	if req.DataSetID != nil {
		payer := req.Payer.Hex()
		lookup = func(ctx context.Context, view evm.View, clientID uint256.Int) (*evm.Inclusion, string, error) {
			id, inclusion, profile, err := a.db.TrackedCreation(ctx, a.deployment, a.client, payer, clientID, view, a.chain)
			requestID = id
			return inclusion, profile, err
		}
	}
	intent, err := a.chain.VerifyAuthorizationAgainstChain(ctx, req, lookup)
	return intent, requestID, err
}

func (a *service) recoverAccepted(ctx context.Context, req evm.Request, key NonceKey) (AcceptedAdmission, error) {
	prior, err := a.db.findByNonce(ctx, key)
	if errors.Is(err, ErrNotFound) {
		return AcceptedAdmission{}, err
	}
	if errors.Is(err, ErrConflict) {
		// Storage has no retained client route. Authenticate the submitted
		// route before disclosing the collision.
		if req.DataSetID == nil {
			_, err = a.chain.VerifySignedRequest(req, nil)
		} else {
			_, _, err = a.verifyAuthorizationAgainstChain(ctx, req)
		}
		if err != nil {
			return AcceptedAdmission{}, classifyChainError(err)
		}
		return AcceptedAdmission{}, errNonceConflict
	}
	if err != nil {
		return AcceptedAdmission{}, errUnavailable
	}
	var retained *uint256.Int
	if req.DataSetID != nil {
		retained = &prior.ClientDatasetID
	}
	intent, err := a.chain.VerifySignedRequest(req, retained)
	if errors.Is(err, evm.ErrInvalidRequest) && req.DataSetID != nil && !sameOptional(prior.DatasetID, req.DataSetID) {
		// A different route can have a different client-chosen identifier.
		// Only expose the collision to a caller who also authorized that request.
		intent, _, err = a.verifyAuthorizationAgainstChain(ctx, req)
	}
	if err != nil {
		return AcceptedAdmission{}, classifyChainError(err)
	}
	if prior.Role != "add" || prior.Client != a.client || prior.FWSS != a.deployment.FWSS || intent.AddNonce != key.Nonce ||
		!sameOptional(prior.DatasetID, req.DataSetID) || !bytes.Equal(prior.Binding, intent.Binding) {
		return AcceptedAdmission{}, errNonceConflict
	}
	return prior.AcceptedAdmission, nil
}

func classifyChainError(err error) error {
	switch {
	case errors.Is(err, txmanager.ErrCreationUnpublished):
		return txmanager.ErrCreationUnpublished
	case errors.Is(err, evm.ErrInvalidRequest):
		return errAuthorization
	case errors.Is(err, evm.ErrSimulationRejected):
		return errSimulation
	default:
		return errUnavailable
	}
}
