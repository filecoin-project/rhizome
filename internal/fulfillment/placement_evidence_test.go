package fulfillment

import (
	"math/big"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/backend"
	"github.com/filecoin-project/rhizome/internal/chainevidence"
	"github.com/filecoin-project/rhizome/internal/fulfillmentstore"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/testdb"
)

func TestPostgresPlacementEvidence(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 1)
	if err := store.New(pools[0]).Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	saved := fulfillmentstore.New(pools[0])
	if err := saved.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	rpcServer := rpc.NewServer()
	t.Cleanup(rpcServer.Stop)
	if err := rpcServer.RegisterName("eth", placementEvidenceChain{}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(rpcServer)
	t.Cleanup(server.Close)
	client, err := backend.Open(ctx, backend.Config{
		RPCURL: server.URL, ServiceURL: server.URL, ChainID: big.NewInt(1),
		Verifier: common.HexToAddress("0x1"), FWSS: common.HexToAddress("0x2"),
		Payer: common.HexToAddress("0x3"), Payee: common.HexToAddress("0x4"),
	}, struct{ backend.Signer }{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	const (
		dataset = 42
		cidA    = "bafkzcibcaac542av3szurbbscwuu3zjssvfwbpsvbjf6y3tukvlgl2nf5rha6pa"
		cidB    = "bafkzcibcpybwiktap34inmaex4wbs6cghlq5i2j2yd2bb2zndn5ep7ralzphkdy"
		cidC    = "bafkzcibcaablqfyjsvd3rrmqmd7n4f7i73ybzuxfq4p4za6lft2jeaaaaguxefq"
	)
	prefix := datasetPlacementPrefix(dataset)
	setup := func(t *testing.T, blockHash common.Hash) (*Worker, fulfillmentstore.Lease) {
		t.Helper()
		w := &Worker{saved: saved, backend: client, scope: t.Name()}
		lease, err := saved.Acquire(ctx, w.scope, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		creation := &backend.Inclusion{
			DataSetID: dataset, ClientDataSetID: 100, BlockNumber: 12, BlockHash: blockHash,
			Success: true, ProviderTracked: true, Finalized: true,
		}
		if err := saveRecord(ctx, saved, lease, backendCreateKey, 0, backendSlot{Inclusion: creation}); err != nil {
			t.Fatal(err)
		}
		return w, lease
	}
	add := func(t *testing.T, lease fulfillmentstore.Lease, name string, inclusion *backend.Inclusion, pieces ...string) {
		t.Helper()
		slot := backendSlot{Operation: backend.Operation{Kind: backend.Add, PieceCIDs: pieces}, Inclusion: inclusion}
		if err := saveRecord(ctx, saved, lease, prefix+name, 0, slot); err != nil {
			t.Fatal(err)
		}
	}
	creationHash := common.HexToHash("0xc")
	tracked := backend.Inclusion{
		DataSetID: dataset, BlockNumber: 19, BlockHash: common.HexToHash("0x13"),
		TxHash: common.HexToHash("0xa1"), PieceIDs: []uint64{9}, Success: true, ProviderTracked: true,
	}

	t.Run("current canonical placements in committed order", func(t *testing.T) {
		w, lease := setup(t, creationHash)
		batch := tracked
		batch.PieceIDs = []uint64{55, 3}
		last := tracked
		last.TxHash = common.HexToHash("0xa2")
		add(t, lease, cidB, &last, cidB)
		add(t, lease, cidC, &batch, cidC, cidA)

		reverted, untracked, wrongDataset, orphaned := tracked, tracked, tracked, batch
		reverted.Success = false
		untracked.ProviderTracked = false
		wrongDataset.DataSetID--
		orphaned.BlockHash = common.HexToHash("0xdead")
		add(t, lease, "pending", nil, cidC)
		add(t, lease, "reverted", &reverted, cidC)
		add(t, lease, "untracked", &untracked, cidC)
		add(t, lease, "wrong-dataset", &wrongDataset, cidC)
		add(t, lease, "orphaned", &orphaned, cidC) // mismatched count does not matter for an orphan
		if _, err := saved.Save(ctx, lease, datasetPlacementPrefix(dataset-1)+cidC, 0, []byte("not JSON")); err != nil {
			t.Fatal(err)
		}

		got, err := w.readPlacementEvidence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := []placementStatus{
			{CID: cidC, PieceID: "55", TxHash: batch.TxHash.Hex()},
			{CID: cidA, PieceID: "3", TxHash: batch.TxHash.Hex()},
			{CID: cidB, PieceID: "9", TxHash: last.TxHash.Hex()},
		}
		if got.DatasetID != "42" || !slices.Equal(got.Placements, want) {
			t.Fatalf("placement evidence = %+v; want dataset 42 and %+v", got, want)
		}
	})

	t.Run("orphaned creation hides the dataset and its placements", func(t *testing.T) {
		w, lease := setup(t, common.HexToHash("0xdead"))
		add(t, lease, cidA, &tracked, cidA)
		got, err := w.readPlacementEvidence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got.DatasetID != "" || got.Placements == nil || len(got.Placements) != 0 {
			t.Fatalf("placement evidence = %#v; want no dataset and a nonnil empty slice", got)
		}
	})

	t.Run("canonical placement must cover every committed piece", func(t *testing.T) {
		w, lease := setup(t, creationHash)
		add(t, lease, cidA, &tracked, cidA, cidB)
		_, err := w.readPlacementEvidence(ctx)
		if err == nil || err.Error() != "placement evidence does not cover its committed pieces" {
			t.Fatalf("placement evidence error = %v; want committed piece coverage error", err)
		}
	})
}

type placementEvidenceChain struct{}

func (placementEvidenceChain) ChainId() string { return "0x1" }

func (placementEvidenceChain) GetBlockByNumber(number rpc.BlockNumber, _ bool) *chainevidence.Block {
	if number == rpc.LatestBlockNumber {
		number = 20
	}
	height := hexutil.Uint64(number)
	return &chainevidence.Block{Hash: common.BigToHash(big.NewInt(int64(number))), Number: &height}
}
