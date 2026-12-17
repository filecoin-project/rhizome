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
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/telemetry"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestPostgresWorkersClaimOnlyTheirFWSS(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	work := newTxStore(pools[0])
	admissions := admissionsForTest(pools[0], work)
	input := acceptance(scopedUploads(t, ctx, admissions), 81)
	admission := must(admissions.Accept(ctx, input))(t)
	required := must(work.RequiredScopes(ctx))(t)
	if len(required) != 1 || required[0] != (txmanager.ExecutionScope{
		ChainID: deployment.ChainID, FWSS: deployment.FWSS, Sender: input.Call.Sender, Target: input.Call.Target,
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
		Verifier: common.HexToAddress(input.Call.Target), FWSS: common.HexToAddress("0x" + strings.Repeat("b", 40))}
	wrong := txmanager.New(newTxStore(pools[1]), chain, cfg, obs, logger, nil)
	requireError(t, wrong.ReconcileOne(ctx, ctx), txmanager.ErrNotFound)
	cfg.FWSS = common.HexToAddress(deployment.FWSS)
	right := txmanager.New(work, chain, cfg, obs, logger, nil)
	requireError(t, right.ReconcileOne(ctx, ctx), nil)
	chain.requireDone()
	saved := must(admissions.GetAdmission(ctx, admission.ID))(t)
	if saved.Signed == nil {
		t.Fatal("selected deployment's admission was not signed")
	}

	// Another admission on the same chain shares the sender reservation.
	firstInput := acceptance(scopedUploads(t, ctx, admissions), 82)
	first := must(admissions.Accept(ctx, firstInput))(t)
	firstClaim := must(work.ClaimDue(ctx, time.Minute))(t)
	if firstClaim.ID != first.ID {
		t.Fatalf("claimed admission %s, want %s", firstClaim.ID, first.ID)
	}
	_, err = work.ReserveNonce(ctx, firstClaim, 42)
	requireError(t, err, senderlane.ErrBusy)
	_, err = pools[0].Exec(ctx, `UPDATE tx_requests SET due_at = clock_timestamp() WHERE id = $1::text::uuid`, admission.ID)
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
	acceptor := admissionsForTest(pools[0], newTxStore(pools[0]))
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

	reader := admissionsForTest(pools[1], work)
	saved := must(reader.GetAdmission(ctx, admission.ID))(t)
	if saved.Signed == nil || saved.Signed.Hash != signed.Hash.Hex() {
		t.Fatalf("original admission %s did not publish hash %s: signed=%+v", admission.ID, signed.Hash, saved.Signed)
	}
}

func TestPostgresWorkerTakesOverAfterLostBroadcastResponse(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	workOne, workTwo := newTxStore(pools[0]), newTxStore(pools[1])
	one, two := admissionsForTest(pools[0], workOne), admissionsForTest(pools[1], workTwo)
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
		Success: true, DataSetID: new(uint64(21)), PieceIDs: []uint64{500, 501, 502},
		Raw: []byte("attributed receipt"),
	}

	assertSaved := func(ctx context.Context) int64 {
		t.Helper()
		saved := must(two.GetAdmission(ctx, admission.ID))(t)
		if saved.Receipt != nil || saved.Signed == nil ||
			saved.Signed.Hash != signed.Hash.Hex() || !bytes.Equal(saved.Signed.Raw, signed.Raw) {
			t.Fatalf("admission %s not durably signed and unresolved: signed=%+v receipt=%+v", admission.ID, saved.Signed, saved.Receipt)
		}
		var assigned uint64
		var generation int64
		requireError(t, pools[1].QueryRow(ctx, `SELECT sender_nonce, generation FROM tx_requests WHERE id = $1::text::uuid`, admission.ID).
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

	expire := func() {
		t.Helper()
		expired := must(pools[1].Exec(ctx, `UPDATE tx_requests SET lease_until = clock_timestamp() - interval '1 second'
			WHERE id = $1::text::uuid AND lease_until IS NOT NULL`, admission.ID))(t)
		if expired.RowsAffected() != 1 {
			t.Fatalf("worker did not leave its lease on admission %s", admission.ID)
		}
	}
	chain := &takeoverChain{t: t, nonce: nonce}
	a := txmanager.New(workOne, chain, scope, obs, logger, nil)
	b := txmanager.New(workTwo, chain, scope, obs, logger, nil)
	pass := func(worker *txmanager.Worker, drain context.Context, calls ...string) {
		t.Helper()
		chain.want = calls
		requireError(t, worker.ReconcileOne(ctx, drain), nil)
		chain.requireDone()
	}

	// B takes over the live reservation while A is still signing. A's
	// signature must neither acquire the response alias nor reach the wire.
	var takeover txmanager.Claim
	chain.sign = func(assigned uint64, _ []byte, _ uint256.Int, _ uint64) evm.Signed {
		if assigned != nonce {
			t.Fatalf("initial signer used nonce %d, want %d", assigned, nonce)
		}
		expire()
		takeover = must(workTwo.ClaimDue(ctx, time.Minute))(t)
		return evm.Signed{Hash: common.HexToHash("0xdead"), Raw: []byte{0xde, 0xad}}
	}
	pass(a, ctx, "sender nonce", "sign")
	if takeover.ID != admission.ID || takeover.SenderNonce == nil || *takeover.SenderNonce != nonce ||
		takeover.Signed != nil || must(two.FirstHash(ctx, admission.ID))(t) != "" {
		t.Fatalf("stale signer changed the reservation or published an attempt: %+v", takeover)
	}
	requireError(t, workTwo.Retry(ctx, takeover, 0), nil)

	// A fresh worker signs without observing another nonce. Stop at the
	// transport boundary: the attempt is committed, but no RPC was delivered.
	chain.sign = func(assigned uint64, data []byte, value uint256.Int, gas uint64) evm.Signed {
		assertCall("sign", data, value)
		if assigned != nonce || gas != input.Call.GasLimit {
			t.Fatalf("sign nonce=%d gas=%d, want nonce=%d gas=%d", assigned, gas, nonce, input.Call.GasLimit)
		}
		return signed
	}
	var generation int64
	beforeRPC, stop := context.WithCancel(ctx)
	defer stop()
	chain.broadcast = func(sendCtx context.Context, raw []byte) error {
		generation = assertSaved(sendCtx)
		if !bytes.Equal(raw, signed.Raw) {
			t.Fatalf("first attempt = %x, want %x", raw, signed.Raw)
		}
		stop()
		return sendCtx.Err()
	}
	pass(a, beforeRPC, "sign", "broadcast")
	expire()

	// A receipt miss cannot authorize a resend after another owner takes over.
	chain.receipt = func(_ context.Context, hash common.Hash, _ []byte, _ uint256.Int) *evm.Inclusion {
		if hash != signed.Hash {
			t.Fatalf("receipt lookup for %s, want %s", hash, signed.Hash)
		}
		expire()
		takeover = must(workTwo.ClaimDue(ctx, time.Minute))(t)
		return nil
	}
	pass(a, ctx, "receipt")
	requireError(t, workTwo.Retry(ctx, takeover, 0), nil)

	var mined *evm.Inclusion
	chain.receipt = func(ctx context.Context, hash common.Hash, data []byte, value uint256.Int) *evm.Inclusion {
		assertCall("takeover receipt", data, value)
		if hash != signed.Hash {
			t.Fatalf("takeover receipt lookup for %s, want %s", hash, signed.Hash)
		}
		next := assertSaved(ctx)
		if next <= generation {
			t.Fatalf("takeover generation = %d, want newer than %d", next, generation)
		}
		generation = next
		return mined
	}
	drain, loseResponse := context.WithCancel(ctx)
	defer loseResponse()
	chain.broadcast = func(_ context.Context, raw []byte) error {
		if !bytes.Equal(raw, signed.Raw) {
			t.Fatalf("rebroadcast bytes = %x, want %x", raw, signed.Raw)
		}
		mined = &inclusion
		loseResponse()
		return errors.New("broadcast response lost")
	}
	pass(b, drain, "receipt", "broadcast")
	expire()
	pass(a, ctx, "receipt")

	status := must(one.DeploymentStatusByHash(ctx, deployment, signed.Hash.Hex()))(t)
	wantIDs := inclusion.PieceIDs
	if status.Hash != signed.Hash.Hex() || status.Success == nil || !*status.Success ||
		status.DatasetID == nil || *status.DatasetID != *inclusion.DataSetID || !slices.Equal(status.PieceIDs, wantIDs) {
		t.Fatalf("status after takeover = %+v, want successful transaction %s for dataset %d with ordered pieces %v", status, signed.Hash, *inclusion.DataSetID, wantIDs)
	}
}

func TestPostgresWorkerRecoversOrphanedReceipt(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	initialWork := newTxStore(pools[0])
	reader := admissionsForTest(pools[0], initialWork)
	uploads := scopedUploads(t, ctx, reader)
	input := acceptance(uploads, 81)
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
		Success: true, DataSetID: new(uint64(21)), PieceIDs: []uint64{500, 501, 502},
		Raw: []byte("orphaned inclusion"),
	}
	reincluded := evm.Inclusion{
		BlockHash: common.HexToHash("0x" + strings.Repeat("2", 64)), BlockNumber: 101,
		Success: true, DataSetID: new(uint64(21)), PieceIDs: []uint64{600, 601, 602},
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
			WHERE id = $1::text::uuid`, admission.ID))(t)
		if updated.RowsAffected() != 1 {
			t.Fatalf("could not advance schedule for admission %s", admission.ID)
		}
	}
	assertCurrent := func(want *evm.Inclusion, ids []uint64) {
		t.Helper()
		saved := must(reader.GetAdmission(ctx, admission.ID))(t)
		status := must(reader.DeploymentStatusByHash(ctx, deployment, signed.Hash.Hex()))(t)
		var assignedNonce uint64
		requireError(t, pools[0].QueryRow(ctx, `SELECT sender_nonce FROM tx_requests WHERE id = $1::text::uuid`, admission.ID).
			Scan(&assignedNonce), nil)
		if saved.Signed == nil || saved.Signed.Hash != signed.Hash.Hex() || !bytes.Equal(saved.Signed.Raw, signed.Raw) ||
			assignedNonce != nonce || status.Hash != signed.Hash.Hex() {
			t.Fatalf("transaction identity changed: signed=%+v nonce=%d status=%+v", saved.Signed, assignedNonce, status)
		}
		if want == nil {
			if saved.Receipt != nil || status.Success != nil ||
				status.DatasetID != nil || len(status.PieceIDs) != 0 {
				t.Fatalf("orphaned outcome still current: receipt=%+v status=%+v", saved.Receipt, status)
			}
			return
		}
		if saved.Receipt == nil || !saved.Receipt.Success ||
			saved.Receipt.BlockHash != want.BlockHash.Hex() || saved.Receipt.BlockNumber != want.BlockNumber ||
			status.Success == nil || !*status.Success ||
			status.DatasetID == nil || *status.DatasetID != *want.DataSetID || !slices.Equal(status.PieceIDs, ids) {
			t.Fatalf("inclusion at block %d not published: receipt=%+v status=%+v", want.BlockNumber, saved.Receipt, status)
		}
	}

	reconcile(initial, "sender nonce", "sign", "broadcast")
	mined = &orphan
	makeDue()
	reconcile(initial, "receipt")
	assertCurrent(&orphan, orphan.PieceIDs)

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
	assertCurrent(&reincluded, reincluded.PieceIDs)
	makeDue()
	reconcile(recovery, "canonical")
	assertCurrent(&reincluded, reincluded.PieceIDs)

	// Finality changes only the recheck schedule, never the published
	// outcome, original hash, or reserved nonce.
	chain.finalizedBlock = reincluded.BlockHash
	makeDue()
	reconcile(recovery, "canonical")
	requireError(t, recovery.ReconcileOne(ctx, ctx), txmanager.ErrNotFound)

	// A later provisional receipt on the same sender forks away after the
	// first receipt finalized. It must not reopen that settled prefix.
	later := must(reader.Accept(ctx, acceptance(uploads, 82)))(t)
	next := must(initialWork.ClaimDue(ctx, time.Hour))(t)
	if assigned := must(initialWork.ReserveNonce(ctx, next, nonce))(t); next.ID != later.ID || assigned != nonce+1 {
		t.Fatalf("unexpected next request or nonce: %s, %d", next.ID, assigned)
	}
	laterSigned := txmanager.SignedTx{Hash: common.HexToHash("0x82").Hex(), Raw: []byte{0xab}}
	next = issueReserved(t, ctx, pools[0], initialWork, next, nonce+1, laterSigned)
	laterBlock := common.HexToHash("0x102")
	requireError(t, initialWork.RecordReceipt(ctx, next, txmanager.Receipt{TxHash: laterSigned.Hash,
		BlockHash: laterBlock.Hex(), BlockNumber: 102}, 0), nil)
	chain.canonical = func(number uint64, hash common.Hash) bool {
		if number != 102 || hash != laterBlock {
			t.Fatalf("fork rechecked block %d (%s), want only provisional block 102 (%s)", number, hash, laterBlock)
		}
		return false
	}
	reconcile(recovery, "canonical")
	assertCurrent(&reincluded, reincluded.PieceIDs)

	incarnation := must(reader.CurrentDataset(ctx, deployment.ChainID, admission.DatasetRef))(t)
	if incarnation.CreationHash != reincluded.BlockHash.Hex() || incarnation.CreationTx != signed.Hash.Hex() {
		t.Fatalf("finalized creation changed across the fork: %+v", incarnation)
	}
	var requestID pgtype.UUID
	requireError(t, requestID.Scan(admission.ID), nil)
	chain.want = []string{"ancestor"}
	creation := must(initialWork.ResolveCreation(ctx, requestID, evm.View{
		BlockNumber: reincluded.BlockNumber, BlockHash: reincluded.BlockHash,
	}, chain))(t)
	chain.requireDone()
	if creation == nil || creation.BlockHash != reincluded.BlockHash {
		t.Fatalf("finalized tracked creation was not applicable: %+v", creation)
	}
	chain.receipt = func(_ context.Context, hash common.Hash, _ []byte, _ uint256.Int) *evm.Inclusion {
		if hash.Hex() != laterSigned.Hash {
			t.Fatalf("fork looked up %s, want only later original hash %s", hash, laterSigned.Hash)
		}
		return nil
	}
	chain.broadcast = func(_ context.Context, raw []byte) error {
		if !bytes.Equal(raw, laterSigned.Raw) {
			t.Fatalf("fork changed the later request's original bytes: %x", raw)
		}
		return nil
	}
	reconcile(recovery, "receipt", "broadcast")
}

type takeoverChain struct {
	t                    *testing.T
	want                 []string
	nonce                uint64
	canonical            func(uint64, common.Hash) bool
	finalizedBlock       common.Hash
	sign                 func(uint64, []byte, uint256.Int, uint64) evm.Signed
	broadcast            func(context.Context, []byte) error
	receipt              func(context.Context, common.Hash, []byte, uint256.Int) *evm.Inclusion
	checkAppend          func(evm.AppendBinding) bool
	checkAppendInclusion func(evm.AppendBinding, *evm.Inclusion) bool
	appendCancellation   func(uint64) uint64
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

func (c *takeoverChain) RecheckReceiptBlock(_ context.Context, number uint64, hash common.Hash) (bool, bool, error) {
	c.step("canonical")
	canonical := c.canonical(number, hash)
	return canonical, canonical && hash == c.finalizedBlock, nil
}

func (c *takeoverChain) IsAncestor(_ context.Context, view, ancestor evm.View) (bool, error) {
	c.step("ancestor")
	return view == ancestor, nil
}

func (c *takeoverChain) SenderNonce(context.Context) (uint64, error) {
	c.step("sender nonce")
	return c.nonce, nil
}

func (c *takeoverChain) Sign(_ context.Context, nonce uint64, data []byte, value uint256.Int, gas uint64) (evm.Signed, error) {
	c.step("sign")
	return c.sign(nonce, data, value, gas), nil
}

func (c *takeoverChain) SignReplacement(context.Context, evm.Signed, []byte, uint64) (evm.Signed, error) {
	c.t.Fatal("unexpected replacement signing")
	return evm.Signed{}, nil
}

func (c *takeoverChain) Broadcast(ctx context.Context, attempt evm.Signed) error {
	c.step("broadcast")
	return c.broadcast(ctx, attempt.Raw)
}

func (c *takeoverChain) Receipt(ctx context.Context, hash common.Hash, data []byte, value uint256.Int) (*evm.Inclusion, error) {
	c.step("receipt")
	return c.receipt(ctx, hash, data, value), nil
}

func (c *takeoverChain) CheckAppend(_ context.Context, pin evm.AppendBinding) (bool, error) {
	if c.checkAppend == nil {
		return true, nil
	}
	c.step("append route")
	return c.checkAppend(pin), nil
}

func (c *takeoverChain) CheckAppendInclusion(_ context.Context, pin evm.AppendBinding, included *evm.Inclusion) (bool, error) {
	if c.checkAppendInclusion == nil {
		return true, nil
	}
	c.step("append inclusion")
	return c.checkAppendInclusion(pin, included), nil
}

func (c *takeoverChain) AppendCancellation(_ context.Context, dataset uint64) (uint64, error) {
	c.step("append cancellation")
	return c.appendCancellation(dataset), nil
}

func TestPostgresAppendDoesNotIssueOrCorrelateAgainstAnotherCreation(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	pool := pools[0]
	requireError(t, postgres.Migrate(ctx, pool), nil)
	installDeployment(t, ctx, pool, deployment.FWSS)
	transactions := newTxStore(pool)
	admissions := admissionsForTest(pool, transactions)
	uploads := scopedUploads(t, ctx, admissions)
	target := seedAppendTarget(t, ctx, pool, admissions, transactions, uploads, 21)
	input := target.acceptance(uploads, 81)
	saved := must(admissions.Accept(ctx, input))(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	obs, _, err := telemetry.New(ctx, logger, false)
	requireError(t, err, nil)
	cfg := evm.Config{ChainID: deployment.ChainID, FWSS: common.HexToAddress(deployment.FWSS),
		Sender: common.HexToAddress(input.Call.Sender), Verifier: common.HexToAddress(input.Call.Target)}
	signed := evm.Signed{Hash: common.HexToHash("0x0123"), Raw: []byte{1, 2}}
	originalIsCurrent := true
	checkPin := func(pin evm.AppendBinding) {
		t.Helper()
		if pin.DatasetID != *input.DatasetID || pin.ClientDatasetID != input.ClientDatasetID ||
			pin.Creation != input.AppendCreation.Block ||
			pin.Payer != common.HexToAddress(input.AddNonce.Payer) || pin.Payee != common.HexToAddress(input.Payee) {
			t.Fatalf("worker retargeted the accepted append: %+v", pin)
		}
	}
	chain := &takeoverChain{t: t, nonce: 42,
		sign: func(uint64, []byte, uint256.Int, uint64) evm.Signed { return signed },
		checkAppend: func(pin evm.AppendBinding) bool {
			checkPin(pin)
			return originalIsCurrent
		},
		broadcast: func(_ context.Context, raw []byte) error {
			if !bytes.Equal(raw, signed.Raw) {
				t.Fatalf("worker replaced the accepted signed bytes: %x", raw)
			}
			return nil
		},
		receipt: func(_ context.Context, hash common.Hash, _ []byte, _ uint256.Int) *evm.Inclusion {
			if hash != signed.Hash {
				t.Fatalf("worker did not poll original signed hash: %s", hash)
			}
			return &evm.Inclusion{BlockNumber: 9, BlockHash: common.HexToHash("0x0999"),
				Success: true, DataSetID: input.DatasetID, PieceIDs: []uint64{7, 8, 9}, Raw: []byte("receipt from replacement branch")}
		},
		checkAppendInclusion: func(pin evm.AppendBinding, _ *evm.Inclusion) bool {
			checkPin(pin)
			return false
		},
	}
	worker := txmanager.New(newTxStore(pools[1]), chain, cfg, obs, logger, nil)
	reconcile := func(want ...string) {
		t.Helper()
		chain.want = want
		_, err := pool.Exec(ctx, `UPDATE tx_requests SET due_at = clock_timestamp() WHERE id = $1::text::uuid`, saved.ID)
		requireError(t, err, nil)
		requireError(t, worker.ReconcileOne(ctx, ctx), nil)
		chain.requireDone()
	}
	reconcile("append route", "sender nonce", "sign", "append route", "broadcast")
	if got := must(admissions.FirstHash(ctx, saved.ID))(t); got != signed.Hash.Hex() {
		t.Fatalf("guard discarded the SDK hash: %s", got)
	}
	originalIsCurrent = false

	// The receipt can be a real canonical transaction after the old
	// incarnation is replaced, but it does not satisfy this admission.
	reconcile("receipt", "append inclusion")
	status := must(admissions.DeploymentStatusByHash(ctx, deployment, signed.Hash.Hex()))(t)
	if status.Success == nil || *status.Success || len(status.PieceIDs) != 0 {
		t.Fatalf("reused verifier ID incorrectly produced accepted memberships: %+v", status)
	}
	if status.Create || status.DatasetID == nil || *status.DatasetID != *input.DatasetID || status.PieceCount != len(input.Entries) {
		t.Fatalf("failed append lost its accepted target or ordered entry count: %+v", status)
	}
}

func TestPostgresObsoleteAppendReleasesOrResolvesItsSenderNonce(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	pool := pools[0]
	requireError(t, postgres.Migrate(ctx, pool), nil)
	installDeployment(t, ctx, pool, deployment.FWSS)
	requests := newTxStore(pool)
	admissions := admissionsForTest(pool, requests)
	uploads := scopedUploads(t, ctx, admissions)
	target := seedAppendTarget(t, ctx, pool, admissions, requests, uploads, 21)
	input := target.acceptance(uploads, 91)
	old := must(admissions.Accept(ctx, input))(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	obs, _, err := telemetry.New(ctx, logger, false)
	requireError(t, err, nil)
	cfg := proofConfig(input.Call)
	original := evm.Signed{Hash: common.HexToHash("0x1111"), Raw: []byte{1}}
	cancellation := evm.Signed{Hash: common.HexToHash("0x2222"), Raw: []byte{2}}
	routeValid, cancellationMined := false, false
	var takeover txmanager.Claim
	chain := &proofTransportFixture{takeoverChain: &takeoverChain{t: t, nonce: 42}}
	chain.checkAppend = func(evm.AppendBinding) bool { return routeValid }
	chain.sign = func(nonce uint64, _ []byte, _ uint256.Int, _ uint64) evm.Signed {
		if nonce != 42 {
			t.Fatalf("obsolete unissued append reserved nonce %d", nonce)
		}
		return original
	}
	chain.broadcast = func(_ context.Context, raw []byte) error {
		want := original.Raw
		if !routeValid {
			want = cancellation.Raw
		}
		if !bytes.Equal(raw, want) {
			t.Fatalf("broadcast %x, want %x", raw, want)
		}
		return nil
	}
	chain.appendCancellation = func(dataset uint64) uint64 {
		if dataset != *input.DatasetID {
			t.Fatalf("cancellation targeted dataset %d", dataset)
		}
		return 300_000
	}
	chain.replace = func(raw, data []byte, gas uint64) evm.Signed {
		if !bytes.Equal(raw, original.Raw) || !bytes.Equal(data, evm.AppendCancellationData(*input.DatasetID)) || gas != 300_000 {
			t.Fatal("cancellation did not reuse the original nonce for an inert verifier call")
		}
		return cancellation
	}
	worker := txmanager.New(newTxStore(pools[1]), chain, cfg, obs, logger, nil)
	pass := func(want ...string) {
		t.Helper()
		chain.want = want
		requireError(t, worker.ReconcileOne(ctx, ctx), nil)
		chain.requireDone()
	}
	assertDemand := func(id string, want bool) {
		t.Helper()
		var demand bool
		err := pools[1].QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM client_protection_demand
			WHERE admission_id = $1::text::uuid)`, id).Scan(&demand)
		requireError(t, err, nil)
		if demand != want {
			t.Fatalf("admission %s demand = %t, want %t", id, demand, want)
		}
	}
	assertDemand(old.ID, true)
	pass("append route")
	_, err = admissions.FirstHash(ctx, old.ID)
	requireError(t, err, txmanager.ErrStopped)
	assertDemand(old.ID, false)
	accepted := must(admissions.Accept(ctx, target.acceptance(uploads, 92)))(t)
	routeValid = true
	pass("append route", "sender nonce", "sign", "append route", "broadcast")
	chain.receipt = func(_ context.Context, hash common.Hash, data []byte, value uint256.Int) *evm.Inclusion {
		if hash == original.Hash {
			return nil
		}
		if hash != cancellation.Hash || !bytes.Equal(data, evm.AppendCancellationData(*input.DatasetID)) || value != (uint256.Int{}) {
			t.Fatal("receipt did not poll either retained transaction")
		}
		if !cancellationMined {
			if takeover.ID == "" {
				_, err := pool.Exec(ctx, `UPDATE tx_requests SET lease_until = clock_timestamp() - interval '1 second'
					WHERE id = $1::text::uuid`, accepted.ID)
				requireError(t, err, nil)
				takeover = must(requests.ClaimDue(ctx, time.Minute))(t)
			}
			return nil
		}
		return &evm.Inclusion{BlockNumber: 10, BlockHash: common.HexToHash("0x9"), Success: true}
	}

	due := func() {
		t.Helper()
		_, err := pool.Exec(ctx, `UPDATE tx_requests SET due_at = clock_timestamp()
			WHERE id = $1::text::uuid`, accepted.ID)
		requireError(t, err, nil)
	}
	routeValid = false
	due()
	pass("receipt", "append route", "append cancellation", "replace", "broadcast")

	// Lose ownership during the second lookup. Only the next worker can
	// resend, and it must check both attempts before sending the cancellation.
	due()
	pass("receipt", "receipt")
	requireError(t, requests.Retry(ctx, takeover, 0), nil)
	worker = txmanager.New(requests, chain, cfg, obs, logger, nil)
	pass("receipt", "receipt", "broadcast")
	cancellationMined = true
	due()
	pass("receipt", "receipt")
	status := must(admissions.DeploymentStatusByHash(ctx, deployment, original.Hash.Hex()))(t)
	if status.Hash != original.Hash.Hex() || status.Success == nil || *status.Success || len(status.PieceIDs) != 0 {
		t.Fatalf("canceled append lost its original response alias or reported a successful append: %+v", status)
	}
	assertDemand(accepted.ID, false)
	latest := must(admissions.Accept(ctx, target.acceptance(uploads, 93)))(t)
	next := must(requests.ClaimDue(ctx, time.Hour))(t)
	if nonce := must(requests.ReserveNonce(ctx, next, 42))(t); nonce != 43 || next.ID != latest.ID {
		t.Fatalf("cancellation did not unblock the next sender nonce: %s %d", next.ID, nonce)
	}
	requireError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return chainevidence.AdvanceBasis(ctx, tx, deployment.ChainID)
	}), nil)
	assertDemand(accepted.ID, true)
	assertDemand(old.ID, false)
	if status := must(admissions.DeploymentStatusByHash(ctx, deployment, original.Hash.Hex()))(t); status.Success != nil {
		t.Fatalf("stale cancellation was reported as definitive: %+v", status)
	}
}
