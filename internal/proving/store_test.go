package proving

import (
	"bytes"
	"errors"
	"math"
	"math/big"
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
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestProofScopeRetainsLegacyEncoding(t *testing.T) {
	cfg := evm.Config{
		ChainID:  math.MaxInt64,
		Verifier: common.HexToAddress("0x52908400098527886e0f7030069857d2e4169ee7"),
		FWSS:     common.HexToAddress("0x0000000000000000000000000000000000000002"),
		Sender:   common.HexToAddress("0x0000000000000000000000000000000000000003"),
	}
	const retained = "devnet-proof/65e6e4dd873a343a8d16ddd703451ec9ad977e8ceebf811fcfda8b877a019a3b"
	if got := NewWorker(nil, nil, nil, nil, nil, cfg, nil, nil).ProofScope(); got != retained {
		t.Fatalf("proof scope = %s, want retained scope %s", got, retained)
	}
}

func TestPostgresProofActionHandoffSurvivesLeaseTakeover(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	first, next := NewStore(pools[0]), NewStore(pools[1])
	requests := txmanager.NewStore(pools[1], txmanager.Wakes{Proving: WakeProofOutcome})
	value, ok := uint256.FromBig(new(big.Int).Lsh(big.NewInt(9), 128))
	if !ok {
		t.Fatal("invalid fixture call value")
	}
	call := txmanager.Call{ChainID: 314159, Value: value, GasLimit: 110_000, Data: []byte{5, 6, 7, 8},
		Sender: "0x0000000000000000000000000000000000000001", Target: "0x0000000000000000000000000000000000000002"}
	if err := postgres.Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	const fwss = "0x0000000000000000000000000000000000000004"
	if err := pgx.BeginFunc(ctx, pools[0], func(tx pgx.Tx) error {
		if err := chainevidence.InstallDeployment(ctx, tx, chainevidence.Deployment{
			ChainID: call.ChainID, FWSS: common.HexToAddress(fwss), Verifier: common.HexToAddress(call.Target),
			FilecoinPay: common.HexToAddress("0x0000000000000000000000000000000000000003"),
		}); err != nil {
			return err
		}
		return chainevidence.EnsureBasis(ctx, tx, call.ChainID)
	}); err != nil {
		t.Fatal(err)
	}
	basis, err := requests.CurrentBasis(ctx, call.ChainID)
	if err != nil {
		t.Fatal(err)
	}
	const scope, dataset = "test-proof", uint64(72)
	if err := first.RegisterDataset(ctx, scope, call.ChainID, fwss, dataset); err != nil {
		t.Fatal(err)
	}
	const otherFWSS = "0x0000000000000000000000000000000000000005"
	if err := pgx.BeginFunc(ctx, pools[0], func(tx pgx.Tx) error {
		return chainevidence.InstallDeployment(ctx, tx, chainevidence.Deployment{
			ChainID: call.ChainID, FWSS: common.HexToAddress(otherFWSS), Verifier: common.HexToAddress(call.Target),
			FilecoinPay: common.HexToAddress("0x0000000000000000000000000000000000000003"),
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := first.RegisterDataset(ctx, "other-proof", call.ChainID, otherFWSS, dataset); err != nil {
		t.Fatal(err)
	}
	required, err := first.RequiredDeployments(ctx)
	if err != nil || len(required) != 2 || required[0] != (Deployment{ChainID: call.ChainID, FWSS: fwss, Scope: scope}) ||
		required[1] != (Deployment{ChainID: call.ChainID, FWSS: otherFWSS, Scope: "other-proof"}) {
		t.Fatalf("retained proof deployment scopes = %+v, %v", required, err)
	}
	otherClaim, err := next.Claim(ctx, "other-proof", time.Minute)
	if err != nil || otherClaim.Dataset != dataset {
		t.Fatalf("other deployment did not retain an independent dataset lease: %+v, %v", otherClaim, err)
	}
	original, err := first.Claim(ctx, scope, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pools[1].Exec(ctx, `UPDATE fulfillment_dataset_work SET lease_until = clock_timestamp() WHERE id = $1`, original.id); err != nil {
		t.Fatal(err)
	}
	takeover, err := next.Claim(ctx, scope, time.Minute)
	if err != nil || takeover.Dataset != dataset {
		t.Fatalf("takeover lost proof dataset %d: %+v, %v", dataset, takeover, err)
	}
	if err := first.EnqueueAction(ctx, original, requests, basis, "stale", []byte("old challenge"), true, call); !errors.Is(err, ErrLostLease) {
		t.Fatalf("stale action publish: %v", err)
	}
	if _, err := requests.ClaimDue(ctx, time.Minute); !errors.Is(err, txmanager.ErrNotFound) {
		t.Fatalf("expired dataset claim escaped to the transaction executor: %v", err)
	}
	if err := pgx.BeginFunc(ctx, pools[1], func(tx pgx.Tx) error { return chainevidence.AdvanceBasis(ctx, tx, call.ChainID) }); err != nil {
		t.Fatal(err)
	}
	if err := next.EnqueueAction(ctx, takeover, requests, basis, "old branch", []byte("old challenge"), true, call); !errors.Is(err, ErrDatasetChanged) {
		t.Fatalf("old-branch action publish: %v", err)
	}
	basis, err = requests.CurrentBasis(ctx, call.ChainID)
	if err != nil {
		t.Fatal(err)
	}
	if err := next.EnqueueAction(ctx, takeover, requests, basis, "current", []byte("new challenge"), true, call); err != nil {
		t.Fatal(err)
	}
	executionScopes, err := requests.RequiredScopes(ctx)
	if err != nil || len(executionScopes) != 1 || executionScopes[0] != (txmanager.ExecutionScope{
		ChainID: call.ChainID, FWSS: fwss, Sender: call.Sender, Target: call.Target,
	}) {
		t.Fatalf("retained proof execution scopes = %+v, %v", executionScopes, err)
	}
	claim, err := requests.ClaimDue(ctx, time.Minute)
	if err != nil || !bytes.Equal(claim.Call.Data, call.Data) || claim.Call.Value != call.Value {
		t.Fatalf("approved action did not retain the exact executable request: %+v, %v", claim, err)
	}
	var actionID pgtype.UUID
	if err := actionID.Scan(claim.ID); err != nil {
		t.Fatal(err)
	}
	var retainedScope string
	if err := pools[1].QueryRow(ctx, `SELECT caller_scope FROM tx_requests WHERE id = $1`, actionID).Scan(&retainedScope); err != nil {
		t.Fatal(err)
	}
	intent, err := first.GetAction(ctx, retainedScope, actionID)
	if err != nil || intent.Dataset != dataset || intent.Key != "current" || string(intent.Expected) != "new challenge" {
		t.Fatalf("request lacks its matching current proof intent: %+v, %v", intent, err)
	}

	// A later wake targets this registered work key without reopening the
	// action slot. A wake arriving during a claim survives its finish.
	wake := func() {
		t.Helper()
		if err := pgx.BeginFunc(ctx, pools[1], func(tx pgx.Tx) error { return WakeProofOutcome(ctx, tx, takeover.id, actionID) }); err != nil {
			t.Fatal(err)
		}
	}
	wake()
	active, err := first.Claim(ctx, scope, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	wake()
	if err := first.Finish(ctx, active, waitForWake); err != nil {
		t.Fatal(err)
	}
	woken, err := next.Claim(ctx, scope, time.Minute)
	if err != nil || woken.Dataset != dataset {
		t.Fatalf("wake accepted during the claim was lost: %+v, %v", woken, err)
	}
}

func TestPostgresProofCheckRetriesAbsentMembership(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 1)
	pool := pools[0]
	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	cfg := evm.Config{ChainID: 314159, FWSS: common.HexToAddress("0x4"),
		Verifier: common.HexToAddress("0x2"), Sender: common.HexToAddress("0x1")}
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := chainevidence.InstallDeployment(ctx, tx, chainevidence.Deployment{
			ChainID: cfg.ChainID, FWSS: cfg.FWSS, Verifier: cfg.Verifier, FilecoinPay: common.HexToAddress("0x3"),
		}); err != nil {
			return err
		}
		return chainevidence.EnsureBasis(ctx, tx, cfg.ChainID)
	}); err != nil {
		t.Fatal(err)
	}
	saved := NewStore(pool)
	requests := txmanager.NewStore(pool, txmanager.Wakes{Proving: WakeProofOutcome})
	stored := storage.New(pool)
	worker := NewWorker(saved, clientservice.NewStore(pool, requests, stored), nil, requests, nil, cfg, nil, nil)
	const dataset = 72
	if err := saved.RegisterDataset(ctx, worker.ProofScope(), cfg.ChainID, worker.fwss, dataset); err != nil {
		t.Fatal(err)
	}
	lease, err := saved.Claim(ctx, worker.ProofScope(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	basis, err := requests.CurrentBasis(ctx, cfg.ChainID)
	if err != nil {
		t.Fatal(err)
	}

	id := uintArg(dataset)
	state := expected{Version: 1, Kind: Activate, Dataset: dataset, NextChallenge: 28,
		Schedule: schedule{Period: 10, Window: 5, Count: 1}}
	data := pdp.PackNextProvingPeriod(id, uintArg(state.NextChallenge), nil)
	call := txmanager.Call{ChainID: cfg.ChainID, Sender: cfg.Sender.Hex(), Target: cfg.Verifier.Hex(), Data: data, GasLimit: 110_000}
	state.CallHash = callHash(call.Data, call.Value)
	action := &Action{state: state}
	payload, err := action.PersistedState()
	if err != nil {
		t.Fatal(err)
	}
	if err := saved.EnqueueAction(ctx, lease, requests, basis, action.Key().Hex(), payload, false, call); err != nil {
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

	// Exercise the real pinned preflight with a canonical activation call,
	// first when it is still sendable, then once its challenge is obsolete.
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
	for _, tc := range []struct {
		name string
		head hexutil.Uint64
		want error
	}{
		{"sendable action retries", 20, errProofMembershipUnavailable},
		{"obsolete action can stop", 28, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head := chainevidence.Block{Hash: common.BigToHash(uintArg(uint64(tc.head))), Number: &tc.head}
			server := rpc.NewServer()
			defer server.Stop()
			readRPC := &proofCheckRPC{transitionReadRPC{cfg.Sender, head.Hash, responses}, head}
			if err := server.RegisterName("eth", readRPC); err != nil {
				t.Fatal(err)
			}
			conn := rpc.DialInProc(server)
			defer conn.Close()
			worker.proving, err = NewAdapter(Config{Verifier: cfg.Verifier, FWSS: cfg.FWSS, Sender: cfg.Sender}, conn)
			if err != nil {
				t.Fatal(err)
			}
			valid, err := worker.CheckProof(ctx, actionID, claim.Call)
			if valid || !errors.Is(err, tc.want) {
				t.Fatalf("check without branch-applicable membership = %t, %v; want false, %v", valid, err, tc.want)
			}
		})
	}
}

type proofCheckRPC struct {
	transitionReadRPC
	head chainevidence.Block
}

func (s *proofCheckRPC) GetBlockByNumber(at string, full bool) (*chainevidence.Block, error) {
	if at != "latest" || full {
		return nil, errors.New("unexpected proof block selector")
	}
	return &s.head, nil
}
