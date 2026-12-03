package evm

import (
	"context"
	"crypto/ecdsa"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// Signer can live in another process; it has no responsibility for submission.
type Signer interface {
	SignTransaction(context.Context, *types.Transaction, *big.Int) (*types.Transaction, error)
}

type LocalSigner struct {
	key *ecdsa.PrivateKey
}

// NewLocalSigner is for standalone disposable devnet use and tests.
func NewLocalSigner(hexPrivateKey string) (*LocalSigner, error) {
	key, err := crypto.HexToECDSA(strings.TrimPrefix(hexPrivateKey, "0x"))
	if err != nil {
		return nil, err
	}
	return &LocalSigner{key: key}, nil
}

func (s *LocalSigner) Address() common.Address {
	return crypto.PubkeyToAddress(s.key.PublicKey)
}

func (s *LocalSigner) SignTransaction(ctx context.Context, tx *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return types.SignTx(tx, types.NewLondonSigner(chainID), s.key)
}
