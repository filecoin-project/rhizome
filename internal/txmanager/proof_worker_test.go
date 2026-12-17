package txmanager_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/telemetry"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/proving"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

func enqueueProof(t *testing.T, ctx context.Context, pool *pgxpool.Pool, store *txmanager.Store) (pgtype.UUID, txmanager.Call) {
	t.Helper()
	const dataset = uint64(21)
	var wake, id pgtype.UUID
	call := txmanager.Call{ChainID: deployment.ChainID, Sender: "0x0000000000000000000000000000000000000001",
		Target: "0x" + strings.Repeat("d", 40), Value: uint256.FromUint64(9), GasLimit: 110_000, Data: []byte{1, 2, 3, 4}}
	requireError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO client_datasets
			(chain_id, payer, payee, client_dataset_id, required_profile)
			VALUES ($1,'test-payer','test-payee',21,'standard')
			ON CONFLICT (chain_id,payer,client_dataset_id) DO NOTHING`, deployment.ChainID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT id FROM client_datasets
			WHERE chain_id = $1 AND payer = 'test-payer' AND client_dataset_id = 21`, deployment.ChainID).Scan(&wake); err != nil {
			return err
		}
		if err := proving.RegisterDataset(ctx, tx, wake, deployment.ChainID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO proof_actions
			(id,dataset_id,chain_id,expected,is_proof,verifier_dataset_id,
			 creation_block_number,creation_block_hash,creation_tx_hash)
			VALUES (gen_random_uuid(),$1,$2,$3,true,$4::numeric,1,'block','tx') RETURNING id`,
			wake, deployment.ChainID, call.Data, dataset).Scan(&id); err != nil {
			return err
		}
		return store.EnqueueProof(ctx, tx, id, wake, call, deployment.FWSS)
	}), nil)
	return id, call
}

func TestPostgresProofWorkerClaimsOnlyItsScope(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	otherFWSS := "0x" + strings.Repeat("b", 40)
	store := newTxStore(pools[0])
	id, call := enqueueProof(t, ctx, pools[0], store)
	required := must(store.RequiredScopes(ctx))(t)
	if len(required) != 1 || required[0] != (txmanager.ExecutionScope{
		ChainID: call.ChainID, FWSS: deployment.FWSS, Sender: call.Sender, Target: call.Target,
	}) {
		t.Fatalf("retained execution scopes = %+v", required)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	obs, _, err := telemetry.New(ctx, logger, false)
	requireError(t, err, nil)
	chain := &takeoverChain{t: t}
	cfg := proofConfig(call)
	cfg.FWSS = common.HexToAddress(otherFWSS)
	wrong := txmanager.New(newTxStore(pools[1]), chain, cfg, obs, logger,
		&proofPolicyFixture{t: t, id: id, call: call})
	requireError(t, wrong.ReconcileOne(ctx, ctx), txmanager.ErrNotFound)
	cfg.FWSS = common.HexToAddress(deployment.FWSS)
	withoutProof := txmanager.New(store, chain, cfg, obs, logger, nil)
	requireError(t, withoutProof.ReconcileOne(ctx, ctx), txmanager.ErrNotFound)
	right := txmanager.New(store, chain, cfg, obs, logger, &proofPolicyFixture{t: t, id: id, call: call})
	requireError(t, right.ReconcileOne(ctx, ctx), nil)
	chain.requireDone()
	if request := must(store.GetRequest(ctx, id))(t); !request.Outcome.Stopped {
		t.Fatal("the owning proof worker did not reconcile its retained action")
	}
}

func TestPostgresProofWorkerRecoversEscapedOriginalAndCancellation(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	first, next := newTxStore(pools[0]), newTxStore(pools[1])
	id, call := enqueueProof(t, ctx, pools[0], first)
	cfg := proofConfig(call)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	obs, _, err := telemetry.New(ctx, logger, false)
	requireError(t, err, nil)

	original := evm.Signed{Hash: common.HexToHash("0x01"), Raw: []byte{1}}
	cancel := evm.Signed{Hash: common.HexToHash("0x02"), Raw: []byte{2}}
	fixture := &proofPolicyFixture{t: t, id: id, call: call, valid: true}
	drain, loseOwner := context.WithCancel(ctx)
	defer loseOwner()
	chain := &proofTransportFixture{takeoverChain: &takeoverChain{
		t: t, nonce: 31,
		sign: func(nonce uint64, data []byte, value uint256.Int, gas uint64) evm.Signed {
			if nonce != 31 || !bytes.Equal(data, call.Data) || value != call.Value || gas != call.GasLimit {
				t.Fatalf("original proof call changed: nonce=%d data=%x value=%v gas=%d", nonce, data, value, gas)
			}
			return original
		},
		broadcast: func(ctx context.Context, raw []byte) error {
			if !bytes.Equal(raw, original.Raw) {
				t.Fatalf("first issue sent %x, want original proof", raw)
			}
			if hash := must(next.FirstHash(ctx, id))(t); hash != original.Hash.Hex() {
				t.Fatalf("proof escaped before its original hash was stored: %s", hash)
			}
			loseOwner()
			return errors.New("broadcast response lost")
		},
	}, replace: func(raw, data []byte, gas uint64) evm.Signed {
		if !slices.Equal(fixture.lookups, []common.Hash{original.Hash}) {
			t.Fatalf("signed cancellation before reconciling the original: %v", fixture.lookups)
		}
		if !bytes.Equal(raw, original.Raw) || !bytes.Equal(data, []byte{5, 6, 7, 8}) || gas != 105_000 {
			t.Fatalf("replacement did not use the saved transaction and inert call: %x %x %d", raw, data, gas)
		}
		return cancel
	}}
	owner := txmanager.New(first, chain, cfg, obs, logger, fixture)
	takeover := txmanager.New(next, chain, cfg, obs, logger, fixture)
	pass := func(worker *txmanager.Worker, drain context.Context, calls ...string) {
		t.Helper()
		chain.want = calls
		requireError(t, worker.ReconcileOne(ctx, drain), nil)
		chain.requireDone()
	}
	due := func() {
		t.Helper()
		_, err := pools[1].Exec(ctx, `UPDATE tx_requests SET due_at = clock_timestamp(),
			lease_until = CASE WHEN lease_until IS NOT NULL THEN clock_timestamp() - interval '1 second' END WHERE id = $1`, id)
		requireError(t, err, nil)
	}
	pass(owner, drain, "sender nonce", "sign", "broadcast")

	// No original receipt can be found before the obsolete action needs a
	// cancellation. Loss of that second response must not change its bytes.
	fixture.valid = false
	chain.broadcast = func(sendCtx context.Context, raw []byte) error {
		if !bytes.Equal(raw, cancel.Raw) {
			t.Fatalf("obsolete proof was rebroadcast: %x", raw)
		}
		if r, err := next.RequestByHash(sendCtx, call.ChainID, cancel.Hash.Hex()); err != nil || r.ID != id {
			t.Fatalf("replacement escaped before its exact operation was recorded: %+v %v", r, err)
		}
		return errors.New("cancellation response lost")
	}
	due()
	pass(takeover, ctx, "replace", "broadcast")

	fixture.lookups = nil
	due()
	pass(owner, ctx, "broadcast")
	if !slices.Equal(fixture.lookups, []common.Hash{original.Hash, cancel.Hash}) {
		t.Fatalf("rebroadcast without reconciling both saved attempts: %v", fixture.lookups)
	}

	fixture.originalErr = errors.New("cannot interpret original receipt")
	fixture.mined = cancel.Hash
	fixture.block = common.HexToHash("0x11")
	fixture.lookups = nil
	due()
	pass(takeover, ctx)
	if !slices.Equal(fixture.lookups, []common.Hash{original.Hash, cancel.Hash}) {
		t.Fatalf("worker did not check both attempts in original-first order: %v", fixture.lookups)
	}
	assertReceipt := func(want common.Hash, canceled bool) {
		t.Helper()
		r := must(next.GetRequest(ctx, id))(t)
		if r.Signed == nil || r.Signed.Hash != original.Hash.Hex() || r.Outcome.Receipt == nil ||
			r.Outcome.Receipt.TxHash != want.Hex() || r.Outcome.Canceled != canceled {
			t.Fatalf("wrong resolved proof outcome for %s (canceled=%v): %+v", want, canceled, r)
		}
	}
	assertReceipt(cancel.Hash, true)
	requireError(t, pgx.BeginFunc(ctx, pools[0], func(tx pgx.Tx) error {
		return chainevidence.AdvanceBasis(ctx, tx, deployment.ChainID)
	}), nil)
	if r := must(first.GetRequest(ctx, id))(t); r.Outcome != (txmanager.Outcome{RevalidationRequired: true}) {
		t.Fatalf("stale cancellation became a definitive outcome: %+v", r.Outcome)
	}

	// A fork removes the cancellation and the original wins. The current
	// result revises, but the operation, alias and both attempts remain.
	chain.canonical = func(_ uint64, block common.Hash) bool {
		if block != fixture.block {
			t.Fatalf("worker checked the wrong receipt block: %s", block)
		}
		return false
	}
	due()
	pass(takeover, ctx, "canonical")
	if r := must(first.GetRequest(ctx, id))(t); r.Outcome.Canceled || r.Outcome.Receipt != nil {
		t.Fatalf("orphaned cancellation remains current: %+v", r.Outcome)
	}
	fixture.originalErr = nil
	fixture.mined, fixture.block, fixture.lookups = original.Hash, common.HexToHash("0x22"), nil
	pass(takeover, ctx)
	if !slices.Equal(fixture.lookups, []common.Hash{original.Hash}) {
		t.Fatalf("canonical original did not preempt cancellation recovery: %v", fixture.lookups)
	}
	assertReceipt(original.Hash, false)
}

func TestPostgresProofWorkerStopsUnissuedProof(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 1)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	store := newTxStore(pools[0])
	id, call := enqueueProof(t, ctx, pools[0], store)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	obs, _, err := telemetry.New(ctx, logger, false)
	requireError(t, err, nil)
	chain := &takeoverChain{t: t}
	worker := txmanager.New(store, chain, proofConfig(call), obs, logger, &proofPolicyFixture{t: t, id: id, call: call})
	requireError(t, worker.ReconcileOne(ctx, ctx), nil)
	chain.requireDone()
	request := must(store.GetRequest(ctx, id))(t)
	if !request.Outcome.Stopped || request.Outcome.Receipt != nil || request.Signed != nil {
		t.Fatalf("obsolete unissued proof did not stop without an attempt: %+v", request)
	}
	var due bool
	requireError(t, pools[0].QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM tx_requests r JOIN proof_dataset_work w ON w.dataset_id = r.wake_key
		WHERE r.id = $1 AND w.due_at <= clock_timestamp())`, id).Scan(&due), nil)
	if !due {
		t.Fatal("terminal proof outcome did not make its caller due")
	}
}

func TestPostgresProofWorkerRechecksAfterSigningAndReusesUnissuedNonce(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 1)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	store := newTxStore(pools[0])
	id, call := enqueueProof(t, ctx, pools[0], store)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	obs, _, err := telemetry.New(ctx, logger, false)
	requireError(t, err, nil)
	policy := &proofPolicyFixture{t: t, id: id, call: call, valid: true}
	signed := evm.Signed{Hash: common.HexToHash("0x01"), Raw: []byte{1}}
	chain := &takeoverChain{t: t, nonce: 31, want: []string{"sender nonce", "sign"},
		sign: func(nonce uint64, _ []byte, _ uint256.Int, _ uint64) evm.Signed {
			if nonce != 31 {
				t.Fatalf("signed with nonce %d; want 31", nonce)
			}
			policy.valid = false // Expired during signing, before an attempt could escape.
			return signed
		}}
	worker := txmanager.New(store, chain, proofConfig(call), obs, logger, policy)
	requireError(t, worker.ReconcileOne(ctx, ctx), nil)
	chain.requireDone()
	if old := must(store.GetRequest(ctx, id))(t); !old.Outcome.Stopped || old.Outcome.Receipt != nil {
		t.Fatalf("signed but unissued proof did not stop: %+v", old)
	}
	// A later valid action can produce identical signed bytes at the released
	// nonce. An earlier unissued attempt must not occupy the hash forever.
	policy.id, _ = enqueueProof(t, ctx, pools[0], store)
	policy.valid = true
	chain.want = []string{"sender nonce", "sign", "broadcast"}
	chain.sign = func(nonce uint64, _ []byte, _ uint256.Int, _ uint64) evm.Signed {
		if nonce != 31 {
			t.Fatalf("replacement plan could not reuse unissued nonce 31: %d", nonce)
		}
		return signed
	}
	chain.broadcast = func(sendCtx context.Context, raw []byte) error {
		bound := must(store.RequestByHash(sendCtx, call.ChainID, signed.Hash.Hex()))(t)
		if bound.ID != policy.id || !bytes.Equal(raw, signed.Raw) {
			t.Fatalf("send did not use the new action's durable attempt: %+v", bound)
		}
		return nil
	}
	requireError(t, worker.ReconcileOne(ctx, ctx), nil)
	chain.requireDone()
}

func proofConfig(call txmanager.Call) evm.Config {
	return evm.Config{ChainID: call.ChainID, Sender: common.HexToAddress(call.Sender), Verifier: common.HexToAddress(call.Target), FWSS: common.HexToAddress(deployment.FWSS)}
}

type proofTransportFixture struct {
	*takeoverChain
	replace func([]byte, []byte, uint64) evm.Signed
}

func (c *proofTransportFixture) SignReplacement(_ context.Context, original evm.Signed, data []byte, gas uint64) (evm.Signed, error) {
	c.step("replace")
	return c.replace(original.Raw, data, gas), nil
}

type proofPolicyFixture struct {
	t            *testing.T
	id           pgtype.UUID
	call         txmanager.Call
	valid        bool
	mined, block common.Hash
	lookups      []common.Hash
	originalErr  error
}

func (p *proofPolicyFixture) assertAction(id pgtype.UUID, call txmanager.Call) {
	p.t.Helper()
	if id != p.id || call.ChainID != p.call.ChainID || call.Sender != p.call.Sender || call.Target != p.call.Target ||
		call.Value != p.call.Value || call.GasLimit != p.call.GasLimit || !bytes.Equal(call.Data, p.call.Data) {
		p.t.Fatalf("policy called with a different logical action: %s %+v", id.String(), call)
	}
}

func (p *proofPolicyFixture) CheckProof(_ context.Context, id pgtype.UUID, call txmanager.Call) (bool, error) {
	p.assertAction(id, call)
	return p.valid, nil
}

func (p *proofPolicyFixture) ProofReceipt(_ context.Context, id pgtype.UUID, call txmanager.Call, hash common.Hash, replacement bool) (*evm.Inclusion, error) {
	p.assertAction(id, call)
	if replacement != (hash == common.HexToHash("0x02")) {
		p.t.Fatalf("incorrect receipt interpretation for attempt %s (replacement=%v)", hash, replacement)
	}
	p.lookups = append(p.lookups, hash)
	if !replacement && p.originalErr != nil {
		return nil, p.originalErr
	}
	if hash != p.mined {
		return nil, nil
	}
	return &evm.Inclusion{BlockHash: p.block, BlockNumber: 100, Success: !replacement, Raw: []byte("checked proof receipt")}, nil
}

func (p *proofPolicyFixture) ProofCancellation(_ context.Context, id pgtype.UUID, call txmanager.Call) ([]byte, uint64, error) {
	p.assertAction(id, call)
	return []byte{5, 6, 7, 8}, 105_000, nil
}
