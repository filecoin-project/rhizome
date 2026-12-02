package clientservice

import (
	"context"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/curio/staging"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/provider"
	"github.com/filecoin-project/rhizome/internal/uint256"

	"github.com/filecoin-project/rhizome/internal/platform/telemetry"
)

type clientStore interface {
	CreateDeploymentUpload(context.Context, Deployment, string, ProviderID, ProviderRoute, UploadConstraints) (Upload, error)
	GetDeploymentUpload(context.Context, Deployment, string, string) (Upload, error)
	FindByNonce(context.Context, NonceKey) (Admission, error)
	Accept(context.Context, Acceptance) (Admission, error)
	FirstHash(context.Context, string) (string, error)
	DeploymentStatusByHash(context.Context, Deployment, string) (AdmissionStatus, error)
}

type admissionChain interface {
	VerifyAuthorizationAgainstChain(context.Context, evm.Request) (evm.Authorization, error)
	VerifySignedRequest(evm.Request, *uint256.Int) (evm.Authorization, error)
	EstimateGasLimit(context.Context, []byte, uint256.Int, evm.View) (uint64, error)
}

type Config struct {
	Chain      evm.Config
	Client     common.Address
	BasePath   string // Actual MSP ingress path, without the deployment suffix.
	Assessment interface {
		SelectUpload() (provider.ID, bool)
		ConfiguredReplicaCount() int
	}
	LookupUpload     func(provider.ID) (UploadProvider, bool)
	GrantSigner      *staging.Signer
	GrantTTL         time.Duration
	MinimumRetention time.Duration
	Refresh          func(context.Context, ProviderID, ProviderRoute, staging.RefreshRequest) (staging.RefreshResult, error)
	// BackendEvidence reads an already available, scoped view. Missing, stale
	// and incomplete evidence is unknown. The callback must not probe or do RPC.
	BackendEvidence func() BackendEvidence
}

type UploadProvider struct {
	ID           ProviderID
	Route        ProviderRoute
	CreationURL  string
	Audience     string
	MaxSize      uint64
	NativeDevnet bool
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
	deployment Deployment
	client     string
	payer      common.Address
	sources    sync.Map // trusted persisted retrieval prefix -> *pdphttp.PieceSource
	db         clientStore
	chain      admissionChain
	obs        *telemetry.Instruments
}
