package clientservice

import (
	"context"
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/providerio"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/telemetry"
)

type clientStore interface {
	CreateDeploymentUpload(context.Context, store.Deployment, string, store.ProviderID, store.ProviderRoute, store.UploadConstraints) (store.Upload, error)
	GetDeploymentUpload(context.Context, store.Deployment, string, string) (store.Upload, error)
	FindByNonce(context.Context, store.NonceKey) (store.Admission, error)
	Accept(context.Context, store.Acceptance) (store.Admission, error)
	FirstHash(context.Context, string) (string, error)
	DeploymentStatusByHash(context.Context, store.Deployment, string) (store.AdmissionStatus, error)
}

type admissionChain interface {
	VerifyAuthorizationAgainstChain(context.Context, evm.Request) (evm.Authorization, error)
	VerifySignedRequest(evm.Request, *big.Int) (evm.Authorization, error)
	EstimateGasLimit(context.Context, []byte, *big.Int, evm.View) (uint64, error)
}

type Config struct {
	Chain            evm.Config
	Client           common.Address
	BasePath         string // Actual MSP ingress path, without the deployment suffix.
	SelectUpload     func(context.Context) (UploadProvider, error)
	GrantSigner      *providerio.Signer
	GrantTTL         time.Duration
	MinimumRetention time.Duration
	Refresh          func(context.Context, store.ProviderID, store.ProviderRoute, providerio.RefreshRequest) (providerio.RefreshResult, error)
	// BackendEvidence reads an already available, scoped view. Missing, stale
	// and incomplete evidence is unknown. The callback must not probe or do RPC.
	BackendEvidence func() BackendEvidence
}

type UploadProvider struct {
	ID          store.ProviderID
	Route       store.ProviderRoute
	CreationURL string
	Audience    string
	MaxSize     uint64
}

type EvidenceState string

const (
	Unknown        EvidenceState = "unknown"
	Sufficient     EvidenceState = "sufficient"
	KnownShortfall EvidenceState = "shortfall"
)

type BackendEvidence struct {
	Funding, Capacity EvidenceState
}

type service struct {
	cfg        Config
	deployment store.Deployment
	client     string
	payer      common.Address
	sources    sync.Map // trusted persisted retrieval prefix -> *pdphttp.PieceSource
	db         clientStore
	chain      admissionChain
	obs        *telemetry.Instruments
}
