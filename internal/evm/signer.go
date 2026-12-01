package evm

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/filecoin-project/rhizome/internal/signerwire"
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

type RPCSigner struct {
	client *rpc.Client
}

func DialSigner(ctx context.Context, url string) (*RPCSigner, error) {
	c, err := rpc.DialContext(ctx, url)
	if err != nil {
		return nil, err
	}
	return &RPCSigner{client: c}, nil
}

func (s *RPCSigner) Close() { s.client.Close() }

// CheckScope verifies a signer is reachable and configured for this sender,
// deployment and backend payee without requesting a signature.
func (s *RPCSigner) CheckScope(ctx context.Context, cfg Config, curioPayee common.Address) error {
	return s.checkScope(ctx, cfg, &curioPayee)
}

// CheckTransactionScope verifies the client transaction role without assuming
// that this signer also authorizes commitments for a particular backend SP.
func (s *RPCSigner) CheckTransactionScope(ctx context.Context, cfg Config) error {
	return s.checkScope(ctx, cfg, nil)
}

func (s *RPCSigner) checkScope(ctx context.Context, cfg Config, curioPayee *common.Address) error {
	var actual signerwire.Scope
	if err := s.client.CallContext(ctx, &actual, signerwire.InfoMethod); err != nil {
		return fmt.Errorf("read signer scope: %w", err)
	}
	if cfg.ChainID == nil || !cfg.ChainID.IsUint64() ||
		actual.ChainID != hexutil.Uint64(cfg.ChainID.Uint64()) || actual.Sender != cfg.Sender ||
		actual.Verifier != cfg.Verifier || actual.FWSS != cfg.FWSS {
		return errors.New("signer scope does not match configured chain, sender, verifier and FWSS")
	}
	if curioPayee != nil && actual.CurioPayee != *curioPayee {
		return errors.New("signer scope does not match configured Curio payee")
	}
	return nil
}

func (s *RPCSigner) SignTransaction(ctx context.Context, tx *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
	raw, err := tx.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("encode unsigned transaction: %w", err)
	}
	var signature hexutil.Bytes
	if err := s.client.CallContext(ctx, &signature, signerwire.SignMethod, hexutil.Bytes(raw), hexutil.EncodeBig(chainID)); err != nil {
		return nil, err
	}
	var signed types.Transaction
	if err := signed.UnmarshalBinary(signature); err != nil {
		return nil, fmt.Errorf("decode signer result: %w", err)
	}
	return &signed, nil
}

func (s *RPCSigner) SignCreateDataSet(ctx context.Context, request signerwire.CreateDataSet) ([]byte, error) {
	return s.signAuthorization(ctx, signerwire.SignCreateDataSetMethod, request)
}

func (s *RPCSigner) SignAddPieces(ctx context.Context, request signerwire.AddPieces) ([]byte, error) {
	return s.signAuthorization(ctx, signerwire.SignAddPiecesMethod, request)
}

func (s *RPCSigner) signAuthorization(ctx context.Context, method string, request any) ([]byte, error) {
	var signature hexutil.Bytes
	if err := s.client.CallContext(ctx, &signature, method, request); err != nil {
		return nil, err
	}
	if len(signature) != crypto.SignatureLength || (signature[crypto.RecoveryIDOffset] != 27 && signature[crypto.RecoveryIDOffset] != 28) {
		return nil, errors.New("invalid FWSS signature returned by signer")
	}
	return signature, nil
}
