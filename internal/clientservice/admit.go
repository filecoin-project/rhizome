package clientservice

import (
	"bytes"
	"context"
	"errors"
	"math/big"

	"github.com/filecoin-project/rhizome/internal/platform/evm"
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

	stepCtx, stepDone := a.obs.StartStep(ctx, "verify_commit_authorization")
	intent, err := a.chain.VerifyAuthorizationAgainstChain(stepCtx, req)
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
	if err != nil {
		return a.recoverAcceptedOrFail(ctx, req, key, err)
	}
	// Evidence can age while checking the rest of the batch and preflighting
	// the call. Require enough remaining time for every source at acceptance.
	deadline := a.minimumSourceDeadline()
	for _, entry := range entries {
		if entry.RetainedUntil.Before(deadline) {
			return a.recoverAcceptedOrFail(ctx, req, key, errSourceUnconfirmed)
		}
	}

	accept := Acceptance{
		Client: a.client, Payee: a.cfg.Chain.Payee.Hex(), ClientDatasetID: intent.ClientDataSetID.String(), AddNonce: key, Binding: intent.Binding, Entries: entries,
		PreflightBlockHash: intent.View.BlockHash.Hex(), PreflightBlockNumber: intent.View.BlockNumber,
		BackendFunding: string(evidence.Funding), BackendCapacity: string(evidence.Capacity),
		Call: Call{ChainID: key.ChainID, Sender: a.cfg.Chain.Sender.Hex(), Target: a.cfg.Chain.Verifier.Hex(), Value: intent.Value.String(), Data: intent.Calldata, GasLimit: gas},
	}
	if intent.CreateNonce != nil {
		createKey := a.nonceKey(intent.CreateNonce)
		accept.CreateNonce = &createKey
	}
	if req.DataSetID != nil {
		accept.DatasetID = req.DataSetID.String()
	}
	// Accept atomically saves the intent and claims its nonces. After a
	// uniqueness rollback it returns the equivalent winner, or ErrConflict.
	stepCtx, stepDone = a.obs.StartStep(ctx, "persist_commit")
	op, err := a.db.Accept(stepCtx, accept)
	stepDone(err)

	if errors.Is(err, ErrConflict) {
		return acceptedOperation{}, errNonceConflict
	}
	if err != nil {
		return acceptedOperation{}, errUnavailable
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

func (a *service) nonceKey(nonce *big.Int) NonceKey {
	return NonceKey{ChainID: a.deployment.ChainID, FWSS: a.deployment.FWSS, Payer: a.payer.Hex(), Nonce: nonce.String()}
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

func (a *service) recoverAccepted(ctx context.Context, req evm.Request, key NonceKey) (acceptedOperation, error) {
	prior, err := a.db.FindByNonce(ctx, key)
	if errors.Is(err, ErrNotFound) {
		return acceptedOperation{}, err
	}
	if err != nil {
		return acceptedOperation{}, errUnavailable
	}
	var retained *big.Int
	if req.DataSetID != nil {
		var ok bool
		retained, ok = new(big.Int).SetString(prior.ClientDatasetID, 10)
		if !ok {
			return acceptedOperation{}, errors.New("invalid retained dataset identity")
		}
	}
	intent, err := a.chain.VerifySignedRequest(req, retained)
	if errors.Is(err, evm.ErrInvalidRequest) && req.DataSetID != nil && prior.DatasetID != req.DataSetID.String() {
		// A different route can have a different client-chosen identifier.
		// Only expose the collision to a caller who also authorized that request.
		intent, err = a.chain.VerifyAuthorizationAgainstChain(ctx, req)
	}
	if err != nil {
		return acceptedOperation{}, classifyChainError(err)
	}
	if prior.Client != a.client || prior.AddNonce.Nonce != key.Nonce || !bytes.Equal(prior.Binding, intent.Binding) {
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
