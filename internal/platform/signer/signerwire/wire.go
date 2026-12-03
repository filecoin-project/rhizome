// Package signerwire defines Rhizome's out-of-process signer protocol.
package signerwire

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

const (
	SignMethod              = "rhizome_signTransaction"
	SignCreateDataSetMethod = "rhizome_signCreateDataSet"
	SignAddPiecesMethod     = "rhizome_signAddPieces"
	SignDevnetPullAddMethod = "rhizome_signDevnetPullAdd"
	InfoMethod              = "rhizome_signerInfo"
)

type Scope struct {
	ChainID     hexutil.Uint64   `json:"chainId"`
	Sender      common.Address   `json:"sender"`
	Verifier    common.Address   `json:"verifier"`
	FWSS        common.Address   `json:"fwss"`
	CurioPayees []common.Address `json:"curioPayees"`
}

// SigningScope identifies the authority and domain for an individual request.
type SigningScope struct {
	ChainID    hexutil.Uint64  `json:"chainId"`
	Sender     common.Address  `json:"sender"`
	Verifier   common.Address  `json:"verifier"`
	FWSS       common.Address  `json:"fwss"`
	CurioPayee *common.Address `json:"curioPayee,omitempty"`
}

type MetadataEntry struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type PieceMetadata struct {
	PieceIndex hexutil.Uint64  `json:"pieceIndex"`
	Metadata   []MetadataEntry `json:"metadata"`
}

// CreateDataSet is the input to the fixed FWSS CreateDataSet authorization.
// Payer identifies the required signing account; it is not in the type hash.
type CreateDataSet struct {
	Payer           common.Address  `json:"payer"`
	Payee           common.Address  `json:"payee"`
	ClientDataSetID *hexutil.Big    `json:"clientDataSetId"`
	Metadata        []MetadataEntry `json:"metadata"`
}

// AddPieces is the input to the fixed FWSS AddPieces authorization.
// Payer and DataSetID validate the verifier/listener route; neither is hashed.
type AddPieces struct {
	Payer           common.Address  `json:"payer"`
	DataSetID       *hexutil.Big    `json:"dataSetId"`
	ClientDataSetID *hexutil.Big    `json:"clientDataSetId"`
	Nonce           *hexutil.Big    `json:"nonce"`
	PieceData       []hexutil.Bytes `json:"pieceData"`
	PieceMetadata   []PieceMetadata `json:"pieceMetadata"`
}
