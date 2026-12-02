package backendaudit

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/storage"
)

func TestReadNeedsFreshCanonicalNonceEvidence(t *testing.T) {
	const (
		created = 40
		view    = 100
		head    = 105
		depth   = head - view
	)
	request := storage.BatchAudit{
		DatasetID: 42, Nonce: 104, FirstID: 0, Count: 2, NotBefore: time.Unix(5000, 0),
		CreationBlock: created, CreationHash: auditFixtureHash(created).Hex(),
	}
	matching := nonceWord(0, 2, 0, 42)
	for _, tc := range []struct {
		name          string
		word          []byte
		first         uint64
		stamp         *hexutil.Uint64
		anchor        *auditBlock
		anchorErr     error
		listenerErr   error
		nonceErr      error
		nearHead      bool
		forkAfterRead bool
		timeout       bool
		skippedView   bool
		missingStamp  bool
		want          storage.AuditResult
		wantErr       bool
	}{
		{name: "matches piece zero", word: matching, want: storage.AuditMatch},
		{name: "zero nonce", word: nonceWord(0, 0, 0, 0), want: storage.AuditMismatch},
		{name: "shifted assigned IDs", word: nonceWord(0, 3, 0, 42), want: storage.AuditMismatch},
		{name: "expected range cannot wrap", word: nonceWord(0, 0, 0, 42), first: math.MaxUint64, wantErr: true},
		{name: "exclusive end spans uint64", word: nonceWord(1, 0, 0, 42), first: math.MaxUint64 - 1, want: storage.AuditMatch},
		{name: "different dataset", word: nonceWord(0, 2, 0, 43), want: storage.AuditMismatch},
		{name: "different upper dataset bits", word: nonceWord(0, 2, 1, 42), want: storage.AuditMismatch},
		{name: "creation-only outcome", word: nonceWord(0, 0, 0, 42), want: storage.AuditMismatch},
		{name: "short nonce response", word: matching[:31], wantErr: true},
		{name: "trailing nonce response", word: append(nonceWord(0, 2, 0, 42), 0), wantErr: true},
		{name: "latest fresh but deep view too old", stamp: new(hexutil.Uint64(4999))},
		{name: "deep view exactly at confirmation", stamp: new(hexutil.Uint64(5000))},
		{name: "missing timestamp is malformed", missingStamp: true, wantErr: true},
		{name: "insufficient depth", nearHead: true},
		{name: "skip null depth epoch", skippedView: true, word: matching, want: storage.AuditMatch},
		{name: "missing creation height is not proof", anchor: &auditBlock{}},
		{name: "replacement creation at the same height", anchor: &auditBlock{Number: new(hexutil.Uint64(created)), Hash: auditFixtureHash(created + 1)}, want: storage.AuditDatasetLost},
		{name: "creation height became a null round", anchorErr: auditRPCError{12, float64(created)}, want: storage.AuditDatasetLost},
		{name: "malformed creation height", anchor: &auditBlock{Number: new(hexutil.Uint64(created + 1)), Hash: auditFixtureHash(created)}, wantErr: true},
		{name: "replaced creation in stale view is not proof", stamp: new(hexutil.Uint64(4999)), anchor: &auditBlock{Number: new(hexutil.Uint64(created)), Hash: auditFixtureHash(created + 1)}},
		{name: "verifier reports dataset not live", listenerErr: auditRPCError{3, "0x5d946944"}, want: storage.AuditDatasetLost},
		{name: "unrecognized verifier error", listenerErr: auditRPCError{3, "0x00000000"}, wantErr: true},
		{name: "RPC rejects noncanonical view", nonceErr: errors.New("hash is not canonical"), wantErr: true},
		{name: "head fork after zero nonce read", word: nonceWord(0, 0, 0, 0), forkAfterRead: true},
		{name: "RPC timeout", timeout: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := request
			req.FirstID = tc.first
			chain := &auditChain{
				providerView: view, head: head, creation: created, creationBlock: tc.anchor, creationErr: tc.anchorErr,
				payer: common.HexToAddress("0x101"), fwss: common.HexToAddress("0x102"), verifier: common.HexToAddress("0x103"),
				word: tc.word, listenerErr: tc.listenerErr, nonceErr: tc.nonceErr, forkHead: tc.forkAfterRead, timeout: tc.timeout,
				viewStamp: new(hexutil.Uint64(5001)), skipView: tc.skippedView,
			}
			if tc.stamp != nil || tc.missingStamp {
				chain.viewStamp = tc.stamp
			}
			if tc.nearHead {
				chain.head = created + depth - 1
			}
			reader := openFixture(t, chain, depth)
			ctx := t.Context()
			if tc.timeout {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
			}
			got, err := reader.Read(ctx, req)
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("Read = %v, %v; want %v (error: %v)", got, err, tc.want, tc.wantErr)
			}
			if tc.timeout && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Read error = %v; want deadline exceeded", err)
			}
		})
	}
}

func openFixture(t *testing.T, chain *auditChain, depth uint64) *Reader {
	t.Helper()
	srv := rpc.NewServer()
	t.Cleanup(srv.Stop)
	if err := srv.RegisterName("eth", chain); err != nil {
		t.Fatal(err)
	}
	http := httptest.NewServer(srv)
	t.Cleanup(http.Close)
	r, err := Open(t.Context(), http.URL, 314159, chain.fwss, chain.payer, chain.verifier, depth)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r
}

func nonceWord(nextHi, nextLo, datasetHi, datasetLo uint64) []byte {
	var word [32]byte
	binary.BigEndian.PutUint64(word[:8], nextHi)
	binary.BigEndian.PutUint64(word[8:16], nextLo)
	binary.BigEndian.PutUint64(word[16:24], datasetHi)
	binary.BigEndian.PutUint64(word[24:], datasetLo)
	return word[:]
}

func auditFixtureHash(n uint64) common.Hash { return common.BigToHash(new(big.Int).SetUint64(n)) }

type auditChain struct {
	providerView, head, creation uint64
	payer, fwss, verifier        common.Address
	viewStamp                    *hexutil.Uint64
	creationBlock                *auditBlock
	word                         []byte
	creationErr, listenerErr     error
	nonceErr                     error
	forkHead, timeout, skipView  bool
}

func (*auditChain) ChainId() string { return hexutil.EncodeUint64(314159) }

func (s *auditChain) GetBlockByNumber(at string, full bool) (*auditBlock, error) {
	if full {
		return nil, errors.New("unexpected full block request")
	}
	if at == "latest" {
		return &auditBlock{Number: new(hexutil.Uint64(s.head)), Hash: auditFixtureHash(s.head), Timestamp: new(hexutil.Uint64(5100))}, nil
	}
	height, err := hexutil.DecodeUint64(at)
	if err != nil {
		return nil, err
	}
	block := &auditBlock{Hash: auditFixtureHash(height), Number: new(hexutil.Uint64(height))}
	switch height {
	case s.head:
		if s.forkHead {
			block.Hash = auditFixtureHash(height + 1)
		}
	case s.providerView:
		if s.skipView {
			return nil, auditRPCError{12, float64(height)}
		}
		block.Timestamp = s.viewStamp
	case s.providerView - 1:
		if !s.skipView {
			return nil, fmt.Errorf("unexpected historical view %s", at)
		}
		block.Timestamp = s.viewStamp
	case s.creation:
		if s.creationErr != nil {
			return nil, s.creationErr
		}
		if s.creationBlock != nil {
			if s.creationBlock.Number == nil {
				return nil, nil
			}
			return s.creationBlock, nil
		}
	default:
		return nil, fmt.Errorf("unexpected block request %s", at)
	}
	return block, nil
}

func (s *auditChain) Call(ctx context.Context, call chainevidence.ReadCall, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	view := s.providerView
	if s.skipView {
		view--
	}
	if at.BlockHash == nil || *at.BlockHash != auditFixtureHash(view) || !at.RequireCanonical {
		return nil, errors.New("contract read was not pinned to the deep canonical view")
	}
	switch call.To {
	case s.verifier:
		if !bytes.Equal(call.Data, contractevents.PDP.PackGetDataSetListener(big.NewInt(42))) {
			return nil, errors.New("wrong verifier dataset")
		}
		if s.listenerErr != nil {
			return nil, s.listenerErr
		}
		return contractevents.PDPABI.Methods["getDataSetListener"].Outputs.Pack(s.fwss)
	case s.fwss:
		if !bytes.Equal(call.Data, contractevents.FWSS.PackClientNonces(s.payer, big.NewInt(104))) {
			return nil, errors.New("wrong payer/nonce lookup")
		}
		if s.timeout {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return s.word, s.nonceErr
	default:
		return nil, errors.New("unexpected contract read")
	}
}

type auditRPCError struct {
	code int
	data any
}

func (e auditRPCError) Error() string  { return "fixture RPC error" }
func (e auditRPCError) ErrorCode() int { return e.code }
func (e auditRPCError) ErrorData() any { return e.data }
