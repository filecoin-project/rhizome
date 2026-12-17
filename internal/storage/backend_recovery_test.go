package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/jackc/pgx/v5"
)

type backendTestSP struct {
	protectionSP
	onPrepare func(Intent) error
	onSubmit  func(context.Context, uint64, []byte) (string, error)
	onObserve func(uint64, int, string) (Observation, error)
}

func (p *backendTestSP) Prepare(ctx context.Context, intent Intent) ([]byte, error) {
	if p.onPrepare != nil {
		if err := p.onPrepare(intent); err != nil {
			return nil, err
		}
	}
	return p.protectionSP.Prepare(ctx, intent)
}

func (p *backendTestSP) Submit(ctx context.Context, datasetID uint64, body []byte) (string, error) {
	if p.onSubmit != nil {
		return p.onSubmit(ctx, datasetID, body)
	}
	return p.protectionSP.Submit(ctx, datasetID, body)
}

func (p *backendTestSP) Observe(ctx context.Context, datasetID uint64, pieceCount int, status string) (Observation, error) {
	if p.onObserve != nil {
		return p.onObserve(datasetID, pieceCount, status)
	}
	return p.protectionSP.Observe(ctx, datasetID, pieceCount, status)
}

type backendTest struct {
	t       *testing.T
	ctx     context.Context
	first   *Worker
	second  *Worker
	sp      *backendTestSP
	piece   string
	dataset string
}

func newBackendTest(t *testing.T) *backendTest {
	t.Helper()
	ctx, pools := testdb.Postgres(t, 2)
	if err := postgres.Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	binding := Binding{ChainID: 314159, FWSS: fmt.Sprintf("0x%040x", 1), Verifier: fmt.Sprintf("0x%040x", 2),
		FilecoinPay: fmt.Sprintf("0x%040x", 3), Payer: fmt.Sprintf("0x%040x", 4)}
	installTestDeployment(t, ctx, pools[0], binding)
	sp := &backendTestSP{protectionSP: protectionSP{id: "A", dataset: math.MaxUint64}}
	cfg := Config{Binding: binding, AuditBatch: matchBatchAudit, Providers: []Provider{
		{ID: "A", Payee: testProviderPayee("A"), RetrievalURL: "https://a.test/piece", Operations: sp, ReplicaEligible: true},
	}}
	first, err := NewWorker(New(pools[0]), cfg)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewWorker(New(pools[1]), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.store.begin(ctx, func(tx pgx.Tx) error { return first.store.InstallBinding(ctx, tx, binding) }); err != nil {
		t.Fatal(err)
	}
	dataset := registerTestDataset(t, ctx, first.store, "A", sp.dataset)
	f := &backendTest{t: t, ctx: ctx, first: first, second: second, sp: sp, dataset: dataset}
	f.piece = f.addPiece(1)
	return f
}

func (f *backendTest) addPiece(index byte) string {
	f.t.Helper()
	return f.addPieceForProfile(index, placementprofile.Standard)
}

func (f *backendTest) addPieceForProfile(index byte, profile string) string {
	f.t.Helper()
	key := testPiece(f.t, index)
	keyBytes := testPieceBytes(f.t, key)
	now := time.Now()
	store := f.first.store
	if err := store.begin(f.ctx, func(tx pgx.Tx) error {
		if err := store.ScheduleProtection(f.ctx, tx, [][]byte{keyBytes}, profile); err != nil {
			return err
		}
		if err := store.RecordStagedSources(f.ctx, tx, []StagedSource{{PieceCID: keyBytes, ProviderID: "A",
			AccessMode: PublicSource, RetrievalURL: "https://a.test/piece/" + key,
			ObservedAt: now, RetainedUntil: now.Add(time.Hour)}}); err != nil {
			return err
		}
		admission := fmt.Sprintf("00000000-0000-4000-8000-%012x", index)
		return setTestDemandForProfile(f.t, f.ctx, tx, f.first.binding, admission, profile, []string{key})
	}); err != nil {
		f.t.Fatal(err)
	}
	for range 8 {
		planned, err := f.second.planOne(f.ctx)
		if err != nil {
			f.t.Fatal(err)
		}
		if !planned {
			return key
		}
	}
	f.t.Fatal("protection plans did not drain")
	return key
}

func (f *backendTest) setEligible(w *Worker, dataset string, eligible bool) {
	f.t.Helper()
	if err := w.store.SetDatasetEligible(f.ctx, dataset, eligible); err != nil {
		f.t.Fatalf("set dataset %s eligible=%t: %v", dataset, eligible, err)
	}
}

func (f *backendTest) plan() {
	f.t.Helper()
	if planned, err := f.second.planOne(f.ctx); err != nil || !planned {
		f.t.Fatalf("planOne() = %v, %v", planned, err)
	}
}

func (f *backendTest) freeze(want bool) {
	f.t.Helper()
	if frozen, err := f.first.freezeOne(f.ctx); err != nil || frozen != want {
		f.t.Fatalf("freezeOne() = %v, %v; want %v", frozen, err, want)
	}
}

func (f *backendTest) newBatch() string {
	f.t.Helper()
	var prior []string
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT ARRAY(SELECT id::text FROM storage_batches)`).Scan(&prior); err != nil {
		f.t.Fatal(err)
	}
	f.freeze(true)
	var id string
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT id::text FROM storage_batches
		WHERE array_position($1::text[], id::text) IS NULL`, prior).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *backendTest) assertTarget(batch, dataset string) {
	f.t.Helper()
	var target string
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT dataset_id::text FROM storage_batches WHERE id = $1::text::uuid`, batch).Scan(&target); err != nil || target != dataset {
		f.t.Fatalf("batch target = %q, %v; want %q", target, err, dataset)
	}
}

func (f *backendTest) claim(id string) ioClaim {
	f.t.Helper()
	var c ioClaim
	if err := f.second.store.pool.QueryRow(f.ctx, `UPDATE storage_io SET generation = generation + 1, due_at = NULL,
		lease_until = clock_timestamp() + interval '30 seconds' WHERE id = $1::text::uuid
		RETURNING id::text, kind, generation`, id).Scan(&c.id, &c.kind, &c.generation); err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *backendTest) advance(w *Worker, id string) {
	f.t.Helper()
	if err := w.advanceBackend(f.ctx, f.claim(id)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *backendTest) establishAndAudit(w *Worker, id string) {
	f.t.Helper()
	for range 3 {
		f.advance(w, id)
	}
}

func (f *backendTest) pauseBackend() (pause func() error, entered <-chan struct{}, resume func()) {
	reached, release := make(chan struct{}), make(chan struct{})
	return func() error {
		close(reached)
		select {
		case <-release:
			return nil
		case <-f.ctx.Done():
			return f.ctx.Err()
		}
	}, reached, sync.OnceFunc(func() { close(release) })
}

func (f *backendTest) startBackend(c ioClaim, entered <-chan struct{}) <-chan error {
	f.t.Helper()
	done := make(chan error, 1)
	go func() { done <- f.first.advanceBackend(f.ctx, c) }()
	select {
	case <-entered:
	case err := <-done:
		f.t.Fatalf("backend did not reach pause: %v", err)
	case <-f.ctx.Done():
		f.t.Fatal(f.ctx.Err())
	}
	return done
}

func (f *backendTest) takeover(c ioClaim) ioClaim {
	f.t.Helper()
	claim, err := f.second.store.claimIO(f.ctx)
	if err != nil || claim.id != c.id || claim.generation <= c.generation {
		f.t.Fatalf("takeover of %+v: claim = %+v, err = %v", c, claim, err)
	}
	return claim
}

func (f *backendTest) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.second.store.pool.Exec(f.ctx, query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *backendTest) progress(established, planned []string) {
	f.t.Helper()
	got, err := f.second.Progress(f.ctx, f.piece)
	if err != nil || !slices.Equal(got.EstablishedProviders, established) || !slices.Equal(got.PlannedProviders, planned) {
		f.t.Fatalf("progress = %+v, %v; want established=%v, planned=%v", got, err, established, planned)
	}
}

func (f *backendTest) expirePlan(id string) {
	f.t.Helper()
	f.exec(`UPDATE storage_batches SET plan_until = statement_timestamp() - interval '1 second' WHERE id = $1::text::uuid`, id)
	f.advance(f.second, id)
}

func (f *backendTest) allowRetry(id string) {
	f.t.Helper()
	f.exec(`UPDATE storage_batches SET retry_after = statement_timestamp() - interval '1 second' WHERE id = $1::text::uuid`, id)
	f.exec(`UPDATE piece_work SET plan_after = statement_timestamp()`)
	f.plan()
}

func TestPostgresBackendLostLocationReplansWithoutResubmitting(t *testing.T) {
	f := newBackendTest(t)
	f.sp.loseNextAdd = true
	first := f.newBatch()
	if err := f.first.advanceBackend(f.ctx, f.claim(first)); !errors.Is(err, errLostProviderResponse) {
		t.Fatalf("lost first POST: %v", err)
	}
	f.sp.onObserve = func(uint64, int, string) (Observation, error) {
		return Observation{}, errors.New("attempted discovery without an attributed status Location")
	}
	f.advance(f.second, first) // Before the budget ends, do not POST or observe.
	f.progress(nil, []string{"A"})
	f.expirePlan(first)
	f.progress(nil, nil)
	f.sp.onObserve = nil
	f.freeze(false)
	f.allowRetry(first)
	second := f.newBatch()
	f.advance(f.second, second)
	f.advance(f.first, second)
	f.progress([]string{"A"}, nil)
	if len(f.sp.adds) != 2 || f.sp.adds[0].ID != first || f.sp.adds[1].ID != second || f.sp.adds[0].Nonce == f.sp.adds[1].Nonce {
		t.Fatalf("replacement did not use a distinct authorization: %+v", f.sp.adds)
	}
	for _, add := range f.sp.adds {
		if add.Nonce == 0 || add.Nonce >= 1<<63 {
			t.Fatalf("AddPieces nonce %d is outside the worker range", add.Nonce)
		}
	}
	var exact bool
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT a.id <> b.id AND a.source_id = b.source_id
		FROM storage_batch_entries a CROSS JOIN storage_batch_entries b
		WHERE a.batch_id = $1::text::uuid AND b.batch_id = $2::text::uuid`, first, second).Scan(&exact); err != nil || !exact {
		t.Fatalf("fresh placement did not reuse the existing parked source: %v, %v", exact, err)
	}
}

func TestPostgresBackendTakeoverFencesPossiblyIssuedPOST(t *testing.T) {
	f := newBackendTest(t)
	id := f.newBatch()
	pause, entered, resume := f.pauseBackend()
	defer resume()
	var posts atomic.Int32
	f.sp.onSubmit = func(ctx context.Context, datasetID uint64, body []byte) (string, error) {
		if posts.Add(1) != 1 {
			return "", errors.New("duplicate POST for one authorization")
		}
		var saved []byte
		if err := f.second.store.pool.QueryRow(ctx, `SELECT signed_body FROM storage_batches
			WHERE id = $1::text::uuid AND issued_at IS NOT NULL AND status_hash IS NULL`, id).Scan(&saved); err != nil {
			return "", err
		}
		if !bytes.Equal(saved, body) {
			return "", errors.New("POST body differs from the signed body persisted at issue")
		}
		if err := pause(); err != nil {
			return "", err
		}
		return f.sp.protectionSP.Submit(ctx, datasetID, body)
	}
	c := f.claim(id)
	done := f.startBackend(c, entered)
	f.exec(`UPDATE storage_io SET lease_until = statement_timestamp() - interval '1 second' WHERE id = $1::text::uuid`, id)
	if err := f.second.advanceBackend(f.ctx, f.takeover(c)); err != nil {
		t.Fatal(err)
	}
	resume()
	if err := <-done; !errors.Is(err, errLostClaim) {
		t.Fatalf("stale POST returned %v, want lost lease", err)
	}
	var issuedWithoutStatus bool
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT issued_at IS NOT NULL AND status_hash IS NULL
		FROM storage_batches WHERE id = $1::text::uuid`, id).Scan(&issuedWithoutStatus); err != nil || !issuedWithoutStatus || posts.Load() != 1 {
		t.Fatalf("takeover changed the issued identity: durable=%t posts=%d err=%v", issuedWithoutStatus, posts.Load(), err)
	}
}

func (f *backendTest) holdPlanningKey(piece string) pgx.Tx {
	f.t.Helper()
	tx, err := f.second.store.pool.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = tx.Rollback(f.ctx) })
	if err := lockProtection(f.ctx, tx, [][]byte{testPieceBytes(f.t, piece)}, placementprofile.Standard); err != nil {
		f.t.Fatal(err)
	}
	return tx
}

func (f *backendTest) waitForBlockedTransaction(tx pgx.Tx, done <-chan error) {
	f.t.Helper()
	wait, cancel := context.WithTimeout(f.ctx, 2*time.Second)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	pid := int32(tx.Conn().PgConn().PID())
	for {
		var blocked bool
		err := f.second.store.pool.QueryRow(wait, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND $1::integer = ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked)
		if err != nil {
			f.t.Fatal(err)
		}
		if blocked {
			return
		}
		select {
		case err := <-done:
			f.t.Fatalf("operation did not wait for the held lock: %v", err)
		case <-ticker.C:
		case <-wait.Done():
			f.t.Fatal(wait.Err())
		}
	}
}

func TestPostgresBackendDatasetLossDuringBatchChanges(t *testing.T) {
	t.Run("operator after disable", func(t *testing.T) {
		f := newBackendTest(t)
		f.newBatch()
		key := f.holdPlanningKey(f.piece)
		done := make(chan error, 1)
		go func() { done <- f.first.store.MarkDatasetLost(f.ctx, f.dataset) }()
		f.waitForBlockedTransaction(key, done)
		f.setEligible(f.second, f.dataset, false)
		if err := key.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err := f.second.store.SetDatasetEligible(f.ctx, f.dataset, true); err == nil {
			t.Fatal("concurrent disable prevented positive loss from retiring the registration")
		}
	})

	for _, actor := range []string{"operator", "prepare"} {
		t.Run(actor+" during freeze", func(t *testing.T) {
			f := newBackendTest(t)
			first := f.newBatch()
			piece := f.addPiece(2)
			publish := func() error { return f.first.store.MarkDatasetLost(f.ctx, f.dataset) }
			var prepares int
			if actor == "prepare" {
				claim := f.claim(first)
				f.sp.onPrepare = func(Intent) error {
					prepares++
					return ErrDatasetCreationLost
				}
				publish = func() error { return f.first.advanceBackend(f.ctx, claim) }
			}
			key := f.holdPlanningKey(f.piece)
			done := make(chan error, 1)
			go func() { done <- publish() }()
			f.waitForBlockedTransaction(key, done)

			// Freeze another batch after publication has selected its keys.
			second := f.newBatch()
			added := f.holdPlanningKey(piece)
			if err := key.Commit(f.ctx); err != nil {
				t.Fatal(err)
			}
			f.waitForBlockedTransaction(added, done)
			// The retry must release the registration before taking new keys.
			if _, err := added.Exec(f.ctx, `SELECT id FROM storage_datasets WHERE id = $1::text::uuid FOR UPDATE NOWAIT`, f.dataset); err != nil {
				t.Fatal(err)
			}
			if err := added.Commit(f.ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if actor == "prepare" && prepares != 1 {
				t.Fatalf("loss publication prepared %d times", prepares)
			}
			var retired int
			err := f.second.store.pool.QueryRow(f.ctx, `SELECT count(*) FROM storage_batches b
				JOIN storage_datasets d ON d.id = b.dataset_id JOIN storage_io w ON w.id = b.id
				WHERE b.id IN ($1::text::uuid, $2::text::uuid) AND d.lost_at IS NOT NULL
				AND b.abandoned_at IS NOT NULL AND b.issued_at IS NULL AND w.claim_at IS NULL`, first, second).Scan(&retired)
			if err != nil || retired != 2 {
				t.Fatalf("loss retired %d batches, want both: %v", retired, err)
			}
		})
	}
}

func TestPostgresBackendFencesDatasetLoss(t *testing.T) {
	for _, stage := range []string{"prepare", "audit"} {
		for _, owner := range []string{"expired", "takeover"} {
			t.Run(stage+"/"+owner, func(t *testing.T) {
				f := newBackendTest(t)
				id := f.newBatch()
				f.advance(f.first, id)
				f.advance(f.first, id)
				if stage == "prepare" {
					f.addPiece(2)
					id = f.newBatch()
				}
				siblingPiece := f.addPiece(3)
				sibling := f.newBatch()
				f.assertTarget(sibling, f.dataset)

				pause, entered, resume := f.pauseBackend()
				defer resume()
				if stage == "prepare" {
					f.sp.onPrepare = func(Intent) error {
						if err := pause(); err != nil {
							return err
						}
						return ErrDatasetCreationLost
					}
				} else {
					f.first.auditBatch = func(context.Context, BatchAudit) (AuditResult, error) {
						return AuditDatasetLost, pause()
					}
				}
				c := f.claim(id)
				done := f.startBackend(c, entered)

				var key pgx.Tx
				if owner == "expired" {
					key = f.holdPlanningKey(siblingPiece)
					resume()
					f.waitForBlockedTransaction(key, done)
				}
				f.exec(`UPDATE storage_io SET lease_until = statement_timestamp() - interval '1 day'
					WHERE id = $1::text::uuid`, id)
				current := c
				if owner == "takeover" {
					current = f.takeover(c)
				}
				f.exec(`UPDATE storage_io SET due_at = statement_timestamp() WHERE id = $1::text::uuid`, id)
				if owner == "takeover" {
					resume()
				} else if err := key.Commit(f.ctx); err != nil {
					t.Fatal(err)
				}
				if err := <-done; !errors.Is(err, errLostClaim) {
					t.Fatalf("late loss returned %v, want lost claim", err)
				}
				f.progress([]string{"A"}, nil)
				const reporterAndSibling = `
					FROM storage_batches b JOIN storage_datasets d ON d.id = b.dataset_id
					JOIN storage_io sibling ON sibling.id = b.id JOIN storage_batches r ON r.id = $1::text::uuid
					JOIN storage_io reporter ON reporter.id = r.id WHERE b.id = $2::text::uuid`
				var intact bool
				err := f.second.store.pool.QueryRow(f.ctx, `SELECT d.accepts_additions AND b.abandoned_at IS NULL
					AND sibling.due_at IS NOT NULL AND r.abandoned_at IS NULL AND reporter.generation = $3
					AND (reporter.lease_until > clock_timestamp()) = $4 AND reporter.due_at <= clock_timestamp()`+
					reporterAndSibling, id, sibling, current.generation, owner == "takeover").Scan(&intact)
				if err != nil || !intact {
					t.Fatalf("stale loss changed registration, sibling, lease or pending wake: %v, %v", intact, err)
				}
				if owner == "expired" {
					return
				}

				f.sp.onPrepare = func(Intent) error { return ErrDatasetCreationLost }
				f.second.auditBatch = func(context.Context, BatchAudit) (AuditResult, error) { return AuditDatasetLost, nil }
				if err := f.second.advanceBackend(f.ctx, current); err != nil {
					t.Fatal(err)
				}
				f.progress(nil, nil)
				var retired bool
				err = f.second.store.pool.QueryRow(f.ctx, `SELECT d.lost_at IS NOT NULL AND NOT d.eligible
					AND b.abandoned_at IS NOT NULL AND b.issued_at IS NULL AND sibling.claim_at IS NULL
					AND r.abandoned_at IS NOT NULL AND reporter.lease_until IS NULL AND reporter.due_at <= clock_timestamp()`+
					reporterAndSibling, id, sibling).Scan(&retired)
				if err != nil || !retired || len(f.sp.adds) != 1 {
					t.Fatalf("current loss: retired=%v, POSTs=%d, err=%v", retired, len(f.sp.adds), err)
				}
			})
		}
	}
}

func TestPostgresBackendSavedHashTracksLateSuccessAndReorg(t *testing.T) {
	f := newBackendTest(t)
	old := f.newBatch()
	f.advance(f.first, old)
	var calls int
	var success, orphan bool
	f.sp.onObserve = func(datasetID uint64, pieceCount int, status string) (Observation, error) {
		calls++
		if datasetID != f.sp.dataset || pieceCount != 1 || status != hash(f.sp.dataset*100+1) {
			return Observation{}, fmt.Errorf("takeover used wrong frozen status resource: dataset %d, count %d, hash %s", datasetID, pieceCount, status)
		}
		if orphan {
			return Observation{Failed: true}, nil
		}
		if !success {
			return Observation{}, nil
		}
		return Observation{TxHash: hash(701), FirstID: math.MaxUint64}, nil
	}
	f.advance(f.second, old)
	f.expirePlan(old)
	f.progress(nil, nil)
	f.allowRetry(old)
	fresh := f.newBatch()
	success = true
	f.advance(f.second, old)
	f.progress([]string{"A"}, nil)
	var establishedBatch string
	var pieceID uint64
	// A second worker may audit after the first one published coverage.
	f.advance(f.first, old)
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT batch_id::text, piece_id::numeric FROM storage_established_placements`).
		Scan(&establishedBatch, &pieceID); err != nil || establishedBatch != old || pieceID != math.MaxUint64 {
		t.Fatalf("late result retargeted (%s, %d, %v), want original batch %s at MaxUint64", establishedBatch, pieceID, err, old)
	}
	// A late completion cannot veto a replacement whose payload is already frozen.
	f.advance(f.second, fresh)
	orphan = true
	f.advance(f.first, old)
	f.progress([]string{"A"}, nil) // Curio's flag only requests an audit.
	f.second.auditBatch = func(_ context.Context, req BatchAudit) (AuditResult, error) {
		if req.DatasetID != f.sp.dataset || req.FirstID != math.MaxUint64 || req.Count != 1 || req.Nonce != f.sp.adds[0].Nonce {
			t.Fatalf("reorg audit used the wrong batch: %+v", req)
		}
		return AuditMismatch, nil
	}
	f.advance(f.second, old)
	f.progress(nil, []string{"A"}) // The fresh batch, not the orphaned placement.
	var retired bool
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT effect_tx_hash IS NULL AND audit_after IS NULL
			AND status_hash IS NOT NULL AND track_until IS NULL
			AND assignment_first IS NULL AND assignment_count IS NULL
		FROM storage_batches WHERE id = $1::text::uuid`, old).Scan(&retired); err != nil || !retired {
		t.Fatalf("orphaned Add not retired with its original status: %t, %v (replacement %s)", retired, err, fresh)
	}
	orphan = false // A stale successful response must not be solicited again.
	f.advance(f.second, old)
	if calls != 3 || len(f.sp.adds) != 2 {
		t.Fatalf("expected one POST per frozen batch, no further polls on the orphan: %d observations, %d POSTs", calls, len(f.sp.adds))
	}
}

func TestPostgresBackendStopsTrackingUnresolvedStatusAtDeadline(t *testing.T) {
	f := newBackendTest(t)
	id := f.newBatch()
	f.advance(f.first, id) // Save the original status Location.
	// No worker recorded release before takeover. Its cutoff is nonetheless
	// determined by the expired reservation, not the time takeover sees it.
	f.exec(`UPDATE storage_batches SET plan_until = statement_timestamp() - interval '16 minutes'
		WHERE id = $1::text::uuid`, id)
	f.sp.onObserve = func(uint64, int, string) (Observation, error) {
		return Observation{}, errors.New("polled unresolved backend status past its deadline")
	}
	f.advance(f.second, id)
	f.advance(f.second, id)
	f.progress(nil, nil)
	var cutoffWasFixed bool
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT b.abandoned_at = b.plan_until
		AND b.track_until = b.plan_until + interval '15 minutes' AND io.due_at IS NULL
		FROM storage_batches b JOIN storage_io io ON io.id = b.id
		WHERE b.id = $1::text::uuid`, id).Scan(&cutoffWasFixed); err != nil || !cutoffWasFixed {
		t.Fatalf("takeover reopened the expired status window: cutoff fixed=%v, err=%v", cutoffWasFixed, err)
	}
}

func TestPostgresBackendReusesVerifierIDOnlyAfterPositiveLoss(t *testing.T) {
	f := newBackendTest(t)
	f.sp.onObserve = func(_ uint64, _ int, saved string) (Observation, error) {
		return Observation{TxHash: saved, FirstID: testPieceIDBase}, nil
	}
	first := f.newBatch()
	f.assertTarget(first, f.dataset)
	f.establishAndAudit(f.first, first)
	f.progress([]string{"A"}, nil)
	f.exec(`UPDATE storage_staged_sources SET observed_at = statement_timestamp() - interval '2 hours',
		retained_until = statement_timestamp() - interval '1 hour' WHERE retrieval_url = $1`, "https://a.test/piece/"+f.piece)
	routes, err := f.second.WitnessSources(f.ctx, f.piece)
	if err != nil || !slices.Equal(routes, []string{"https://a.test/piece/" + f.piece}) {
		t.Fatalf("committed copy did not supply a witness route without staging: %v, %v", routes, err)
	}

	// Restricted registrations neither consume the writable slot nor supply
	// a batch target when the slot is vacant.
	f.exec(`INSERT INTO storage_datasets (provider_id, profile, payee,
			assigned_dataset_id, client_dataset_id, creation_tx_hash, creation_block_hash, creation_block_number,
			access_mode, access_scope)
		SELECT provider_id, profile, payee, 53, 53, $2, $2, creation_block_number,
			'restricted', 'tenant'
		FROM storage_datasets WHERE id = $1::text::uuid`, f.dataset, hash(53))
	reporterPiece := testPieceBytes(t, f.addPiece(2))
	reporter := f.newBatch()
	f.assertTarget(reporter, f.dataset)

	// Unknown health cannot retire existing copies or prevent retry of the
	// original prepared authorization. Positive anchor loss is different.
	unknown := errors.New("canonical RPC unavailable")
	f.sp.onPrepare = func(Intent) error { return unknown }
	if err := f.first.advanceBackend(f.ctx, f.claim(reporter)); !errors.Is(err, unknown) {
		t.Fatalf("unknown creation readiness = %v; want transient failure", err)
	}
	f.progress([]string{"A"}, nil)
	f.exec(`UPDATE piece_work SET plan_after = statement_timestamp() + interval '1 hour' WHERE piece_cid = $1`, reporterPiece)
	f.sp.onPrepare = func(Intent) error { return ErrDatasetCreationLost }
	f.advance(f.second, reporter)
	var due bool
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT plan_after <= statement_timestamp()
		FROM piece_work WHERE piece_cid = $1`, reporterPiece).Scan(&due); err != nil || !due {
		t.Fatalf("prepare loss did not wake protection for the reporting piece: due=%v, err=%v", due, err)
	}
	f.progress(nil, nil)
	f.sp.onPrepare = nil
	f.freeze(false)

	// Re-using the numeric verifier ID after a reorg cannot make the lost
	// membership usable again, even when the new destination is eligible.
	var replacement string
	if err := f.second.store.pool.QueryRow(f.ctx, `INSERT INTO storage_datasets (provider_id, profile, payee,
			assigned_dataset_id, client_dataset_id, creation_tx_hash, creation_block_hash, creation_block_number)
		SELECT provider_id, profile, payee,
			assigned_dataset_id, client_dataset_id, $2, $3, creation_block_number + 1
		FROM storage_datasets WHERE id = $1::text::uuid RETURNING id::text`, f.dataset, hash(2000), hash(2001)).Scan(&replacement); err != nil {
		t.Fatal(err)
	}
	f.progress(nil, nil)
	routes, err = f.second.WitnessSources(f.ctx, f.piece)
	if err != nil || len(routes) != 0 {
		t.Fatalf("obsolete registered creation supplied a witness: %v, %v", routes, err)
	}
	// Publish before cleaning up the lost batch: the reused verifier ID and
	// piece ID must not conflict with its old assignment.
	replacementPiece := f.addPiece(3)
	replacementBatch := f.newBatch()
	f.assertTarget(replacementBatch, replacement)
	for range 2 {
		f.advance(f.second, replacementBatch)
	}
	if got, err := f.second.Progress(f.ctx, replacementPiece); err != nil || !slices.Equal(got.EstablishedProviders, []string{"A"}) {
		t.Fatalf("reused verifier and piece IDs did not establish protection on the replacement: %+v, %v", got, err)
	}
	f.sp.onObserve = func(uint64, int, string) (Observation, error) {
		return Observation{}, errors.New("polled an Add after loss of its exact parent")
	}
	f.advance(f.second, first)
	f.progress(nil, nil)
}

func TestPostgresBackendAuditsExactCreationAndRetriesUncertainty(t *testing.T) {
	f := newBackendTest(t)
	first := f.newBatch()
	f.advance(f.first, first)
	f.advance(f.first, first) // Curio establishes protection before the audit.
	f.progress([]string{"A"}, nil)
	f.setEligible(f.first, f.dataset, false)
	alternate := registerTestDataset(t, f.ctx, f.first.store, "A", 52)
	otherPiece := f.addPiece(2)
	second := f.newBatch()
	f.assertTarget(second, alternate)
	f.establishAndAudit(f.first, second)

	audits := 0
	var deferred time.Time
	f.second.auditBatch = func(_ context.Context, req BatchAudit) (AuditResult, error) {
		audits++
		deferred = req.NotBefore
		if req.DatasetID != f.sp.dataset || req.CreationHash != f.sp.adds[0].Creation.BlockHash || req.NotBefore.IsZero() {
			t.Fatalf("audit lost the exact recorded creation: %+v", req)
		}
		return AuditUnknown, nil
	}
	f.advance(f.second, first)
	f.progress([]string{"A"}, nil)
	if audits != 1 {
		t.Fatalf("expected one deferred audit, saw %d", audits)
	}
	// Advance only an existing retry, never manufacture a new wake or lease.
	tag, err := f.second.store.pool.Exec(f.ctx, `UPDATE storage_io SET due_at = statement_timestamp() - interval '1 second'
		WHERE id = $1::text::uuid AND due_at > statement_timestamp() AND lease_until IS NULL`, first)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("unknown audit did not leave a delayed retry: %v, %v", tag, err)
	}
	retry, err := f.second.store.claimIO(f.ctx)
	if err != nil || retry.id != first {
		t.Fatalf("unknown audit not scheduled for retry: %+v, %v", retry, err)
	}
	f.second.auditBatch = func(_ context.Context, req BatchAudit) (AuditResult, error) {
		audits++
		if !req.NotBefore.Equal(deferred) {
			t.Fatalf("retry changed audit request from %v to %v", deferred, req.NotBefore)
		}
		return AuditMatch, nil
	}
	if err := f.second.advanceBackend(f.ctx, retry); err != nil || audits != 2 {
		t.Fatalf("retry of unknown audit: audits=%d, err=%v", audits, err)
	}
	f.second.auditBatch = func(context.Context, BatchAudit) (AuditResult, error) {
		return AuditUnknown, errors.New("matching assignment was unexpectedly audited again")
	}
	f.advance(f.second, first) // Ordinary Curio status polling, not a chain read.
	f.sp.onObserve = func(uint64, int, string) (Observation, error) { return Observation{Failed: true}, nil }
	f.advance(f.second, first)
	f.second.auditBatch = matchBatchAudit
	f.advance(f.second, first)
	f.second.auditBatch = func(context.Context, BatchAudit) (AuditResult, error) {
		return AuditUnknown, errors.New("unchanged Curio reorg flag was unexpectedly audited twice")
	}
	f.advance(f.second, first) // Repeated disagreement does not signal a new audit.
	f.advance(f.second, first)
	f.sp.onObserve = nil
	f.advance(f.second, first) // Curio agrees again.
	f.sp.onObserve = func(uint64, int, string) (Observation, error) { return Observation{Failed: true}, nil }
	f.advance(f.second, first) // A later disagreement requests a new audit.
	f.second.auditBatch = func(context.Context, BatchAudit) (AuditResult, error) {
		audits++
		return AuditMatch, nil
	}
	f.advance(f.second, first)
	if audits != 3 {
		t.Fatal("renewed Curio disagreement did not cause an audit")
	}

	if err := f.first.store.ScheduleBatchAudit(f.ctx, first); err != nil {
		t.Fatal(err)
	}
	var superseded time.Time
	f.second.auditBatch = func(ctx context.Context, req BatchAudit) (AuditResult, error) {
		superseded = req.NotBefore
		return AuditDatasetLost, f.first.store.ScheduleBatchAudit(ctx, first)
	}
	f.advance(f.second, first)
	f.progress([]string{"A"}, nil)
	next, err := f.first.store.claimIO(f.ctx)
	if err != nil || next.id != first {
		t.Fatalf("superseding audit not due: %+v, %v", next, err)
	}
	f.first.auditBatch = func(_ context.Context, req BatchAudit) (AuditResult, error) {
		if !req.NotBefore.After(superseded) {
			t.Fatalf("expected a newer audit than %v, got %v", superseded, req.NotBefore)
		}
		return AuditDatasetLost, nil
	}
	if err := f.first.advanceBackend(f.ctx, next); err != nil {
		t.Fatal(err)
	}
	f.progress(nil, nil)
	if got, err := f.second.Progress(f.ctx, otherPiece); err != nil || !slices.Equal(got.EstablishedProviders, []string{"A"}) {
		t.Fatalf("creation loss affected a different registered dataset: %+v, %v", got, err)
	}
	f.plan()
	f.assertTarget(f.newBatch(), alternate)
}

func TestPostgresBackendIneligibilityReleasesOnlyUnissuedBatches(t *testing.T) {
	f := newBackendTest(t)
	established := f.newBatch()
	f.establishAndAudit(f.first, established)
	issuedPiece := f.addPiece(2)
	issued := f.newBatch()
	f.advance(f.first, issued)
	frozenPiece := f.addPiece(3)
	frozen := f.newBatch()
	pause, entered, resume := f.pauseBackend()
	defer resume()
	f.sp.onPrepare = func(intent Intent) error {
		if intent.ID == frozen {
			return pause()
		}
		return nil
	}
	done := f.startBackend(f.claim(frozen), entered)
	f.setEligible(f.first, f.dataset, false)
	alternate := registerTestDataset(t, f.ctx, f.first.store, "A", 53)
	f.expirePlan(issued)
	f.advance(f.second, issued)
	f.assertTarget(issued, f.dataset)
	f.progress([]string{"A"}, nil)
	if got, err := f.second.Progress(f.ctx, issuedPiece); err != nil || !slices.Equal(got.EstablishedProviders, []string{"A"}) {
		t.Fatalf("ineligible destination lost its issued outcome: %+v, %v", got, err)
	}
	checkReleased := func() {
		t.Helper()
		if got, err := f.second.Progress(f.ctx, frozenPiece); err != nil || len(got.EstablishedProviders) != 0 || len(got.PlannedProviders) != 0 {
			t.Fatalf("disabled destination kept its old unissued reservation: %+v, %v", got, err)
		}
	}
	checkReleased()
	// No worker saw the old batch while disabled. Re-enabling the dataset
	// must not resurrect the reservation or let the old authorization escape.
	f.setEligible(f.first, alternate, false)
	f.setEligible(f.first, f.dataset, true)
	checkReleased()
	resume()
	if err := <-done; !errors.Is(err, errLostClaim) {
		t.Fatalf("disable/re-enable let old signer issue: %v", err)
	}
	f.advance(f.second, frozen)
	if len(f.sp.adds) != 2 || f.sp.adds[1].ID != issued || f.sp.adds[1].Creation.DataSetID != f.sp.dataset {
		t.Fatalf("ineligibility retargeted the issued batch or posted the frozen one: %+v", f.sp.adds)
	}
	f.setEligible(f.first, f.dataset, false)
	f.setEligible(f.first, alternate, true)
	replacement := f.newBatch()
	f.assertTarget(replacement, alternate)
	f.establishAndAudit(f.second, replacement)
	if got, err := f.second.Progress(f.ctx, frozenPiece); err != nil || !slices.Equal(got.EstablishedProviders, []string{"A"}) {
		t.Fatalf("unissued batch was not replanned on the eligible destination: %+v, %v", got, err)
	}
}

func TestPostgresBackendFreezeRereadsWritableDatasetAfterSwitch(t *testing.T) {
	f := newBackendTest(t)
	key := f.holdPlanningKey(f.piece)
	done := make(chan error, 1)
	go func() {
		_, err := f.first.freezeOne(f.ctx)
		done <- err
	}()
	f.waitForBlockedTransaction(key, done)

	// Candidate selection saw the old registration before the switch.
	f.setEligible(f.second, f.dataset, false)
	successor := registerTestDataset(t, f.ctx, f.second.store, "A", 52)
	if err := key.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var id string
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT id::text FROM storage_batches`).Scan(&id); err != nil {
		t.Fatalf("read batch frozen after the switch: %v", err)
	}
	f.assertTarget(id, successor)
	f.establishAndAudit(f.second, id)
	f.progress([]string{"A"}, nil)
}

func TestPostgresBackendCapsPendingBatchesAcrossProfiles(t *testing.T) {
	f := newBackendTest(t)
	oldest := f.newBatch()
	for j := 1; j < maxPendingBatches; j++ {
		f.addPiece(byte(j + 1))
		f.newBatch()
	}
	const indexedProfile = "test-indexed"
	indexed := seedTestDataset(t, f.ctx, f.first.store, "A", 54, indexedProfile, true)
	f.addPieceForProfile(byte(maxPendingBatches+1), indexedProfile)
	f.freeze(false)
	f.expirePlan(oldest)
	f.assertTarget(f.newBatch(), indexed)
}

func TestPostgresBackendDefersOverlappingAssignmentUntilOrphan(t *testing.T) {
	f := newBackendTest(t)
	for index := byte(2); index <= batchLimit; index++ {
		f.addPiece(index)
	}
	first := f.newBatch()
	laterPiece := f.addPiece(batchLimit + 1)
	second := f.newBatch()
	adjacentPiece := f.addPiece(batchLimit + 2)
	adjacent := f.newBatch()
	for _, id := range []string{first, second, adjacent} {
		f.advance(f.first, id)
	}
	orphan := false
	f.sp.onObserve = func(_ uint64, _ int, saved string) (Observation, error) {
		firstID := uint64(math.MaxUint64)
		switch saved {
		case hash(f.sp.dataset*100 + 1):
			if orphan {
				return Observation{Failed: true}, nil
			}
			firstID -= batchLimit - 1
		case hash(f.sp.dataset*100 + 3):
			firstID -= batchLimit
		}
		return Observation{TxHash: saved, FirstID: firstID}, nil
	}
	f.exec(`UPDATE storage_staged_sources SET observed_at = statement_timestamp() - interval '2 hours',
		retained_until = statement_timestamp() - interval '1 hour' WHERE retrieval_url = $1`, "https://a.test/piece/"+laterPiece)
	f.advance(f.second, adjacent)
	f.advance(f.first, first)
	f.advance(f.second, second)
	if got, err := f.second.Progress(f.ctx, adjacentPiece); err != nil || !slices.Equal(got.EstablishedProviders, []string{"A"}) {
		t.Fatalf("adjacent assignment did not establish protection: %+v, %v", got, err)
	}
	f.progress([]string{"A"}, nil)
	got, err := f.second.Progress(f.ctx, laterPiece)
	if err != nil || len(got.EstablishedProviders) != 0 {
		t.Fatalf("reused piece ID became current for two placements: %+v, %v", got, err)
	}
	routes, err := f.second.WitnessSources(f.ctx, laterPiece)
	if err != nil || len(routes) != 0 {
		t.Fatalf("conflicting assignment published a witness route: %v, %v", routes, err)
	}
	f.advance(f.second, first) // Initial nonce audit matches before any reorg alert.
	orphan = true
	f.advance(f.second, first)
	f.second.auditBatch = func(context.Context, BatchAudit) (AuditResult, error) { return AuditMismatch, nil }
	f.advance(f.second, first)
	f.advance(f.first, second)
	f.progress(nil, nil)
	got, err = f.second.Progress(f.ctx, laterPiece)
	if err != nil || !slices.Equal(got.EstablishedProviders, []string{"A"}) {
		t.Fatalf("nonconflicting confirmation after old orphan: %+v, %v", got, err)
	}
	routes, err = f.second.WitnessSources(f.ctx, laterPiece)
	if err != nil || !slices.Equal(routes, []string{"https://a.test/piece/" + laterPiece}) {
		t.Fatalf("confirmed assignment did not publish its witness route: %v, %v", routes, err)
	}
}

func TestPostgresExpiredLastSourceNeedsPositiveRefresh(t *testing.T) {
	f := newBackendTest(t)
	f.exec(`UPDATE storage_staged_sources SET observed_at = statement_timestamp() - interval '2 hours',
		retained_until = statement_timestamp() - interval '1 hour'`)
	f.exec(`UPDATE piece_work SET plan_after = statement_timestamp()`)
	f.plan()
	var refresh string
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT id::text FROM storage_refreshes WHERE finished_at IS NULL`).Scan(&refresh); err != nil {
		t.Fatal(err)
	}
	checkRoutes := func(expected []string) {
		t.Helper()
		routes, err := f.second.WitnessSources(f.ctx, f.piece)
		if err != nil || !slices.Equal(routes, expected) {
			t.Fatalf("witness routes = %v, %v; want %v", routes, err, expected)
		}
	}
	checkRoutes(nil)
	f.progress(nil, nil)
	if err := f.first.advanceRefresh(f.ctx, f.claim(refresh)); !errors.Is(err, errLostProviderResponse) {
		t.Fatalf("lost refresh response = %v", err)
	}
	checkRoutes(nil)
	f.progress(nil, nil)
	if err := f.second.advanceRefresh(f.ctx, f.claim(refresh)); err != nil {
		t.Fatal(err)
	}
	checkRoutes([]string{"https://a.test/piece/" + f.piece})
	f.freeze(true)
	f.progress(nil, []string{"A"})
}
