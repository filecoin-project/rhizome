package curio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/filecoin-project/rhizome/internal/platform/assert"
	"github.com/filecoin-project/rhizome/internal/platform/curio/staging"
	"github.com/filecoin-project/rhizome/internal/platform/signer"
	"github.com/filecoin-project/rhizome/internal/platform/signer/signerwire"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/protocol/pdphttp"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/jackc/pgx/v5/pgtype"
)

// DevnetOperations uses native Skiff pull status and public retrieval. The
// smoke assumes staging lasts through the run; HTTP HEAD is not a lease.
type DevnetOperations struct {
	Operations
	signer             *signer.Client
	source             *pdphttp.PieceSource
	http               *http.Client
	payer, payee, fwss common.Address
	pullURL            string
}

func NewDevnetOperations(operations Operations, signer *signer.Client, pullURL string, payer, payee, fwss common.Address) (*DevnetOperations, error) {
	if !pdphttp.ValidLoopbackURL(pullURL) {
		return nil, errors.New("native Curio pull endpoint must be loopback")
	}
	source, err := pdphttp.NewPieceSource(operations.retrieval, 2*time.Second)
	if err != nil {
		return nil, err
	}
	return &DevnetOperations{Operations: operations, signer: signer, source: source, payer: payer, payee: payee, fwss: fwss, pullURL: pullURL,
		http: &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{MaxResponseHeaderBytes: 32 << 10, IdleConnTimeout: 90 * time.Second},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (p *DevnetOperations) Close() {
	p.http.CloseIdleConnections()
}

func (p *DevnetOperations) Pull(ctx context.Context, request storage.PullRequest) (storage.PullResult, error) {
	piece, err := piececid.ParseText(request.PieceCID)
	if err != nil || uint64(piece.RawSize()) > request.ByteLimit || !pdphttp.ValidLoopbackURL(request.SourceURL) {
		return storage.PullResult{}, errors.New("invalid native Curio pull source or size")
	}
	var id pgtype.UUID
	if err := id.Scan(request.ID); err != nil {
		return storage.PullResult{}, err
	}
	extra, err := p.pullAuthorization(ctx, id.Bytes, piece.Bytes)
	if err != nil {
		return storage.PullResult{}, err
	}
	keeper := p.fwss.Hex()
	body, err := json.Marshal(nativePullRequest{RecordKeeper: keeper, ExtraData: hexutil.Encode(extra),
		Pieces: []nativePullPiece{{PieceCID: request.PieceCID, SourceURL: request.SourceURL}}})
	if err != nil {
		return storage.PullResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.pullURL, bytes.NewReader(body))
	if err != nil {
		return storage.PullResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.http.Do(req)
	if err != nil {
		return storage.PullResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return storage.PullResult{}, fmt.Errorf("native Curio pull: HTTP %d", resp.StatusCode)
	}
	var status struct {
		Pieces []struct {
			PieceCID string `json:"pieceCid"`
			Status   string `json:"status"`
		} `json:"pieces"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&status); err != nil {
		return storage.PullResult{}, err
	}
	if len(status.Pieces) != 1 || status.Pieces[0].PieceCID != request.PieceCID {
		return storage.PullResult{}, errors.New("native Curio pull response does not match the requested piece")
	}
	switch status.Pieces[0].Status {
	case "pending", "inProgress", "retrying":
		return storage.PullResult{}, nil
	case "failed":
		return storage.PullResult{DefinitiveFailure: true}, nil
	case "complete":
	default:
		return storage.PullResult{}, errors.New("unknown native Curio pull status")
	}
	retrievalURL, err := p.source.Head(ctx, request.PieceCID, uint64(piece.RawSize()))
	if err != nil {
		return storage.PullResult{}, err
	}
	// Storage uses a nonempty reference to identify completed staging.
	// Native devnet staging is addressed by destination and PieceCID.
	return storage.PullResult{PieceCID: request.PieceCID, StagingReference: request.PieceCID,
		RetrievalURL: retrievalURL, RetainedUntil: smokeStagingDeadline()}, nil
}

type nativePullRequest struct {
	RecordKeeper string            `json:"recordKeeper"`
	ExtraData    string            `json:"extraData"`
	Pieces       []nativePullPiece `json:"pieces"`
}

type nativePullPiece struct {
	PieceCID  string `json:"pieceCid"`
	SourceURL string `json:"sourceUrl"`
}

func (p *DevnetOperations) pullAuthorization(ctx context.Context, id [16]byte, piece []byte) ([]byte, error) {
	// Skiff identifies a pull by the hash of extraData. The persisted transfer
	// UUID and the dev signer's deterministic signatures reproduce that exact
	// hash on takeover. The high bits use a separate range from the harness
	// provisioning IDs and locally selected backend add nonces.
	clientID := new(big.Int).SetBytes(id[:])
	nonce := new(big.Int).SetBit(clientID, 129, 1)
	clientID.SetBit(clientID, 128, 1)
	create, err := p.signer.SignCreateDataSet(ctx, signerwire.CreateDataSet{Payer: p.payer, Payee: p.payee, ClientDataSetID: (*hexutil.Big)(clientID)})
	if err != nil {
		return nil, err
	}
	add, err := p.signer.SignDevnetPullAdd(ctx, signerwire.AddPieces{Payer: p.payer, ClientDataSetID: (*hexutil.Big)(clientID),
		Nonce: (*hexutil.Big)(nonce), PieceData: []hexutil.Bytes{piece}})
	if err != nil {
		return nil, err
	}
	createData, err := contractevents.FWSSCreate.Pack(p.payer, clientID, []string(nil), []string(nil), create)
	assert.That(ctx, err == nil, "FWSS devnet pull create authorization must pack with the checked-in ABI")
	addData, err := contractevents.FWSSAdd.Pack(nonce, [][]string(nil), [][]string(nil), add)
	assert.That(ctx, err == nil, "FWSS devnet pull add authorization must pack with the checked-in ABI")
	extra, err := contractevents.PDPCreateAndAdd.Pack(createData, addData)
	assert.That(ctx, err == nil, "PDP devnet pull create-and-add authorization must pack with the checked-in ABI")
	return extra, nil
}

func (p *DevnetOperations) Refresh(ctx context.Context, request storage.RefreshRequest) (storage.RefreshResult, error) {
	piece, err := piececid.ParseText(request.PieceCID)
	if err != nil {
		return storage.RefreshResult{}, err
	}
	if _, err := p.source.Head(ctx, request.PieceCID, uint64(piece.RawSize())); err != nil {
		return storage.RefreshResult{}, err
	}
	return storage.RefreshResult{RetainedUntil: smokeStagingDeadline()}, nil
}

// Staged supplies devnet admission evidence after Client service has already
// verified the public HEAD. The devnet prover uses those public bytes.
func (p *DevnetOperations) Staged(_ context.Context, request staging.RefreshRequest) (staging.RefreshResult, error) {
	return staging.RefreshResult{PieceCID: request.PieceCID, RetainedUntil: smokeStagingDeadline(), WitnessReady: true}, nil
}

func smokeStagingDeadline() time.Time {
	// Local planning horizon, not a provider-guaranteed retention deadline.
	return time.Now().UTC().Add(2 * time.Hour)
}
