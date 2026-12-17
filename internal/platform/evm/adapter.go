package evm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/platform/assert"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/protocol/fwsshash"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

var (
	ErrInvalidRequest     = errors.New("invalid FWSS authorization")
	ErrSimulationRejected = errors.New("verifier rejected the exact call")
	ErrDataSetNotLive     = errors.New("append dataset is not live")
)

type Config struct {
	ChainID           int64
	Verifier          common.Address
	FWSS              common.Address
	Sender            common.Address
	Payee             common.Address
	TrustFinalizedTag bool // Enable only for RPCs that expose consensus finality.
}

// RPC is the ethclient subset used by the adapter. Client exposes the RPC block
// hash directly: a Filecoin block hash is not a hash of an Ethereum RLP header.
type RPC interface {
	Client() *rpc.Client
	NonceAt(context.Context, common.Address, *big.Int) (uint64, error)
	SuggestGasPrice(context.Context) (*big.Int, error)
	SuggestGasTipCap(context.Context) (*big.Int, error)
}

type Adapter struct {
	cfg    Config
	domain common.Hash
	client RPC
	signer Signer
}

// New borrows the RPC verified for cfg's chain.
func New(cfg Config, client RPC, signer Signer) (*Adapter, error) {
	if cfg.ChainID <= 0 || cfg.Verifier == (common.Address{}) || cfg.FWSS == (common.Address{}) || cfg.Sender == (common.Address{}) || cfg.Payee == (common.Address{}) {
		return nil, errors.New("chain ID, verifier, FWSS, sender and payee are required")
	}
	if client == nil || signer == nil {
		return nil, errors.New("EVM client and transaction signer are required")
	}
	return &Adapter{cfg: cfg, domain: fwsshash.Domain(big.NewInt(cfg.ChainID), cfg.FWSS), client: client, signer: signer}, nil
}

// Dial verifies the network before lending the RPC client to any adapter. The
// caller owns the returned cleanup, including the HTTP connection pool.
func Dial(ctx context.Context, endpoint string, chainID int64) (*ethclient.Client, func(), error) {
	if chainID <= 0 {
		return nil, nil, errors.New("configured chain ID must be positive")
	}
	httpClient := &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}
	rpcClient, err := rpc.DialOptions(ctx, endpoint, rpc.WithHTTPClient(httpClient))
	if err != nil {
		return nil, nil, err
	}
	closeRPC := func() {
		rpcClient.Close()
		httpClient.CloseIdleConnections()
	}
	client := ethclient.NewClient(rpcClient)
	id, err := client.ChainID(ctx)
	if err != nil {
		closeRPC()
		return nil, nil, fmt.Errorf("read RPC chain ID: %w", err)
	}
	if !id.IsInt64() || id.Int64() != chainID {
		closeRPC()
		return nil, nil, fmt.Errorf("RPC chain ID %s does not match configured chain ID %d", id, chainID)
	}
	return client, closeRPC, nil
}

// View identifies one immutable state snapshot used by all preflight reads.
type View = chainevidence.View

type callArgs struct {
	From  common.Address `json:"from"`
	To    common.Address `json:"to"`
	Value *hexutil.Big   `json:"value,omitempty"`
	Data  hexutil.Bytes  `json:"data"`
}

const maxFEVMGas = 10_000_000_000

// EstimateGasLimit simulates the exact verifier call at the same canonical view
// used to verify authorization and returns the RPC's gas estimate.
func (a *Adapter) EstimateGasLimit(ctx context.Context, calldata []byte, value uint256.Int, view View) (uint64, error) {
	assert.That(ctx, view.BlockHash != (common.Hash{}), "gas estimate requires a nonzero preflight block hash")

	call := callArgs{From: a.cfg.Sender, To: a.cfg.Verifier, Value: (*hexutil.Big)(value.Big()), Data: calldata}
	block := rpc.BlockNumberOrHashWithHash(view.BlockHash, true)
	var gas hexutil.Uint64
	if err := a.client.Client().CallContext(ctx, &gas, "eth_estimateGas", call, block); err != nil {
		if dataSetNotLive(err) {
			return 0, ErrDataSetNotLive
		}
		if isExecutionRevert(err) {
			return 0, ErrSimulationRejected
		}
		return 0, fmt.Errorf("estimate verifier addPieces gas: %w", err)
	}
	if gas == 0 || gas > maxFEVMGas {
		return 0, errors.New("invalid RPC gas estimate")
	}
	return uint64(gas), nil
}

func isExecutionRevert(err error) bool {
	var rpcErr rpc.Error
	return errors.As(err, &rpcErr) && rpcErr.ErrorCode() == 3
}

func dataSetNotLive(err error) bool {
	var dataErr rpc.DataError
	if !isExecutionRevert(err) || !errors.As(err, &dataErr) {
		return false
	}
	data, ok := dataErr.ErrorData().(string)
	id := contractevents.PDPVerifierDataSetNotLiveErrorID()
	return ok && strings.EqualFold(data, hexutil.Encode(id[:4]))
}

// SenderNonce is the latest chain nonce. The durable sender lane reserves its
// own pending nonces; an unrelated mempool observation must not advance it.
func (a *Adapter) SenderNonce(ctx context.Context) (uint64, error) {
	return a.client.NonceAt(ctx, a.cfg.Sender, nil)
}

type Signed struct {
	Hash common.Hash
	Raw  []byte
}

// Sign builds and verifies one EIP-1559 attempt using the accepted gas limit.
// It never broadcasts; callers must make the returned hash and bytes durable.
func (a *Adapter) Sign(ctx context.Context, nonce uint64, calldata []byte, value uint256.Int, gas uint64) (Signed, error) {
	return a.signWithFees(ctx, nonce, calldata, value, gas, nil)
}

// SignReplacement builds a replacement in the same sender lane. The caller
// owns the decision to replace the original, and persists both attempt hashes.
func (a *Adapter) SignReplacement(ctx context.Context, original Signed, calldata []byte, gas uint64) (Signed, error) {
	tx, err := original.decode()
	if err != nil {
		return Signed{}, err
	}
	if err := checkRoute(tx, a.cfg.ChainID, a.cfg.Sender, a.cfg.Verifier); err != nil {
		return Signed{}, err
	}
	return a.signWithFees(ctx, tx.Nonce(), calldata, uint256.Int{}, gas, tx)
}

func (a *Adapter) signWithFees(ctx context.Context, nonce uint64, calldata []byte, value uint256.Int, gas uint64, prior *types.Transaction) (Signed, error) {
	if gas == 0 || gas > maxFEVMGas {
		return Signed{}, errors.New("invalid verifier transaction gas limit")
	}
	price, err := a.client.SuggestGasPrice(ctx)
	if err != nil {
		return Signed{}, fmt.Errorf("suggest gas price: %w", err)
	}
	tip, err := a.client.SuggestGasTipCap(ctx)
	if err != nil {
		return Signed{}, fmt.Errorf("suggest gas tip cap: %w", err)
	}
	if !validUint256(price) || !validUint256(tip) {
		return Signed{}, errors.New("invalid RPC gas price")
	}
	// Leave headroom for a changing base fee while the durable attempt is sent.
	cap := new(big.Int).Lsh(price, 1)
	if prior != nil {
		// This devnet has a price bump rule; leave headroom over its 10% floor.
		tip = largerFee(tip, prior.GasTipCap())
		cap = largerFee(cap, prior.GasFeeCap())
	}
	if cap.Cmp(tip) < 0 {
		cap.Set(tip)
	}
	if !validUint256(cap) || !validUint256(tip) {
		return Signed{}, errors.New("gas fee cap exceeds uint256")
	}
	chainID := big.NewInt(a.cfg.ChainID)
	callValue := value.Big()
	unsigned := types.NewTx(&types.DynamicFeeTx{
		ChainID: chainID, Nonce: nonce, GasTipCap: tip, GasFeeCap: cap, Gas: gas,
		To: &a.cfg.Verifier, Value: callValue, Data: calldata,
	})
	tx, err := a.signer.SignTransaction(ctx, unsigned, chainID)
	if err != nil {
		return Signed{}, fmt.Errorf("sign verifier transaction: %w", err)
	}
	if err := checkRoute(tx, a.cfg.ChainID, a.cfg.Sender, a.cfg.Verifier); err != nil {
		return Signed{}, fmt.Errorf("signer returned an invalid transaction: %w", err)
	}
	if tx.Nonce() != nonce || tx.Gas() != gas || tx.GasFeeCap().Cmp(cap) != 0 || tx.GasTipCap().Cmp(tip) != 0 ||
		tx.Value().Cmp(callValue) != 0 || !bytes.Equal(tx.Data(), calldata) {
		return Signed{}, errors.New("signer changed the transaction call, nonce, gas or fees")
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return Signed{}, fmt.Errorf("encode signed transaction: %w", err)
	}
	return Signed{Hash: tx.Hash(), Raw: raw}, nil
}

func validUint256(n *big.Int) bool { return n != nil && n.Sign() >= 0 && n.BitLen() <= 256 }

func largerFee(current, previous *big.Int) *big.Int {
	bump := new(big.Int).Rsh(previous, 2)
	bump.Add(bump, previous).Add(bump, big.NewInt(1))
	if current.Cmp(bump) > 0 {
		return current
	}
	return bump
}

func checkRoute(tx *types.Transaction, chainID int64, sender, target common.Address) error {
	if tx == nil || tx.Type() != types.DynamicFeeTxType || len(tx.AccessList()) != 0 {
		return errors.New("unexpected transaction type or access list")
	}
	id := big.NewInt(chainID)
	if to := tx.To(); tx.ChainId().Cmp(id) != 0 || to == nil || *to != target {
		return errors.New("unexpected transaction chain or target")
	}
	from, err := types.Sender(types.NewLondonSigner(id), tx)
	if err != nil || from != sender {
		return errors.New("unexpected transaction signature or sender")
	}
	return nil
}

func (s Signed) decode() (*types.Transaction, error) {
	var tx types.Transaction
	if err := tx.UnmarshalBinary(s.Raw); err != nil {
		return nil, fmt.Errorf("decode saved signed transaction: %w", err)
	}
	if tx.Hash() != s.Hash {
		return nil, errors.New("saved signed transaction hash does not match its bytes")
	}
	return &tx, nil
}

// Broadcast sends saved signed bytes unchanged. It does not infer inclusion
// from a duplicate, a transport failure, or another sender nonce being mined.
func (a *Adapter) Broadcast(ctx context.Context, attempt Signed) error {
	tx, err := attempt.decode()
	if err != nil {
		return err
	}
	if err := checkRoute(tx, a.cfg.ChainID, a.cfg.Sender, a.cfg.Verifier); err != nil {
		return err
	}
	var hash common.Hash
	if err := a.client.Client().CallContext(ctx, &hash, "eth_sendRawTransaction", hexutil.Bytes(attempt.Raw)); err != nil {
		var rpcErr rpc.Error
		if errors.As(err, &rpcErr) && (err.Error() == "already known" || err.Error() == "transaction "+strings.ToLower(attempt.Hash.Hex())+" is already known") {
			return nil
		}
		return fmt.Errorf("broadcast saved transaction: %w", err)
	}
	if hash != attempt.Hash {
		return errors.New("broadcast RPC returned an unexpected transaction hash")
	}
	return nil
}
