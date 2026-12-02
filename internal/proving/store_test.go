package proving

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostgresProofActionHandoffSurvivesLeaseTakeover(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	first, next := NewStore(pools[0]), NewStore(pools[1])
	requests := txmanager.NewStore(pools[1], txmanager.Wakes{Dataset: WakeDataset})
	admissions := clientservice.NewStore(pools[1], requests, storage.New(pools[1]))
	value, ok := uint256.FromBig(new(big.Int).Lsh(big.NewInt(9), 128))
	if !ok {
		t.Fatal("invalid fixture call value")
	}
	call := txmanager.Call{ChainID: 314159, Value: value, GasLimit: 110_000, Data: []byte{5, 6, 7, 8},
		Sender: "0x0000000000000000000000000000000000000001", Target: "0x0000000000000000000000000000000000000002"}
	if err := postgres.Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	cfg := evm.Config{ChainID: call.ChainID, FWSS: common.HexToAddress("0x4"),
		Verifier: common.HexToAddress(call.Target), Sender: common.HexToAddress(call.Sender)}
	const dataset = uint64(72)
	client := newProofClientDataset(t, ctx, pools[0], requests, cfg, dataset)
	otherCfg := cfg
	otherCfg.ChainID++
	other := newProofClientDataset(t, ctx, pools[0], requests, otherCfg, dataset)
	incarnation, err := admissions.CurrentDataset(ctx, cfg.ChainID, client.datasetID)
	requireProofError(t, err)
	basis, err := requests.CurrentBasis(ctx, call.ChainID)
	if err != nil {
		t.Fatal(err)
	}
	otherClaim, err := next.Claim(ctx, otherCfg.ChainID, time.Minute)
	if err != nil || otherClaim.datasetID != other.datasetID {
		t.Fatalf("other chain did not retain an independent dataset lease: %+v, %v", otherClaim, err)
	}
	original, err := first.Claim(ctx, cfg.ChainID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pools[1].Exec(ctx, `UPDATE proof_dataset_work SET lease_until = clock_timestamp() WHERE dataset_id = $1`, original.datasetID); err != nil {
		t.Fatal(err)
	}
	takeover, err := next.Claim(ctx, cfg.ChainID, time.Minute)
	if err != nil || takeover.datasetID != client.datasetID {
		t.Fatalf("takeover lost proof dataset %s: %+v, %v", client.datasetID, takeover, err)
	}
	if err := first.EnqueueAction(ctx, original, admissions, requests, basis, incarnation, cfg.FWSS.Hex(),
		[]byte("old challenge"), true, call); !errors.Is(err, ErrLostLease) {
		t.Fatalf("stale action publish: %v", err)
	}
	if _, err := requests.ClaimDue(ctx, time.Minute); !errors.Is(err, txmanager.ErrNotFound) {
		t.Fatalf("expired dataset claim escaped to the transaction executor: %v", err)
	}
	if err := pgx.BeginFunc(ctx, pools[1], func(tx pgx.Tx) error { return chainevidence.AdvanceBasis(ctx, tx, call.ChainID) }); err != nil {
		t.Fatal(err)
	}
	if err := next.EnqueueAction(ctx, takeover, admissions, requests, basis, incarnation, cfg.FWSS.Hex(),
		[]byte("old challenge"), true, call); !errors.Is(err, ErrDatasetChanged) {
		t.Fatalf("old-branch action publish: %v", err)
	}
	basis, err = requests.CurrentBasis(ctx, call.ChainID)
	if err != nil {
		t.Fatal(err)
	}
	revalidateProofCreation(t, ctx, requests, client)
	if err := next.EnqueueAction(ctx, takeover, admissions, requests, basis, incarnation, cfg.FWSS.Hex(),
		[]byte("new challenge"), true, call); err != nil {
		t.Fatal(err)
	}
	claim, err := requests.ClaimDue(ctx, time.Minute)
	if err != nil || !bytes.Equal(claim.Call.Data, call.Data) || claim.Call.Value != call.Value || claim.Call.GasLimit != call.GasLimit {
		t.Fatalf("approved action did not retain the exact executable request: %+v, %v", claim, err)
	}
	var actionID pgtype.UUID
	if err := actionID.Scan(claim.ID); err != nil {
		t.Fatal(err)
	}
	intent, err := first.GetAction(ctx, actionID)
	if err != nil || intent.Incarnation != incarnation || string(intent.Expected) != "new challenge" {
		t.Fatalf("request lacks its matching current proof intent: %+v, %v", intent, err)
	}

	// Publish a real receipt while a dataset worker is leased and another
	// transaction holds the Client dataset lock. The publish must not need
	// that lock, and the pending wake must survive the worker's finish.
	receipt := issueProofFixture(t, ctx, pools[1], requests, claim, actionID, 41)
	requireProofError(t, pgx.BeginFunc(ctx, pools[0], func(tx pgx.Tx) error {
		return WakeDataset(ctx, tx, takeover.datasetID)
	}))
	active, err := first.Claim(ctx, cfg.ChainID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	requireProofError(t, pgx.BeginFunc(ctx, pools[0], func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT id FROM client_datasets WHERE id = $1 FOR UPDATE`, takeover.datasetID); err != nil {
			return err
		}
		deadline, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		return requests.RecordReceipt(deadline, claim, receipt, time.Hour)
	}))
	if err := first.Finish(ctx, active, waitForWake); err != nil {
		t.Fatal(err)
	}
	woken, err := next.Claim(ctx, cfg.ChainID, time.Minute)
	if err != nil || woken.datasetID != incarnation.DatasetID {
		t.Fatalf("wake accepted during the claim was lost: %+v, %v", woken, err)
	}
}

func TestPostgresProofReopenedActionBlocksNewWork(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 1)
	pool := pools[0]
	requireProofError(t, postgres.Migrate(ctx, pool))
	cfg := evm.Config{ChainID: 314159, FWSS: common.HexToAddress("0x4"),
		Verifier: common.HexToAddress("0x2"), Sender: common.HexToAddress("0x1")}
	saved := NewStore(pool)
	requests := txmanager.NewStore(pool, txmanager.Wakes{Dataset: WakeDataset})
	admissions := clientservice.NewStore(pool, requests, storage.New(pool))
	client := newProofClientDataset(t, ctx, pool, requests, cfg, 72)
	incarnation, err := admissions.CurrentDataset(ctx, cfg.ChainID, client.datasetID)
	requireProofError(t, err)
	call := txmanager.Call{ChainID: cfg.ChainID, Sender: cfg.Sender.Hex(), Target: cfg.Verifier.Hex(), GasLimit: 110_000, Data: []byte{2}}
	claimWork := func() Lease {
		t.Helper()
		lease, err := saved.Claim(ctx, cfg.ChainID, time.Minute)
		requireProofError(t, err)
		return lease
	}
	enqueue := func(lease Lease, preconditions string) error {
		t.Helper()
		basis, err := requests.CurrentBasis(ctx, cfg.ChainID)
		requireProofError(t, err)
		return saved.EnqueueAction(ctx, lease, admissions, requests, basis, incarnation, cfg.FWSS.Hex(),
			[]byte(preconditions), true, call)
	}
	include := func(n uint64) (pgtype.UUID, txmanager.Receipt) {
		t.Helper()
		claim, err := requests.ClaimDue(ctx, time.Minute)
		requireProofError(t, err)
		var id pgtype.UUID
		requireProofError(t, id.Scan(claim.ID))
		receipt := issueProofFixture(t, ctx, pool, requests, claim, id, n)
		requireProofError(t, requests.RecordReceipt(ctx, claim, receipt, time.Hour))
		return id, receipt
	}

	requireProofError(t, enqueue(claimWork(), "old action"))
	old, oldReceipt := include(41)
	requireProofError(t, enqueue(claimWork(), "new action"))
	newer, newerReceipt := include(42)

	forceProofRequestDue(t, ctx, pool, old)
	oldClaim, err := requests.ClaimDue(ctx, time.Minute)
	requireProofError(t, err)
	if oldClaim.ID != old.String() {
		t.Fatalf("claimed %s, expected old proof %s", oldClaim.ID, old)
	}
	requireProofError(t, requests.ClearReceipt(ctx, oldClaim, time.Hour))
	for range 2 {
		claim, err := requests.ClaimDue(ctx, time.Minute)
		requireProofError(t, err)
		switch claim.ID {
		case newer.String():
			requireProofError(t, requests.RecordReceipt(ctx, claim, newerReceipt, time.Hour))
		case client.requestID.String():
			requireProofError(t, requests.RecordReceipt(ctx, claim, client.receipt, time.Hour))
		default:
			t.Fatalf("unexpected request during branch revalidation: %s", claim.ID)
		}
	}
	lease := claimWork()
	if err := enqueue(lease, "third action"); !errors.Is(err, ErrDatasetChanged) {
		t.Fatalf("reopened historical action did not block a new action: %v", err)
	}
	worker := NewWorker(saved, admissions, nil, requests, nil, cfg, nil, nil)
	requireProofError(t, worker.advanceProving(ctx, lease))
	if _, err := saved.Claim(ctx, cfg.ChainID, time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("blocked dataset should wait for a request wake: %v", err)
	}

	forceProofRequestDue(t, ctx, pool, old)
	oldClaim, err = requests.ClaimDue(ctx, time.Minute)
	requireProofError(t, err)
	if oldClaim.ID != old.String() {
		t.Fatalf("claimed %s, expected unresolved proof %s", oldClaim.ID, old)
	}
	oldReceipt.BlockHash = common.BigToHash(uintArg(43)).Hex()
	oldReceipt.BlockNumber = 43
	requireProofError(t, requests.RecordReceipt(ctx, oldClaim, oldReceipt, time.Hour))
	requireProofError(t, enqueue(claimWork(), "third action"))
}

func TestPostgresProofCheckRetriesAbsentMembership(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 1)
	pool := pools[0]
	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	cfg := evm.Config{ChainID: 314159, FWSS: common.HexToAddress("0x4"),
		Verifier: common.HexToAddress("0x2"), Sender: common.HexToAddress("0x1")}
	saved := NewStore(pool)
	requests := txmanager.NewStore(pool, txmanager.Wakes{Dataset: WakeDataset})
	stored := storage.New(pool)
	worker := NewWorker(saved, clientservice.NewStore(pool, requests, stored), nil, requests, nil, cfg, nil, nil)
	const dataset = uint64(72)
	client := newProofClientDataset(t, ctx, pool, requests, cfg, dataset)
	incarnation, err := worker.admission.CurrentDataset(ctx, cfg.ChainID, client.datasetID)
	requireProofError(t, err)
	lease, err := saved.Claim(ctx, cfg.ChainID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	basis, err := requests.CurrentBasis(ctx, cfg.ChainID)
	if err != nil {
		t.Fatal(err)
	}

	id := uintArg(dataset)
	state := expected{Kind: Activate, Dataset: dataset, NextChallenge: 28,
		Schedule: schedule{Period: 10, Window: 5, Count: 1}}
	data := pdp.PackNextProvingPeriod(id, uintArg(state.NextChallenge), nil)
	call := txmanager.Call{ChainID: cfg.ChainID, Sender: cfg.Sender.Hex(), Target: cfg.Verifier.Hex(), Data: data, GasLimit: 110_000}
	action := &Action{state: state}
	payload, err := action.PersistedState()
	if err != nil {
		t.Fatal(err)
	}
	if err := saved.EnqueueAction(ctx, lease, worker.admission, requests, basis, incarnation, worker.fwss,
		payload, false, call); err != nil {
		t.Fatal(err)
	}
	claim, err := requests.ClaimDue(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var actionID pgtype.UUID
	if err := actionID.Scan(claim.ID); err != nil {
		t.Fatal(err)
	}

	// Run real pinned verifier preflight on an unchanged activation call
	// before and after the original Client membership loses applicability.
	listenerView := common.HexToAddress("0x5")
	viewABI, err := contractevents.StateViewMetaData.ParseABI()
	if err != nil {
		t.Fatal(err)
	}
	config, err := viewABI.Methods["getPDPConfig"].Outputs.Pack(uint64(10), uintArg(5), uintArg(1), uintArg(0))
	if err != nil {
		t.Fatal(err)
	}
	zero := uintArg(0)
	info, err := contractevents.FWSSABI.Methods["getDataSet"].Outputs.Pack(contractevents.DataSetInfoView{
		PdpRailId: uintArg(1), CacheMissRailId: zero, CdnRailId: zero, CommissionBps: zero, ClientDataSetId: zero,
		PdpEndEpoch: zero, ProviderId: zero, PendingOneTimePayments: zero, LifecycleReserveBalance: zero, DataSetId: id,
	})
	if err != nil {
		t.Fatal(err)
	}
	removals, err := contractevents.PDPABI.Methods["getScheduledRemovals"].Outputs.Pack([]*big.Int{})
	if err != nil {
		t.Fatal(err)
	}
	word := func(v uint64) []byte { return common.BigToHash(uintArg(v)).Bytes() }
	responses := make(map[string]hexutil.Bytes)
	respond := func(to common.Address, data, result []byte) {
		responses[string(to[:])+string(data)] = result
	}
	respond(cfg.Verifier, pdp.PackDataSetLive(id), word(1))
	respond(cfg.Verifier, pdp.PackGetDataSetListener(id), common.BytesToHash(cfg.FWSS[:]).Bytes())
	respond(cfg.Verifier, pdp.PackGetDataSetLeafCount(id), word(4))
	respond(cfg.Verifier, pdp.PackGetNextChallengeEpoch(id), word(0))
	respond(cfg.Verifier, pdp.PackGetChallengeRange(id), word(0))
	respond(cfg.Verifier, pdp.PackGetScheduledRemovals(id), removals)
	respond(cfg.Verifier, pdp.PackGetChallengeFinality(), word(1))
	respond(cfg.Verifier, call.Data, []byte{})
	respond(cfg.FWSS, fwss.PackViewContractAddress(), common.BytesToHash(listenerView[:]).Bytes())
	respond(listenerView, fwssView.PackGetPDPConfig(), config)
	respond(listenerView, fwssView.PackProvingActivationEpoch(id), word(0))
	respond(listenerView, fwssView.PackProvingDeadline(id), word(0))
	respond(listenerView, fwssView.PackProvenThisPeriod(id), word(0))
	respond(listenerView, fwss.PackGetDataSet(id), info)
	originalHash := common.HexToHash(incarnation.CreationHash)
	head := proofBlock(20, common.BigToHash(uintArg(20)), originalHash)
	readRPC := &proofCheckRPC{
		transitionReadRPC: transitionReadRPC{cfg.Sender, head.Hash, responses},
		head:              head,
	}
	conn := dialProofRPC(t, readRPC)
	worker.proving, err = NewAdapter(Config{Verifier: cfg.Verifier, FWSS: cfg.FWSS, Sender: cfg.Sender}, conn)
	requireProofError(t, err)
	check := func(label string, want bool, wantErr error) {
		t.Helper()
		valid, err := worker.CheckProof(ctx, actionID, claim.Call)
		if valid != want || !errors.Is(err, wantErr) {
			t.Fatalf("%s: check = %t, %v; want %t, %v", label, valid, err, want, wantErr)
		}
	}
	check("applicable membership", true, nil)
	requireProofError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return chainevidence.AdvanceBasis(ctx, tx, cfg.ChainID)
	}))
	check("sendable action retries while membership is stale", false, errProofMembershipUnavailable)
	readRPC.setHead(proofBlock(28, common.BigToHash(uintArg(28)), originalHash))
	check("obsolete action can stop without restored membership", false, nil)
	readRPC.setHead(head)
	revalidateProofCreation(t, ctx, requests, client)
	check("same receipt is usable once revalidated", true, nil)

	forceProofRequestDue(t, ctx, pool, client.requestID)
	creationClaim, err := requests.ClaimDue(ctx, time.Minute)
	requireProofError(t, err)
	if creationClaim.ID != client.requestID.String() {
		t.Fatalf("claimed %s, expected creation %s", creationClaim.ID, client.requestID)
	}
	requireProofError(t, requests.ClearReceipt(ctx, creationClaim, 0))
	replacementHash := common.BigToHash(uintArg(101))
	readRPC.parent = proofBlock(incarnation.CreationBlock, replacementHash, common.Hash{})
	readRPC.setHead(proofBlock(20, common.BigToHash(uintArg(21)), replacementHash))
	check("orphaned creation cannot issue", false, nil)

	creationClaim, err = requests.ClaimDue(ctx, time.Minute)
	requireProofError(t, err)
	if creationClaim.ID != client.requestID.String() {
		t.Fatalf("claimed %s, expected creation %s", creationClaim.ID, client.requestID)
	}
	replacement := client.receipt
	replacement.BlockHash = replacementHash.Hex()
	requireProofError(t, requests.RecordReceipt(ctx, creationClaim, replacement, time.Hour))
	current, err := worker.admission.CurrentDataset(ctx, cfg.ChainID, client.datasetID)
	requireProofError(t, err)
	if current == incarnation || current.VerifierDatasetID != dataset {
		t.Fatalf("Client did not expose new incarnation using the same numeric target: %+v", current)
	}
	check("old action cannot issue against a reused numeric target", false, nil)

	// The RPC can return to the original branch while the Client database
	// still exposes the replacement incarnation. Keep the saved action.
	readRPC.setHead(head)
	check("restored creation awaits matching durable outcome", false, errProofMembershipUnavailable)
	forceProofRequestDue(t, ctx, pool, client.requestID)
	creationClaim, err = requests.ClaimDue(ctx, time.Minute)
	requireProofError(t, err)
	if creationClaim.ID != client.requestID.String() {
		t.Fatalf("claimed %s, expected creation %s", creationClaim.ID, client.requestID)
	}
	requireProofError(t, requests.ClearReceipt(ctx, creationClaim, 0))
	revalidateProofCreation(t, ctx, requests, client)
	restored, err := worker.admission.CurrentDataset(ctx, cfg.ChainID, client.datasetID)
	requireProofError(t, err)
	if restored != incarnation {
		t.Fatalf("restored creation did not recover its exact binding: %+v", restored)
	}
	check("restored exact creation is sendable again", true, nil)

	retained, err := saved.GetAction(ctx, actionID)
	if err != nil || retained.Incarnation != incarnation {
		t.Fatalf("reorg changed original action intent: %+v, %v", retained, err)
	}
}

type proofCheckRPC struct {
	transitionReadRPC
	mu           sync.Mutex
	head, parent chainevidence.Block
}

func (s *proofCheckRPC) GetBlockByNumber(at string, full bool) (*chainevidence.Block, error) {
	if full {
		return nil, errors.New("unexpected full proving block request")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if at != "latest" && at != hexutil.EncodeUint64(uint64(*s.head.Number)) {
		return nil, errors.New("unexpected proof block selector")
	}
	head := s.head
	return &head, nil
}

func (s *proofCheckRPC) GetBlockByHash(hash common.Hash, full bool) (*chainevidence.Block, error) {
	if !full && hash == s.parent.Hash {
		return &s.parent, nil
	}
	return nil, errors.New("unexpected proof parent")
}

func (s *proofCheckRPC) setHead(head chainevidence.Block) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.head, s.block = head, head.Hash
}

func (s *proofCheckRPC) Call(call chainevidence.ReadCall, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.transitionReadRPC.Call(call, at)
}

type proofClientFixture struct {
	datasetID, requestID pgtype.UUID
	receipt              txmanager.Receipt
}

// Reserve the nonce normally and seed the possibly-issued attempt without
// running the external sender. All outcome publication uses Txmanager.
func issueProofFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, requests *txmanager.Store,
	claim txmanager.Claim, id pgtype.UUID, block uint64) txmanager.Receipt {
	t.Helper()
	_, err := requests.ReserveNonce(ctx, claim, 1)
	requireProofError(t, err)
	hash := common.BigToHash(uintArg(block)).Hex()
	_, err = pool.Exec(ctx, `INSERT INTO tx_attempts (request_id, attempt_number, chain_id, signed_hash, signed_bytes, issued)
		VALUES ($1, 1, $2, $3, '\x01', true)`, id, claim.Call.ChainID, hash)
	requireProofError(t, err)
	return txmanager.Receipt{TxHash: hash, BlockHash: hash, BlockNumber: block, Success: true}
}

func newProofClientDataset(t *testing.T, ctx context.Context, pool *pgxpool.Pool, requests *txmanager.Store,
	cfg evm.Config, verifierDatasetID uint64) proofClientFixture {
	t.Helper()
	piece, err := piececid.ParseText("bafkzcibcaabn4iqku7pqecmgm3z5djypffroztafkcbdtqhnguzi2jxdcmboyfy")
	requireProofError(t, err)
	var f proofClientFixture
	call := txmanager.Call{ChainID: cfg.ChainID, Sender: cfg.Sender.Hex(), Target: cfg.Verifier.Hex(), GasLimit: 110_000, Data: []byte{1}}
	requireProofError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		fwss := cfg.FWSS.Hex()
		if err := chainevidence.InstallDeployment(ctx, tx, chainevidence.Deployment{
			ChainID: cfg.ChainID, FWSS: cfg.FWSS, Verifier: cfg.Verifier, FilecoinPay: common.HexToAddress("0x3"),
		}); err != nil {
			return err
		}
		if err := chainevidence.EnsureBasis(ctx, tx, cfg.ChainID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO client_datasets (chain_id, fwss, payer, payee, client_dataset_id, required_profile)
			VALUES ($1, $2, $3, $3, 42, $4) RETURNING id, gen_random_uuid()`,
			cfg.ChainID, fwss, call.Sender, placementprofile.Standard).Scan(&f.datasetID, &f.requestID); err != nil {
			return err
		}
		if err := RegisterDataset(ctx, tx, f.datasetID, cfg.ChainID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO client_admissions (id, client_dataset_ref,
			client, chain_id, fwss, payer, payee, add_nonce, create_nonce, client_dataset_id, binding, entry_count)
			VALUES ($1, $2, 'alice', $3, $4, $5, $5, 43, 42, 42, '\x01', 1)`,
			f.requestID, f.datasetID, cfg.ChainID, fwss, call.Sender); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `WITH upload AS (
			INSERT INTO client_uploads (client, chain_id, fwss, provider_id,
				creation_deadline, max_size, piece_cid, piece_size)
			VALUES ('alice', $1, $2, 'provider', clock_timestamp(), 1024, $3, $4) RETURNING id
		) INSERT INTO client_entries (admission_id, entry_index, client, chain_id, fwss, upload_id, piece_cid)
		SELECT $5, 0, 'alice', $1, $2, upload.id, $6 FROM upload`,
			cfg.ChainID, fwss, piece.String(), piece.RawSize(), f.requestID, piece.Bytes); err != nil {
			return err
		}
		return requests.EnqueueClient(ctx, tx, f.requestID, f.datasetID, call, fwss, 1, nil, nil)
	}))
	claim, err := requests.ClaimDue(ctx, time.Minute)
	requireProofError(t, err)
	if claim.ID != f.requestID.String() {
		t.Fatalf("claimed %s, expected creation %s", claim.ID, f.requestID)
	}
	_, err = requests.ReserveNonce(ctx, claim, 1)
	requireProofError(t, err)
	requireProofError(t, requests.SaveSigned(ctx, claim, txmanager.SignedTx{Hash: common.BigToHash(uintArg(31)).Hex(), Raw: []byte{1}}))
	f.receipt = txmanager.Receipt{BlockHash: common.BigToHash(uintArg(100)).Hex(), BlockNumber: 8,
		Success: true, DatasetID: &verifierDatasetID, PieceIDs: []uint64{1}}
	requireProofError(t, requests.RecordReceipt(ctx, claim, f.receipt, time.Hour))
	return f
}

func revalidateProofCreation(t *testing.T, ctx context.Context, requests *txmanager.Store, f proofClientFixture) {
	t.Helper()
	claim, err := requests.ClaimDue(ctx, time.Minute)
	requireProofError(t, err)
	if claim.ID != f.requestID.String() {
		t.Fatalf("claimed %s, expected stale creation %s", claim.ID, f.requestID)
	}
	requireProofError(t, requests.RecordReceipt(ctx, claim, f.receipt, time.Hour))
}

func forceProofRequestDue(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id pgtype.UUID) {
	t.Helper()
	_, err := pool.Exec(ctx, `UPDATE tx_requests SET due_at = clock_timestamp() WHERE id = $1`, id)
	requireProofError(t, err)
}

func requireProofError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
