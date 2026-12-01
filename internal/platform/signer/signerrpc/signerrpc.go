// Package signerrpc serves the signing protocol for the disposable devnet.
package signerrpc

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"mime"
	"net/http"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/filecoin-project/rhizome/internal/platform/signer/signerwire"
	"github.com/filecoin-project/rhizome/internal/protocol/fwsshash"
)

const (
	DevnetChainID = 31415926
	maxBodyBytes  = 1 << 20
)

type Config struct {
	Sender, Verifier, FWSS            common.Address
	CurioPayees                       []common.Address
	CleanupDepositWei, MaxProofFeeWei string // decimal attoFIL
	Chain                             *rpc.Client
}

// New returns a disposable devnet signer restricted to the configured verifier
// operations and FWSS backend authorizations. Sender must own privateKey.
func New(privateKey string, cfg Config) (http.Handler, error) {
	key, err := crypto.HexToECDSA(strings.TrimPrefix(privateKey, "0x"))
	if err != nil {
		return nil, errors.New("invalid devnet signing key")
	}
	if cfg.Sender == (common.Address{}) || crypto.PubkeyToAddress(key.PublicKey) != cfg.Sender {
		return nil, errors.New("devnet signing key does not match configured sender")
	}
	if cfg.Verifier == (common.Address{}) || cfg.FWSS == (common.Address{}) {
		return nil, errors.New("devnet PDP and FWSS addresses must not be zero")
	}
	if len(cfg.CurioPayees) == 0 || cfg.Chain == nil {
		return nil, errors.New("devnet Curio payees and chain RPC are required")
	}
	payees := make(map[common.Address]struct{}, len(cfg.CurioPayees))
	for _, payee := range cfg.CurioPayees {
		if payee == (common.Address{}) {
			return nil, errors.New("devnet Curio payee must not be zero")
		}
		payees[payee] = struct{}{}
	}
	deposit, ok := new(big.Int).SetString(cfg.CleanupDepositWei, 10)
	if !ok || deposit.Sign() <= 0 || deposit.BitLen() > 256 {
		return nil, errors.New("RHIZOME_SIGNER_CLEANUP_DEPOSIT_WEI must be a positive decimal uint256")
	}
	if cfg.MaxProofFeeWei == "" {
		cfg.MaxProofFeeWei = "10000000000000000" // 0.01 FIL.
	}
	maxProofFee, ok := new(big.Int).SetString(cfg.MaxProofFeeWei, 10)
	if !ok || maxProofFee.Sign() <= 0 || maxProofFee.BitLen() > 256 {
		return nil, errors.New("RHIZOME_SIGNER_MAX_PROOF_FEE_WEI must be a positive decimal uint256")
	}
	chainID := big.NewInt(DevnetChainID)
	return &handler{
		key:            key,
		signer:         types.NewLondonSigner(chainID),
		chain:          cfg.Chain,
		domain:         fwsshash.Domain(chainID, cfg.FWSS),
		fwssWord:       common.BytesToHash(cfg.FWSS[:]),
		cleanupDeposit: deposit,
		maxProofFee:    maxProofFee,
		scope:          signerwire.Scope{ChainID: DevnetChainID, Sender: cfg.Sender, Verifier: cfg.Verifier, FWSS: cfg.FWSS, CurioPayees: append([]common.Address(nil), cfg.CurioPayees...)},
		payees:         payees,
	}, nil
}

type handler struct {
	key            *ecdsa.PrivateKey
	signer         types.Signer
	chain          *rpc.Client
	domain         common.Hash
	fwssWord       common.Hash
	scope          signerwire.Scope
	payees         map[common.Address]struct{}
	cleanupDeposit *big.Int
	maxProofFee    *big.Int
}

type request struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		http.Error(w, "application/json required", http.StatusUnsupportedMediaType)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "request body exceeds limit", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "could not read request body", http.StatusBadRequest)
		return
	}

	res := response{Version: "2.0", ID: json.RawMessage("null")}
	var req request
	switch err := json.Unmarshal(body, &req); {
	case err != nil:
		var typeError *json.UnmarshalTypeError
		if errors.As(err, &typeError) {
			res.Error = &rpcError{-32600, "invalid request"}
		} else {
			res.Error = &rpcError{-32700, "parse error"}
		}
	case req.Version != "2.0" || req.Method == "" || !validID(req.ID):
		res.Error = &rpcError{-32600, "invalid request"}
	case len(req.ID) == 0:
		// A notification cannot return a signature. Do not sign it.
		w.WriteHeader(http.StatusNoContent)
		return
	default:
		res.ID = req.ID
		switch req.Method {
		case signerwire.SignMethod, signerwire.SignCreateDataSetMethod, signerwire.SignAddPiecesMethod, signerwire.SignDevnetPullAddMethod:
			var args []json.RawMessage
			var scope signerwire.SigningScope
			if json.Unmarshal(req.Params, &args) != nil || len(args) < 1 ||
				json.Unmarshal(args[0], &scope) != nil || !h.permitsScope(scope) {
				res.Error = &rpcError{-32602, "signing scope is not configured"}
				break
			}
			params, _ := json.Marshal(args[1:])
			var signed string
			if req.Method == signerwire.SignMethod {
				signed, res.Error = h.sign(r.Context(), params)
			} else {
				signed, res.Error = h.signAuthorization(r.Context(), req.Method, params, scope.CurioPayee)
			}
			if res.Error == nil {
				res.Result = signed
			}
		case signerwire.InfoMethod:
			var params []json.RawMessage
			if len(req.Params) != 0 && (json.Unmarshal(req.Params, &params) != nil || len(params) != 0) {
				res.Error = &rpcError{-32602, "expected no parameters"}
			} else {
				res.Result = []signerwire.Scope{h.scope}
			}
		default:
			res.Error = &rpcError{-32601, "method not found"}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (h *handler) permitsScope(scope signerwire.SigningScope) bool {
	return scope.ChainID == h.scope.ChainID && scope.Sender == h.scope.Sender &&
		scope.Verifier == h.scope.Verifier && scope.FWSS == h.scope.FWSS &&
		(scope.CurioPayee == nil || h.permitsPayee(*scope.CurioPayee))
}

func validID(id json.RawMessage) bool {
	if len(id) == 0 {
		return true
	}
	// Unmarshal already verified the JSON syntax. Only scalar IDs are allowed.
	c := id[0]
	return c == '"' || c == 'n' || c == '-' || ('0' <= c && c <= '9')
}

func (h *handler) sign(ctx context.Context, params json.RawMessage) (string, *rpcError) {
	var args []string
	if err := json.Unmarshal(params, &args); err != nil || len(args) != 2 {
		return "", &rpcError{-32602, "expected unsigned transaction hex and chain ID hex"}
	}
	if chainID, err := hexutil.DecodeUint64(args[1]); err != nil || chainID != DevnetChainID {
		return "", &rpcError{-32602, "chain ID is not the disposable devnet"}
	}
	raw, err := hexutil.Decode(args[0])
	if err != nil {
		return "", &rpcError{-32602, "invalid transaction hex"}
	}
	var tx types.Transaction
	if err := tx.UnmarshalBinary(raw); err != nil || tx.Type() != types.DynamicFeeTxType {
		return "", &rpcError{-32602, "expected an EIP-1559 transaction"}
	}
	if tx.ChainId().Cmp(h.signer.ChainID()) != 0 {
		return "", &rpcError{-32602, "transaction chain ID is not the disposable devnet"}
	}
	if len(tx.AccessList()) != 0 {
		return "", &rpcError{-32602, "transaction must have an empty access list"}
	}
	if tx.GasTipCapIntCmp(tx.GasFeeCap()) > 0 {
		return "", &rpcError{-32602, "transaction tip must not exceed its fee cap"}
	}
	if tx.Gas() == 0 || tx.Gas() > 10_000_000_000 { // Filecoin block gas limit.
		return "", &rpcError{-32602, "transaction gas outside permitted bounds"}
	}
	v, r, s := tx.RawSignatureValues()
	if v.Sign() != 0 || r.Sign() != 0 || s.Sign() != 0 {
		return "", &rpcError{-32602, "transaction must be unsigned"}
	}
	if to := tx.To(); to == nil || *to != h.scope.Verifier {
		return "", &rpcError{-32602, "transaction must target the configured PDP verifier"}
	}
	if err := h.checkTransactionCall(ctx, &tx); err != nil {
		return "", err
	}
	signed, err := types.SignTx(&tx, h.signer, h.key)
	if err != nil {
		return "", &rpcError{-32603, "could not sign transaction"}
	}
	raw, err = signed.MarshalBinary()
	if err != nil {
		return "", &rpcError{-32603, "could not encode signed transaction"}
	}
	return hexutil.Encode(raw), nil
}

func (h *handler) permitsAddPieces(tx *types.Transaction) bool {
	data := tx.Data()
	const staticHeadBytes = 4 + 4*32
	if len(data) < staticHeadBytes {
		return false
	}
	// Only the static words govern payment and the choice of listener.
	dataSetID := common.Hash(data[4:36])
	listener := common.Hash(data[36:68])
	if dataSetID == (common.Hash{}) {
		return listener == h.fwssWord && tx.Value().Cmp(h.cleanupDeposit) == 0
	}
	return listener == (common.Hash{}) && tx.Value().Sign() == 0
}
