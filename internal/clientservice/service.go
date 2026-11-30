package clientservice

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/pdphttp"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/telemetry"
)

type clientStore interface {
	CreateUpload(context.Context, string, store.ProviderID, store.ProviderRoute, store.UploadConstraints) (store.Upload, error)
	GetUpload(context.Context, string, string) (store.Upload, error)
	FindByNonce(context.Context, store.NonceKey) (store.Admission, error)
	Accept(context.Context, store.Acceptance) (store.Admission, error)
	FirstHash(context.Context, string) (string, error)
	StatusByHash(context.Context, string) (store.AdmissionStatus, error)
}

type admissionChain interface {
	VerifyAuthorizationAgainstChain(context.Context, evm.Request) (evm.Authorization, error)
	VerifySignedRequest(evm.Request, *big.Int) (evm.Authorization, error)
	EstimateGasLimit(context.Context, []byte, *big.Int, evm.View) (uint64, error)
}

type Config struct {
	Chain      evm.Config
	Client     common.Address
	ProviderID store.ProviderID
	Route      store.ProviderRoute
}

type service struct {
	chainConfig evm.Config
	client      string
	payer       common.Address
	providerID  store.ProviderID
	route       store.ProviderRoute
	pieceSource *pdphttp.PieceSource
	db          clientStore
	chain       admissionChain
	obs         *telemetry.Instruments
}
