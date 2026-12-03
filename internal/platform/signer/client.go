// Package signer is the client for Rhizome's out-of-process signer.
package signer

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/platform/signer/signerwire"
)

type Scope struct {
	ChainID                *big.Int
	Sender, Verifier, FWSS common.Address
	CurioPayee             *common.Address // Required only for backend commitments.
}

type Client struct {
	client *rpc.Client
	scope  *signerwire.SigningScope
	owner  bool
}

func Dial(ctx context.Context, url string) (*Client, error) {
	c, err := rpc.DialContext(ctx, url)
	if err != nil {
		return nil, err
	}
	return &Client{client: c, owner: true}, nil
}

func (s *Client) Close() {
	if s.owner {
		s.client.Close()
	}
}

// Bind selects the signing authority without creating or owning another connection.
func (s *Client) Bind(scope Scope) *Client {
	bound := &Client{client: s.client}
	if scope.ChainID == nil || !scope.ChainID.IsUint64() {
		return bound
	}
	bound.scope = &signerwire.SigningScope{
		ChainID: hexutil.Uint64(scope.ChainID.Uint64()), Sender: scope.Sender,
		Verifier: scope.Verifier, FWSS: scope.FWSS,
	}
	if scope.CurioPayee != nil {
		payee := *scope.CurioPayee
		bound.scope.CurioPayee = &payee
	}
	return bound
}

// CheckScope verifies the signer's configured authority without requesting a signature.
func (s *Client) CheckScope(ctx context.Context, expected Scope) error {
	var scopes []signerwire.Scope
	if err := s.client.CallContext(ctx, &scopes, signerwire.InfoMethod); err != nil {
		return fmt.Errorf("read signer scope: %w", err)
	}
	if expected.ChainID == nil || !expected.ChainID.IsUint64() {
		return errors.New("invalid signer chain ID")
	}
	for _, actual := range scopes {
		if actual.ChainID != hexutil.Uint64(expected.ChainID.Uint64()) || actual.Sender != expected.Sender ||
			actual.Verifier != expected.Verifier || actual.FWSS != expected.FWSS {
			continue
		}
		if expected.CurioPayee == nil {
			return nil
		}
		for _, payee := range actual.CurioPayees {
			if payee == *expected.CurioPayee {
				return nil
			}
		}
	}
	return errors.New("signer scope does not include configured chain, sender, verifier, FWSS and payee")
}

func (s *Client) SignTransaction(ctx context.Context, tx *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
	if s.scope == nil {
		return nil, errors.New("signer client is not bound to a valid scope")
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("encode unsigned transaction: %w", err)
	}
	var signature hexutil.Bytes
	if err := s.client.CallContext(ctx, &signature, signerwire.SignMethod, s.scope, hexutil.Bytes(raw), hexutil.EncodeBig(chainID)); err != nil {
		return nil, err
	}
	var signed types.Transaction
	if err := signed.UnmarshalBinary(signature); err != nil {
		return nil, fmt.Errorf("decode signer result: %w", err)
	}
	return &signed, nil
}

func (s *Client) SignCreateDataSet(ctx context.Context, request signerwire.CreateDataSet) ([]byte, error) {
	return s.signAuthorization(ctx, signerwire.SignCreateDataSetMethod, request)
}

func (s *Client) SignAddPieces(ctx context.Context, request signerwire.AddPieces) ([]byte, error) {
	return s.signAuthorization(ctx, signerwire.SignAddPiecesMethod, request)
}

// SignDevnetPullAdd signs the AddPieces half of a simulated create-and-add.
// Only the disposable signer supports this operation.
func (s *Client) SignDevnetPullAdd(ctx context.Context, request signerwire.AddPieces) ([]byte, error) {
	return s.signAuthorization(ctx, signerwire.SignDevnetPullAddMethod, request)
}

func (s *Client) signAuthorization(ctx context.Context, method string, request any) ([]byte, error) {
	if s.scope == nil {
		return nil, errors.New("signer client is not bound to a valid scope")
	}
	var signature hexutil.Bytes
	if err := s.client.CallContext(ctx, &signature, method, s.scope, request); err != nil {
		return nil, err
	}
	if len(signature) != crypto.SignatureLength || (signature[crypto.RecoveryIDOffset] != 27 && signature[crypto.RecoveryIDOffset] != 28) {
		return nil, errors.New("invalid FWSS signature returned by signer")
	}
	return signature, nil
}
