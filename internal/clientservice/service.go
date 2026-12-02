package clientservice

import (
	"context"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/curio/staging"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/provider"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/filecoin-project/rhizome/internal/platform/telemetry"
)

type clientStore interface {
	CreateDeploymentUpload(context.Context, Deployment, string, ProviderID, string, UploadConstraints) (Upload, error)
	GetDeploymentUpload(context.Context, Deployment, string, string) (Upload, error)
	FindByNonce(context.Context, NonceKey) (Admission, error)
	TrackedCreation(context.Context, Deployment, string, string, uint256.Int, evm.View, admissionChain) (pgtype.UUID, *evm.Inclusion, string, error)
	CurrentAdmissionBasis(context.Context, int64) (txmanager.Basis, error)
	Accept(context.Context, Acceptance) (Admission, error)
	FirstHash(context.Context, string) (string, error)
	DeploymentStatusByHash(context.Context, Deployment, string) (AdmissionStatus, error)
}

type admissionChain interface {
	VerifyAuthorizationAgainstChain(context.Context, evm.Request, evm.CreationLookup) (evm.Authorization, error)
	VerifySignedRequest(evm.Request, *uint256.Int) (evm.Authorization, error)
	Canonical(context.Context, uint64, common.Hash) (bool, error)
	IsAncestor(context.Context, evm.View, evm.View) (bool, error)
	Receipt(context.Context, common.Hash, []byte, uint256.Int) (*evm.Inclusion, error)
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
	// BackendEvidence reads an already available, scoped view. Missing, stale
	// and incomplete evidence is unknown. The callback must not probe or do RPC.
	BackendEvidence func() BackendEvidence
	// EligibleDestinations counts distinct eligible SPs for this verified profile.
	EligibleDestinations func(context.Context, string) (int, error)
}

type UploadProvider struct {
	ID           ProviderID
	Scope        string
	ServiceURL   string
	RetrievalURL string
	CreationURL  string
	Audience     string
	MaxSize      uint64
	NativeDevnet bool
	Refresh      func(context.Context, staging.RefreshRequest) (staging.RefreshResult, error)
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
	sources    sync.Map // configured retrieval prefix -> *pdphttp.PieceSource
	db         clientStore
	chain      admissionChain
	obs        *telemetry.Instruments
}
