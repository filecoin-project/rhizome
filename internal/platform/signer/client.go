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
}

func Dial(ctx context.Context, url string) (*Client, error) {
	c, err := rpc.DialContext(ctx, url)
	if err != nil {
		return nil, err
	}
	return &Client{client: c}, nil
}

func (s *Client) Close() { s.client.Close() }

// CheckScope verifies the signer's configured authority without requesting a signature.
func (s *Client) CheckScope(ctx context.Context, expected Scope) error {
	var actual signerwire.Scope
	if err := s.client.CallContext(ctx, &actual, signerwire.InfoMethod); err != nil {
		return fmt.Errorf("read signer scope: %w", err)
	}
	if expected.ChainID == nil || !expected.ChainID.IsUint64() ||
		actual.ChainID != hexutil.Uint64(expected.ChainID.Uint64()) || actual.Sender != expected.Sender ||
		actual.Verifier != expected.Verifier || actual.FWSS != expected.FWSS {
		return errors.New("signer scope does not match configured chain, sender, verifier and FWSS")
	}
	if expected.CurioPayee != nil && actual.CurioPayee != *expected.CurioPayee {
		return errors.New("signer scope does not match configured Curio payee")
	}
	return nil
}

func (s *Client) SignTransaction(ctx context.Context, tx *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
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

func (s *Client) SignCreateDataSet(ctx context.Context, request signerwire.CreateDataSet) ([]byte, error) {
	return s.signAuthorization(ctx, signerwire.SignCreateDataSetMethod, request)
}

func (s *Client) SignAddPieces(ctx context.Context, request signerwire.AddPieces) ([]byte, error) {
	return s.signAuthorization(ctx, signerwire.SignAddPiecesMethod, request)
}

func (s *Client) signAuthorization(ctx context.Context, method string, request any) ([]byte, error) {
	var signature hexutil.Bytes
	if err := s.client.CallContext(ctx, &signature, method, request); err != nil {
		return nil, err
	}
	if len(signature) != crypto.SignatureLength || (signature[crypto.RecoveryIDOffset] != 27 && signature[crypto.RecoveryIDOffset] != 28) {
		return nil, errors.New("invalid FWSS signature returned by signer")
	}
	return signature, nil
}
