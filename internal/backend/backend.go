// Package backend places full pieces in one configured Curio service. It does
// not own workflow state: the caller durably saves each frozen Operation and
// reserves the payer nonce before attempting submission.
package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/chainevidence"
	"github.com/filecoin-project/rhizome/internal/contractevents"
	"github.com/filecoin-project/rhizome/internal/pdphttp"
	"github.com/filecoin-project/rhizome/internal/piececid"
	"github.com/filecoin-project/rhizome/internal/signerwire"
)

const maxCalldata = 64<<10 - 128 - 3 // FEVM envelope, signature, and CBOR string header

type Config struct {
	RPCURL, ServiceURL           string
	ChainID                      *big.Int
	Verifier, FWSS, Payer, Payee common.Address
	Depth                        uint64 // blocks after inclusion; zero defaults to two
}

type Signer interface {
	SignCreateDataSet(context.Context, signerwire.CreateDataSet) ([]byte, error)
	SignAddPieces(context.Context, signerwire.AddPieces) ([]byte, error)
}

type Client struct {
	cfg    Config
	chain  *rpc.Client
	signer Signer
	base   string
	http   *http.Client
}

func Open(ctx context.Context, cfg Config, signer Signer) (*Client, error) {
	if cfg.RPCURL == "" || cfg.ChainID == nil || cfg.ChainID.Sign() <= 0 || cfg.Verifier == (common.Address{}) || cfg.FWSS == (common.Address{}) || cfg.Payer == (common.Address{}) || cfg.Payee == (common.Address{}) || cfg.Payer == cfg.Payee || signer == nil {
		return nil, errors.New("backend requires chain RPC, verifier, FWSS, distinct MSP payer and Curio payee, and signer")
	}
	u, err := url.Parse(cfg.ServiceURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(cfg.ServiceURL, "#") {
		return nil, errors.New("invalid Curio service URL")
	}
	if cfg.Depth == 0 {
		cfg.Depth = 2
	}
	chain, err := ethclient.DialContext(ctx, cfg.RPCURL)
	if err != nil {
		return nil, fmt.Errorf("dial backend chain: %w", err)
	}
	id, err := chain.ChainID(ctx)
	if err != nil || id.Cmp(cfg.ChainID) != 0 {
		chain.Close()
		if err != nil {
			return nil, fmt.Errorf("read backend chain ID: %w", err)
		}
		return nil, fmt.Errorf("backend chain ID %s does not match configured chain ID %s", id, cfg.ChainID)
	}
	transport := &http.Transport{MaxResponseHeaderBytes: 32 << 10, IdleConnTimeout: 90 * time.Second}
	return &Client{cfg: cfg, chain: chain.Client(), signer: signer,
		base: strings.TrimRight(u.String(), "/"), http: &http.Client{
			Timeout:       30 * time.Second,
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}}, nil
}

func (c *Client) Close() {
	c.http.CloseIdleConnections()
	c.chain.Close()
}

type Kind string

const (
	Create Kind = "create"
	Add    Kind = "add"
)

// Operation freezes both the exact Curio request and the expected on-chain
// effects. Persist the entire value before the first Submit, and reuse it as-is
// on any bounded retry.
// CreationBlockHash/Number are the append's canonicality anchor, not signed
// fields; refresh them only from a finalized, provider-tracked re-inclusion
// of the same dataset and client dataset IDs.
type Operation struct {
	Kind                              Kind
	DataSetID, ClientDataSetID, Nonce uint64
	PieceCIDs                         []string
	Body, Calldata                    []byte
	Value                             *big.Int
	StartBlock                        uint64
	CreationBlockHash                 common.Hash
	CreationBlockNumber               uint64
}

// Inclusion is canonical evidence as observed at a particular head. A
// successful receipt does not imply that Curio persisted the operation.
type Inclusion struct {
	TxHash, BlockHash                   common.Hash
	BlockNumber                         uint64
	DataSetID, ClientDataSetID          uint64
	PieceIDs                            []uint64
	Success, Finalized, ProviderTracked bool
}

func (i *Inclusion) trackedCreation() bool {
	return i != nil && i.Success && i.ProviderTracked && i.DataSetID != 0 && i.ClientDataSetID != 0 && len(i.PieceIDs) == 0
}

var (
	ErrNonceConsumed   = errors.New("backend FWSS payer nonce is already consumed")
	ErrDatasetNotReady = errors.New("backend dataset creation is not canonical, finalized, and provider-tracked")
)

func (c *Client) PrepareCreate(ctx context.Context, nonce uint64) (Operation, error) {
	if nonce == 0 {
		return Operation{}, errors.New("backend create nonce must not be zero")
	}
	view, err := c.unusedNonce(ctx, nonce)
	if err != nil {
		return Operation{}, err
	}
	value, err := chainevidence.ReadContract(ctx, c.chain, view.Hash,
		chainevidence.ReadCall{To: c.cfg.Verifier, Data: contractevents.PDP.PackFILCLEANUPDEPOSIT()}, contractevents.PDP.UnpackFILCLEANUPDEPOSIT)
	if err != nil {
		return Operation{}, err
	}
	id := uintBig(nonce)
	sig, err := c.signer.SignCreateDataSet(ctx, signerwire.CreateDataSet{
		Payer: c.cfg.Payer, Payee: c.cfg.Payee, ClientDataSetID: (*hexutil.Big)(id),
	})
	if err != nil {
		return Operation{}, fmt.Errorf("sign backend create authorization: %w", err)
	}
	extra, err := contractevents.FWSSCreate.Pack(c.cfg.Payer, id, []string(nil), []string(nil), sig)
	if err != nil {
		return Operation{}, err
	}
	calldata := contractevents.PDP.PackCreateDataSet(c.cfg.FWSS, extra)
	body, err := json.Marshal(struct {
		RecordKeeper string `json:"recordKeeper"`
		ExtraData    string `json:"extraData"`
	}{c.cfg.FWSS.Hex(), hexutil.Encode(extra)})
	if err != nil {
		return Operation{}, err
	}
	return Operation{Kind: Create, ClientDataSetID: nonce, Nonce: nonce, Body: body, Calldata: calldata, Value: value, StartBlock: uint64(*view.Number)}, nil
}

func (c *Client) PrepareAdd(ctx context.Context, dataset *Inclusion, nonce uint64, pieceCIDs []string) (Operation, error) {
	if !dataset.trackedCreation() {
		return Operation{}, ErrDatasetNotReady
	}
	if nonce == 0 || nonce == dataset.ClientDataSetID || len(pieceCIDs) == 0 || len(pieceCIDs) > maxCalldata/128 {
		return Operation{}, errors.New("backend append needs a distinct nonzero nonce and a bounded, nonempty piece list")
	}
	view, err := c.unusedNonce(ctx, nonce)
	if err != nil {
		return Operation{}, err
	}
	if err := c.checkCreation(ctx, view, dataset.BlockNumber, dataset.BlockHash); err != nil {
		return Operation{}, err
	}
	if err := c.checkDataset(ctx, view, dataset.DataSetID, dataset.ClientDataSetID); err != nil {
		return Operation{}, err
	}
	pieces := make([]pdphttp.Piece, len(pieceCIDs))
	cids := make([]contractevents.CidsCid, len(pieceCIDs))
	pieceData := make([]hexutil.Bytes, len(pieceCIDs))
	roots := make(map[[32]byte]struct{}, len(pieceCIDs))
	for i, text := range pieceCIDs {
		piece, err := piececid.ParseText(text)
		if err != nil {
			return Operation{}, fmt.Errorf("backend piece %d: %w", i, err)
		}
		root := piece.Root()
		if _, exists := roots[root]; exists {
			return Operation{}, errors.New("Curio add does not accept duplicate subpiece commitments in a batch")
		}
		roots[root] = struct{}{}
		pieces[i] = pdphttp.Piece{PieceCID: text, SubPieces: []pdphttp.SubPiece{{SubPieceCID: text}}}
		cids[i].Data, pieceData[i] = piece.Bytes, piece.Bytes
	}
	nonceBig := uintBig(nonce)
	sig, err := c.signer.SignAddPieces(ctx, signerwire.AddPieces{
		Payer:           c.cfg.Payer,
		DataSetID:       (*hexutil.Big)(uintBig(dataset.DataSetID)),
		ClientDataSetID: (*hexutil.Big)(uintBig(dataset.ClientDataSetID)),
		Nonce:           (*hexutil.Big)(nonceBig),
		PieceData:       pieceData,
	})
	if err != nil {
		return Operation{}, fmt.Errorf("sign backend add authorization: %w", err)
	}
	extra, err := contractevents.FWSSAdd.Pack(nonceBig, [][]string(nil), [][]string(nil), sig)
	if err != nil {
		return Operation{}, err
	}
	calldata := contractevents.PDP.PackAddPieces(uintBig(dataset.DataSetID), common.Address{}, cids, extra)
	if len(calldata) > maxCalldata {
		return Operation{}, errors.New("backend add exceeds the Filecoin message limit")
	}
	body, err := json.Marshal(pdphttp.AddRequest{Pieces: pieces, ExtraData: hexutil.Encode(extra)})
	if err != nil {
		return Operation{}, err
	}
	return Operation{Kind: Add, DataSetID: dataset.DataSetID, ClientDataSetID: dataset.ClientDataSetID, Nonce: nonce,
		PieceCIDs: slices.Clone(pieceCIDs), Body: body, Calldata: calldata, Value: new(big.Int), StartBlock: uint64(*view.Number),
		CreationBlockHash: dataset.BlockHash, CreationBlockNumber: dataset.BlockNumber}, nil
}

func uintBig(n uint64) *big.Int { return new(big.Int).SetUint64(n) }
