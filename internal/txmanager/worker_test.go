package txmanager_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/telemetry"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

func TestPostgresWorkersClaimOnlyTheirFWSS(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	other := clientservice.Deployment{ChainID: deployment.ChainID, FWSS: "0x" + strings.Repeat("b", 40)}
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	installDeployment(t, ctx, pools[0], other.FWSS)
	work := newTxStore(pools[0])
	admissions := clientservice.NewStore(pools[0], work, storage.New(pools[0]))
	route := clientservice.ProviderRoute{ServiceURL: "http://curio/pdp", RetrievalURL: "http://curio/public", CreationURL: "http://curio/tus"}
	size := uint64(127)
	upload := must(admissions.CreateDeploymentUpload(ctx, other, "alice", "provider-A", route,
		clientservice.UploadConstraints{PieceCID: "bafkzcibcaac542av3szurbbscwuu3zjssvfwbpsvbjf6y3tukvlgl2nf5rha6pa",
			Size: &size, MaxSize: 1024, CreationDeadline: time.Now().Add(time.Hour)}))(t)
	input := acceptance([2]clientservice.Upload{upload, upload}, 81)
	input.AddNonce.FWSS = other.FWSS
	admission := must(admissions.Accept(ctx, input))(t)
	required := must(work.RequiredScopes(ctx))(t)
	if len(required) != 1 || required[0] != (txmanager.ExecutionScope{
		ChainID: other.ChainID, FWSS: other.FWSS, Sender: input.Call.Sender, Target: input.Call.Target,
	}) {
		t.Fatalf("retained execution scopes = %+v", required)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	obs, _, err := telemetry.New(ctx, logger, false)
	requireError(t, err, nil)
	chain := &takeoverChain{t: t, nonce: 42, want: []string{"sender nonce", "sign", "broadcast"},
		sign: func(nonce uint64, data []byte, value uint256.Int, gas uint64) evm.Signed {
			if nonce != 42 || !bytes.Equal(data, input.Call.Data) {
				t.Fatalf("signed the wrong deployment's call: nonce=%d data=%x", nonce, data)
			}
			return evm.Signed{Hash: common.HexToHash("0x01"), Raw: []byte{1}}
		},
		broadcast: func(context.Context, []byte) error { return nil },
	}
	cfg := evm.Config{ChainID: deployment.ChainID, Sender: common.HexToAddress(input.Call.Sender),
		Verifier: common.HexToAddress(input.Call.Target), FWSS: common.HexToAddress(deployment.FWSS)}
	wrong := txmanager.New(newTxStore(pools[1]), chain, cfg, obs, logger, nil)
	requireError(t, wrong.ReconcileOne(ctx, ctx), txmanager.ErrNotFound)
	cfg.FWSS = common.HexToAddress(other.FWSS)
	right := txmanager.New(work, chain, cfg, obs, logger, nil)
	requireError(t, right.ReconcileOne(ctx, ctx), nil)
	chain.requireDone()
	saved := must(admissions.GetAdmission(ctx, admission.ID))(t)
	if saved.State != clientservice.StateSubmitted {
		t.Fatalf("selected deployment's admission was not submitted: %s", saved.State)
	}

	// A second FWSS on the same chain shares the sender reservation, even
	// though a different worker owns each admission.
	firstInput := acceptance(scopedUploads(t, ctx, admissions), 81)
	first := must(admissions.Accept(ctx, firstInput))(t)
	firstClaim := must(work.ClaimDue(ctx, time.Minute))(t)
	if firstClaim.ID != first.ID {
		t.Fatalf("claimed admission %s, want %s", firstClaim.ID, first.ID)
	}
	_, err = work.ReserveNonce(ctx, firstClaim, 42)
	requireError(t, err, senderlane.ErrBusy)
	_, err = pools[0].Exec(ctx, `UPDATE tx_requests SET due_at = clock_timestamp() WHERE caller_operation_id = $1::text::uuid`, admission.ID)
	requireError(t, err, nil)
	secondClaim := must(work.ClaimDue(ctx, time.Minute))(t)
	requireError(t, work.RecordReceipt(ctx, secondClaim, txmanager.Receipt{
		TxHash: common.HexToHash("0x01").Hex(), BlockHash: common.HexToHash("0x02").Hex(), BlockNumber: 100,
		Success: true, DatasetID: new(uint64(21)), PieceIDs: []uint64{1, 2, 3},
	}, time.Hour), nil)
	if nonce := must(work.ReserveNonce(ctx, firstClaim, 42))(t); nonce != 43 {
		t.Fatalf("shared sender lane assigned nonce %d, want 43", nonce)
	}
}

func TestPostgresWorkerDiscoversAdmissionAfterAcceptorStops(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	acceptor := clientservice.NewStore(pools[0], newTxStore(pools[0]), storage.New(pools[0]))
	input := acceptance(scopedUploads(t, ctx, acceptor), 81)
	value, ok := uint256.FromBig(new(big.Int).Lsh(big.NewInt(1), 255))
	if !ok {
		t.Fatal("cannot construct a call value with its high bit set")
	}
	input.Call.Value = value
	admission := must(acceptor.Accept(ctx, input))(t)
	pools[0].Close()

	const nonce = uint64(42)
	signed := evm.Signed{Hash: common.HexToHash("0x" + strings.Repeat("e", 64)), Raw: []byte{0xfa, 0xce}}
	chain := &takeoverChain{
		t: t, want: []string{"sender nonce", "sign", "broadcast"}, nonce: nonce,
		sign: func(assigned uint64, data []byte, value uint256.Int, gas uint64) evm.Signed {
			if assigned != nonce || !bytes.Equal(data, input.Call.Data) || value != input.Call.Value || gas != input.Call.GasLimit {
				t.Fatalf("signed wrong call: nonce=%d calldata=%x value=%s gas=%d", assigned, data, value, gas)
			}
			return signed
		},
		broadcast: func(_ context.Context, raw []byte) error {
			if !bytes.Equal(raw, signed.Raw) {
				t.Fatalf("broadcast bytes = %x, want %x", raw, signed.Raw)
			}
			return nil
		},
	}
	scope := evm.Config{
		ChainID: deployment.ChainID, Sender: common.HexToAddress(input.Call.Sender), Verifier: common.HexToAddress(input.Call.Target), FWSS: common.HexToAddress(deployment.FWSS),
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	obs, _, err := telemetry.New(ctx, logger, false)
	requireError(t, err, nil)

	// No request, operation ID, or wake is handed to the fresh worker.
	work := newTxStore(pools[1])
	worker := txmanager.New(work, chain, scope, obs, logger, nil)
	requireError(t, worker.ReconcileOne(ctx, ctx), nil)
	chain.requireDone()

	reader := clientservice.NewStore(pools[1], work, storage.New(pools[1]))
	saved := must(reader.GetAdmission(ctx, admission.ID))(t)
	if saved.State != clientservice.StateSubmitted || saved.Signed == nil || saved.Signed.Hash != signed.Hash.Hex() {
		t.Fatalf("original admission %s did not publish the submitted hash %s: state=%s signed=%+v",
			admission.ID, signed.Hash, saved.State, saved.Signed)
	}
}

func TestPostgresWorkerTakesOverAfterLostBroadcastResponse(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	workOne, workTwo := newTxStore(pools[0]), newTxStore(pools[1])
	one, two := clientservice.NewStore(pools[0], workOne, storage.New(pools[0])), clientservice.NewStore(pools[1], workTwo, storage.New(pools[1]))
	input := acceptance(scopedUploads(t, ctx, one), 81)
	input.Call.Value = uint256.FromUint64(7)
	admission := must(one.Accept(ctx, input))(t)
	scope := evm.Config{
		ChainID: deployment.ChainID, Sender: common.HexToAddress(input.Call.Sender), Verifier: common.HexToAddress(input.Call.Target), FWSS: common.HexToAddress(deployment.FWSS),
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	obs, _, err := telemetry.New(ctx, logger, false)
	requireError(t, err, nil)

	const nonce = uint64(42)
	signed := evm.Signed{Hash: common.HexToHash("0x" + strings.Repeat("e", 64)), Raw: []byte{0xfa, 0xce}}
	inclusion := evm.Inclusion{
		BlockHash: common.HexToHash("0x" + strings.Repeat("1", 64)), BlockNumber: 100,
		Success: true, DataSetID: new(uint64(21)), PieceIDs: []uint64{502, 500, 501},
		Raw: []byte("attributed receipt"),
	}

	assertSaved := func(ctx context.Context) int64 {
		t.Helper()
		saved := must(two.GetAdmission(ctx, admission.ID))(t)
		if saved.State != clientservice.StateSigned || saved.Receipt != nil || saved.Signed == nil ||
			saved.Signed.Hash != signed.Hash.Hex() || !bytes.Equal(saved.Signed.Raw, signed.Raw) {
			t.Fatalf("admission %s not durably signed and unresolved: state=%s signed=%+v receipt=%+v", admission.ID, saved.State, saved.Signed, saved.Receipt)
		}
		var assigned uint64
		var generation int64
		requireError(t, pools[1].QueryRow(ctx, `SELECT sender_nonce, generation FROM tx_requests WHERE caller_operation_id = $1::text::uuid`, admission.ID).
			Scan(&assigned, &generation), nil)
		if assigned != nonce {
			t.Fatalf("admission %s persisted sender nonce %d, want %d", admission.ID, assigned, nonce)
		}
		return generation
	}
	assertCall := func(stage string, data []byte, value uint256.Int) {
		t.Helper()
		if !bytes.Equal(data, input.Call.Data) || value != input.Call.Value {
			t.Fatalf("%s call: calldata=%x value=%v, want calldata=%x value=%s", stage, data, value, input.Call.Data, input.Call.Value)
		}
	}

	drainA, stopA := context.WithCancel(ctx)
	defer stopA()
	var mined *evm.Inclusion
	var generationA int64
	chain := &takeoverChain{
		t: t, want: []string{"sender nonce", "sign", "broadcast"}, nonce: nonce,
		sign: func(assigned uint64, data []byte, value uint256.Int, gas uint64) evm.Signed {
			assertCall("sign", data, value)
			if assigned != nonce || gas != input.Call.GasLimit {
				t.Fatalf("sign nonce=%d gas=%d, want nonce=%d gas=%d", assigned, gas, nonce, input.Call.GasLimit)
			}
			return signed
		},
		broadcast: func(ctx context.Context, raw []byte) error {
			generationA = assertSaved(ctx)
			if !bytes.Equal(raw, signed.Raw) {
				t.Fatalf("broadcast bytes = %x, want %x", raw, signed.Raw)
			}
			mined = &inclusion
			stopA() // The chain accepted the bytes, but A cannot reschedule the claim.
			return errors.New("broadcast response lost")
		},
		receipt: func(ctx context.Context, hash common.Hash, data []byte, value uint256.Int) *evm.Inclusion {
			assertCall("takeover receipt", data, value)
			if hash != signed.Hash || mined == nil {
				t.Fatalf("takeover receipt lookup for %s (chain recorded inclusion=%t), want %s", hash, mined != nil, signed.Hash)
			}
			if generationB := assertSaved(ctx); generationB <= generationA {
				t.Fatalf("takeover generation = %d, want newer than %d", generationB, generationA)
			}
			return mined
		},
	}

	a := txmanager.New(workOne, chain, scope, obs, logger, nil)
	b := txmanager.New(workTwo, chain, scope, obs, logger, nil)
	if err := a.ReconcileOne(ctx, drainA); err != nil {
		t.Fatalf("worker A reconcile: %v", err)
	}
	chain.requireDone()

	expired := must(pools[0].Exec(ctx, `UPDATE tx_requests SET lease_until = clock_timestamp() - interval '1 second'
		WHERE caller_operation_id = $1::text::uuid AND generation = $2 AND lease_until IS NOT NULL`, admission.ID, generationA))(t)
	if expired.RowsAffected() != 1 {
		t.Fatalf("worker A did not leave its lease on admission %s (generation %d)", admission.ID, generationA)
	}

	chain.want = []string{"receipt"}
	if err := b.ReconcileOne(ctx, ctx); err != nil {
		t.Fatalf("worker B reconcile: %v", err)
	}
	chain.requireDone()

	status := must(one.DeploymentStatusByHash(ctx, deployment, signed.Hash.Hex()))(t)
	wantIDs := []uint64{502, 500, 501}
	if status.Hash != signed.Hash.Hex() || status.Success == nil || !*status.Success ||
		status.DatasetID == nil || *status.DatasetID != *input.DatasetID || !slices.Equal(status.PieceIDs, wantIDs) {
		t.Fatalf("status after takeover = %+v, want successful transaction %s for dataset %d with ordered pieces %v", status, signed.Hash, *input.DatasetID, wantIDs)
	}
}

func TestPostgresWorkerRecoversOrphanedReceipt(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	initialWork := newTxStore(pools[0])
	reader := clientservice.NewStore(pools[0], initialWork, storage.New(pools[0]))
	input := acceptance(scopedUploads(t, ctx, reader), 81)
	admission := must(reader.Accept(ctx, input))(t)
	scope := evm.Config{
		ChainID: deployment.ChainID, Sender: common.HexToAddress(input.Call.Sender), Verifier: common.HexToAddress(input.Call.Target), FWSS: common.HexToAddress(deployment.FWSS),
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	obs, _, err := telemetry.New(ctx, logger, false)
	requireError(t, err, nil)

	const nonce = uint64(42)
	signed := evm.Signed{Hash: common.HexToHash("0x" + strings.Repeat("e", 64)), Raw: []byte{0xfa, 0xce}}
	orphan := evm.Inclusion{
		BlockHash: common.HexToHash("0x" + strings.Repeat("1", 64)), BlockNumber: 100,
		Success: true, DataSetID: new(uint64(21)), PieceIDs: []uint64{502, 500, 501},
		Raw: []byte("orphaned inclusion"),
	}
	reincluded := evm.Inclusion{
		BlockHash: common.HexToHash("0x" + strings.Repeat("2", 64)), BlockNumber: 101,
		Success: true, DataSetID: new(uint64(21)), PieceIDs: []uint64{602, 600, 601},
		Raw: []byte("canonical inclusion"),
	}
	var mined *evm.Inclusion
	chain := &takeoverChain{
		t: t, nonce: nonce,
		sign: func(assigned uint64, _ []byte, _ uint256.Int, _ uint64) evm.Signed {
			if assigned != nonce {
				t.Fatalf("signing nonce = %d, want %d", assigned, nonce)
			}
			return signed
		},
		broadcast: func(_ context.Context, raw []byte) error {
			if !bytes.Equal(raw, signed.Raw) {
				t.Fatalf("broadcast bytes = %x, want %x", raw, signed.Raw)
			}
			return nil
		},
		receipt: func(_ context.Context, hash common.Hash, _ []byte, _ uint256.Int) *evm.Inclusion {
			if hash != signed.Hash {
				t.Fatalf("receipt lookup hash = %s, want %s", hash, signed.Hash)
			}
			return mined
		},
		canonical: func(number uint64, hash common.Hash) bool {
			want := &orphan
			if mined != nil {
				want = mined
			}
			if number != want.BlockNumber || hash != want.BlockHash {
				t.Fatalf("canonical check for block %d (%s), want %d (%s)", number, hash, want.BlockNumber, want.BlockHash)
			}
			return mined != nil
		},
	}
	initial := txmanager.New(initialWork, chain, scope, obs, logger, nil)
	recovery := txmanager.New(newTxStore(pools[1]), chain, scope, obs, logger, nil)
	reconcile := func(worker *txmanager.Worker, calls ...string) {
		t.Helper()
		chain.want = calls
		requireError(t, worker.ReconcileOne(ctx, ctx), nil)
		chain.requireDone()
	}
	makeDue := func() {
		t.Helper()
		// Advance the persisted schedule without waiting for the worker's timers.
		updated := must(pools[0].Exec(ctx, `UPDATE tx_requests SET due_at = clock_timestamp() - interval '1 second'
			WHERE caller_operation_id = $1::text::uuid`, admission.ID))(t)
		if updated.RowsAffected() != 1 {
			t.Fatalf("could not advance schedule for admission %s", admission.ID)
		}
	}
	assertCurrent := func(want *evm.Inclusion, ids []uint64) {
		t.Helper()
		saved := must(reader.GetAdmission(ctx, admission.ID))(t)
		status := must(reader.DeploymentStatusByHash(ctx, deployment, signed.Hash.Hex()))(t)
		var assignedNonce uint64
		requireError(t, pools[0].QueryRow(ctx, `SELECT sender_nonce FROM tx_requests WHERE caller_operation_id = $1::text::uuid`, admission.ID).
			Scan(&assignedNonce), nil)
		if saved.Signed == nil || saved.Signed.Hash != signed.Hash.Hex() || !bytes.Equal(saved.Signed.Raw, signed.Raw) ||
			assignedNonce != nonce || status.Hash != signed.Hash.Hex() {
			t.Fatalf("transaction identity changed: signed=%+v nonce=%d status=%+v", saved.Signed, assignedNonce, status)
		}
		if want == nil {
			if saved.State != clientservice.StateSubmitted || saved.Receipt != nil || status.Success != nil ||
				status.DatasetID == nil || *status.DatasetID != *input.DatasetID || len(status.PieceIDs) != 0 {
				t.Fatalf("orphaned outcome still current: state=%s receipt=%+v status=%+v", saved.State, saved.Receipt, status)
			}
			return
		}
		if saved.State != clientservice.StateConfirmed || saved.Receipt == nil ||
			saved.Receipt.BlockHash != want.BlockHash.Hex() || saved.Receipt.BlockNumber != want.BlockNumber ||
			!bytes.Equal(saved.Receipt.Raw, want.Raw) || status.Success == nil || !*status.Success ||
			status.DatasetID == nil || *status.DatasetID != *input.DatasetID || !slices.Equal(status.PieceIDs, ids) {
			t.Fatalf("inclusion at block %d not published: state=%s receipt=%+v status=%+v",
				want.BlockNumber, saved.State, saved.Receipt, status)
		}
	}

	reconcile(initial, "sender nonce", "sign", "broadcast")
	mined = &orphan
	makeDue()
	reconcile(initial, "receipt")
	assertCurrent(&orphan, []uint64{502, 500, 501})

	mined = nil
	makeDue()
	reconcile(recovery, "canonical")
	assertCurrent(nil, nil)
	// Clearing the receipt makes the saved transaction immediately due.
	reconcile(recovery, "receipt", "broadcast")
	assertCurrent(nil, nil)

	mined = &reincluded
	makeDue()
	reconcile(recovery, "receipt")
	assertCurrent(&reincluded, []uint64{602, 600, 601})
	makeDue()
	reconcile(recovery, "canonical")
	assertCurrent(&reincluded, []uint64{602, 600, 601})
}

type takeoverChain struct {
	t         *testing.T
	want      []string
	nonce     uint64
	canonical func(uint64, common.Hash) bool
	sign      func(uint64, []byte, uint256.Int, uint64) evm.Signed
	broadcast func(context.Context, []byte) error
	receipt   func(context.Context, common.Hash, []byte, uint256.Int) *evm.Inclusion
}

func (c *takeoverChain) step(name string) {
	c.t.Helper()
	if len(c.want) == 0 || c.want[0] != name {
		c.t.Fatalf("unexpected chain call %q; remaining calls: %v", name, c.want)
	}
	c.want = c.want[1:]
}

func (c *takeoverChain) requireDone() {
	c.t.Helper()
	if len(c.want) != 0 {
		c.t.Fatalf("worker omitted chain calls: %v", c.want)
	}
}

func (c *takeoverChain) Canonical(_ context.Context, number uint64, hash common.Hash) (bool, error) {
	c.step("canonical")
	return c.canonical(number, hash), nil
}

func (c *takeoverChain) SenderNonce(context.Context) (uint64, error) {
	c.step("sender nonce")
	return c.nonce, nil
}

func (c *takeoverChain) Sign(_ context.Context, nonce uint64, data []byte, value uint256.Int, gas uint64) (evm.Signed, error) {
	c.step("sign")
	return c.sign(nonce, data, value, gas), nil
}

func (c *takeoverChain) SignReplacement(context.Context, []byte, []byte, uint64) (evm.Signed, error) {
	c.t.Fatal("unexpected replacement signing")
	return evm.Signed{}, nil
}

func (c *takeoverChain) Broadcast(ctx context.Context, raw []byte) error {
	c.step("broadcast")
	return c.broadcast(ctx, raw)
}

func (c *takeoverChain) Receipt(ctx context.Context, hash common.Hash, data []byte, value uint256.Int) (*evm.Inclusion, error) {
	c.step("receipt")
	return c.receipt(ctx, hash, data, value), nil
}
