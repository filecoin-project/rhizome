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
	errBackendSPs    = errors.New("fewer than three eligible backend providers; retry later")
)

type acceptedOperation struct {
	id     string
	hash   string
	signed bool
}

// A nonce lookup locates a prior admission; the request's signed authorization
// must still match it.
func (a *service) admit(ctx context.Context, req evm.Request, uploadIDs []string) (acceptedOperation, error) {
	nonce, err := req.ExtractAddNonce()
	if err != nil {
		return acceptedOperation{}, errSignedPayload
	}
	key := a.nonceKey(nonce)

	if prior, err := a.recoverAccepted(ctx, req, key); !errors.Is(err, ErrNotFound) {
		return prior, err
	}

	var basis *txmanager.Basis
	if req.DataSetID != nil {
		current, err := a.db.CurrentAdmissionBasis(ctx, key.ChainID)
		if err != nil {
			return a.recoverAcceptedOrFail(ctx, req, key, errUnavailable)
		}
		basis = &current
	}

	stepCtx, stepDone := a.obs.StartStep(ctx, "verify_commit_authorization")
	intent, creationRequestID, err := a.verifyAuthorizationAgainstChain(stepCtx, req)
	stepDone(err)
	if err != nil {
		return a.recoverAcceptedOrFail(ctx, req, key, classifyChainError(err))
	}

	stepCtx, stepDone = a.obs.StartStep(ctx, "verify_source")
	entries, err := a.checkSources(stepCtx, intent.Pieces, uploadIDs)
	stepDone(err)
	if err != nil {
		return a.recoverAcceptedOrFail(ctx, req, key, err)
	}

	stepCtx, stepDone = a.obs.StartStep(ctx, "estimate_commit_gas")
	gas, err := a.chain.EstimateGasLimit(stepCtx, intent.Calldata, intent.Value, intent.View)
	stepDone(err)
	if err != nil {
		return a.recoverAcceptedOrFail(ctx, req, key, classifyChainError(err))
	}

	evidence, err := a.checkBackendEvidence()
	slog.DebugContext(ctx, "client admission preflight", "chain_id", key.ChainID, "fwss", a.deployment.FWSS,
		"block_hash", intent.View.BlockHash, "block_number", intent.View.BlockNumber,
		"backend_funding", evidence.Funding, "backend_capacity", evidence.Capacity)
	if err != nil {
		return a.recoverAcceptedOrFail(ctx, req, key, err)
	}
	if count := a.cfg.EligibleDestinations; count != nil {
		eligible, err := count(ctx, intent.RequiredProfile)
		if err != nil {
			return a.recoverAcceptedOrFail(ctx, req, key, errUnavailable)
		}
		if eligible < 3 {
			return a.recoverAcceptedOrFail(ctx, req, key, errBackendSPs)
		}
	}

	accept := Acceptance{
		Client: a.client, FWSS: a.deployment.FWSS, Payee: a.cfg.Chain.Payee.Hex(), ClientDatasetID: intent.ClientDataSetID,
		AddNonce: key, Binding: intent.Binding, Entries: entries,
		RequiredProfile: intent.RequiredProfile,
		observedBasis: basis,
		Call: txmanager.Call{ChainID: key.ChainID, Sender: a.cfg.Chain.Sender.Hex(), Target: a.cfg.Chain.Verifier.Hex(), Value: intent.Value, Data: intent.Calldata, GasLimit: gas},
	}
	if intent.CreateNonce != nil {
		createKey := a.nonceKey(*intent.CreateNonce)
		accept.CreateNonce = &createKey
	}
	accept.DatasetID = req.DataSetID
	if pin := intent.Append; pin != nil {
		accept.AppendCreation = &txmanager.AppendCreation{RequestID: creationRequestID, Block: pin.Creation}
		canonical, err := a.chain.Canonical(ctx, intent.View.BlockNumber, intent.View.BlockHash)
		if err != nil || !canonical {
			return a.recoverAcceptedOrFail(ctx, req, key, errUnavailable)
		}
	}
	accept.MinimumSourceUntil = a.minimumSourceDeadline()
	// Accept atomically saves the intent and claims its nonces. After a
	// uniqueness rollback it returns the equivalent winner, or ErrConflict.
	stepCtx, stepDone = a.obs.StartStep(ctx, "persist_commit")
	op, err := a.db.Accept(stepCtx, accept)
	stepDone(err)

	if errors.Is(err, ErrConflict) {
		return acceptedOperation{}, errNonceConflict
	}
	if errors.Is(err, storage.ErrStagedSourceUnavailable) {
		return a.recoverAcceptedOrFail(ctx, req, key, errSourceUnconfirmed)
	}
	if err != nil {
		return a.recoverAcceptedOrFail(ctx, req, key, errUnavailable)
	}
	return acceptedIdentity(op), nil
}

func acceptedIdentity(op Admission) acceptedOperation {
	accepted := acceptedOperation{id: op.ID}
	if op.Signed != nil {
		accepted.hash = op.Signed.Hash
		accepted.signed = true
	}
	return accepted
}

func (a *service) nonceKey(nonce uint256.Int) NonceKey {
	return NonceKey{ChainID: a.deployment.ChainID, Payer: a.payer.Hex(), Nonce: nonce}
}

func (a *service) checkBackendEvidence() (BackendEvidence, error) {
	var evidence BackendEvidence
	if a.cfg.BackendEvidence != nil {
		evidence = a.cfg.BackendEvidence()
	}
	if a.cfg.Assessment != nil && a.cfg.Assessment.ConfiguredReplicaCount() < 3 {
		evidence.Capacity = KnownShortfall
	}
	if evidence.Funding == KnownShortfall {
		return evidence, errBackendFunds
	}
	if evidence.Capacity == KnownShortfall {
		return evidence, errBackendSPs
	}
	if evidence.Funding != Sufficient {
		evidence.Funding = Unknown
	}
	if evidence.Capacity != Sufficient {
		evidence.Capacity = Unknown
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

func (a *service) recoverAccepted(ctx context.Context, req evm.Request, key NonceKey) (acceptedOperation, error) {
	prior, err := a.db.FindByNonce(ctx, key)
	if errors.Is(err, ErrNotFound) {
		return acceptedOperation{}, err
	}
	if err != nil {
		return acceptedOperation{}, errUnavailable
	}
	var retained *uint256.Int
	if req.DataSetID != nil {
		retained = &prior.ClientDatasetID
	}
	intent, err := a.chain.VerifySignedRequest(req, retained)
	if errors.Is(err, evm.ErrInvalidRequest) && req.DataSetID != nil && !sameDataset(prior.DatasetID, req.DataSetID) {
		// A different route can have a different client-chosen identifier.
		// Only expose the collision to a caller who also authorized that request.
		intent, _, err = a.verifyAuthorizationAgainstChain(ctx, req)
	}
	if err != nil {
		return acceptedOperation{}, classifyChainError(err)
	}
	if prior.Client != a.client || prior.FWSS != a.deployment.FWSS || prior.AddNonce.Nonce != key.Nonce || !bytes.Equal(prior.Binding, intent.Binding) {
		return acceptedOperation{}, errNonceConflict
	}
	return acceptedIdentity(prior), nil
}

// Another caller may have accepted the same request while a check was running.
func (a *service) recoverAcceptedOrFail(ctx context.Context, req evm.Request, key NonceKey, failure error) (acceptedOperation, error) {
	prior, err := a.recoverAccepted(ctx, req, key)
	if errors.Is(err, ErrNotFound) {
		return acceptedOperation{}, failure
	}
	return prior, err
}

func classifyChainError(err error) error {
	switch {
	case errors.Is(err, evm.ErrInvalidRequest):
		return errAuthorization
	case errors.Is(err, evm.ErrSimulationRejected):
		return errSimulation
	default:
		return errUnavailable
	}
}
