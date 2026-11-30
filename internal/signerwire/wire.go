// Package signerwire defines the non-signing handshake and method names for
// Rhizome's out-of-process transaction signer.
package signerwire

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

const (
	SignMethod = "rhizome_signTransaction"
	InfoMethod = "rhizome_signerInfo"
)

type Scope struct {
	ChainID  hexutil.Uint64 `json:"chainId"`
	Sender   common.Address `json:"sender"`
	Verifier common.Address `json:"verifier"`
	FWSS     common.Address `json:"fwss"`
}
