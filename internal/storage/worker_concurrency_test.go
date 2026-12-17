package storage

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/jackc/pgx/v5"
)

type controlledPullSP struct {
	protectionSP
	pull func(context.Context, PullRequest) (PullResult, error)
}

func (p *controlledPullSP) Pull(ctx context.Context, req PullRequest) (PullResult, error) {
	return p.pull(ctx, req)
}

func TestPostgresWorkerPlansWhilePullBlocksAndFencesTakeover(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	if err := postgres.Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	left, right := New(pools[0]), New(pools[1])
	binding := Binding{ChainID: 314159, FWSS: fmt.Sprintf("0x%040x", 1), Verifier: fmt.Sprintf("0x%040x", 2),
		FilecoinPay: fmt.Sprintf("0x%040x", 3), Payer: fmt.Sprintf("0x%040x", 4)}
	installTestDeployment(t, ctx, pools[0], binding)
	if err := left.begin(ctx, func(tx pgx.Tx) error { return left.InstallBinding(ctx, tx, binding) }); err != nil {
		t.Fatal(err)
	}
	datasetID := registerTestDataset(t, ctx, left, "B", 22)

	now := time.Now()
	retainedUntil := now.Add(time.Hour)
	accept := func(index int, cid, providerID string) {
		t.Helper()
		key := testPieceBytes(t, cid)
		if err := right.begin(ctx, func(tx pgx.Tx) error {
			if err := right.ScheduleProtection(ctx, tx, [][]byte{key}, placementprofile.Standard); err != nil {
				return err
			}
			if err := right.RecordStagedSources(ctx, tx, []StagedSource{{
				PieceCID: key, ProviderID: providerID, AccessMode: PublicSource,
				RetrievalURL: "https://source.test/piece/" + cid,
				ObservedAt:   now, RetainedUntil: retainedUntil,
			}}); err != nil {
				return err
			}
			return setTestDemand(t, ctx, right, tx, binding, fmt.Sprintf("00000000-0000-4000-8000-%012d", index+1), []string{cid})
		}); err != nil {
			t.Fatal(err)
		}
	}
	resultFor := func(req PullRequest, reference string) PullResult {
		return PullResult{PieceCID: req.PieceCID, StagingReference: reference,
			RetrievalURL: "https://b.test/piece/" + req.PieceCID, RetainedUntil: retainedUntil}
	}
	entered := make(chan PullRequest, 1)
	release, returned := make(chan struct{}), make(chan struct{})
	held := &controlledPullSP{protectionSP: protectionSP{id: "B"}, pull: func(ctx context.Context, req PullRequest) (PullResult, error) {
		entered <- req
		select {
		case <-ctx.Done():
			return PullResult{}, ctx.Err()
		case <-release:
		}
		if err := ctx.Err(); err != nil {
			return PullResult{}, err
		}
		close(returned)
		return resultFor(req, "stale"), nil
	}}
	cfg := Config{Binding: binding, Assessment: testAssessment("B"), AuditBatch: matchBatchAudit, Providers: []Provider{
		{ID: "B", Payee: testProviderPayee("B"), Operations: held},
		{ID: "A", Payee: testProviderPayee("A"), Operations: new(protectionSP)},
	}}
	worker, err := NewWorker(left, cfg)
	if err != nil {
		t.Fatal(err)
	}
	first := testPiece(t, 1)
	accept(0, first, "A")
	claimCtx, stopClaims := context.WithCancel(ctx)
	drainCtx, stopDrain := context.WithCancel(ctx)
	done := make(chan struct{})
	var runErr error
	go func() {
		runErr = worker.Run(claimCtx, drainCtx)
		close(done)
	}()
	defer func() {
		stopClaims()
		stopDrain()
		<-done
	}()

	var original PullRequest
	select {
	case original = <-entered:
		if original.PieceCID != first {
			t.Fatalf("blocked the wrong pull: %s", original.PieceCID)
		}
	case <-done:
		t.Fatalf("storage stopped before running the pull: %v", runErr)
	case <-ctx.Done():
		t.Fatal("storage never ran the pull")
	}

	// Plan and freeze a different accepted piece while the first pull is blocked.
	accept(1, testPiece(t, 2), "B")
	waitCtx, cancelWait := context.WithTimeout(ctx, 3*time.Second)
	defer cancelWait()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	var batchID string
	for {
		err := right.pool.QueryRow(waitCtx, `SELECT id::text FROM storage_batches
			WHERE dataset_id = $1::text::uuid`, datasetID).Scan(&batchID)
		if err == nil {
			break
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("waiting for planning and freezing during a blocked pull: %v", err)
		}
		select {
		case <-poll.C:
		case <-waitCtx.Done():
			t.Fatal("unrelated SQL work did not finish during the blocked pull")
		}
	}

	stopClaims()
	select {
	case <-done:
		t.Fatalf("storage stopped before its leased pull drained: %v", runErr)
	default:
	}
	// Simulate lease expiry instead of waiting for the clock. Hold the new
	// generation live while releasing the original external response.
	if _, err := right.pool.Exec(ctx, `UPDATE storage_io SET lease_until = clock_timestamp() - interval '1 minute'
		WHERE id = $1::text::uuid`, original.ID); err != nil {
		t.Fatal(err)
	}
	claim, err := right.claimIO(ctx)
	if err != nil || claim.id != original.ID || claim.kind != "pull" || claim.generation != 2 {
		t.Fatalf("takeover did not claim the original pull: %+v, %v", claim, err)
	}
	close(release)
	select {
	case <-done:
		if runErr != nil {
			t.Fatal(runErr)
		}
	case <-ctx.Done():
		t.Fatal("storage did not stop after the leased pull drained")
	}
	select {
	case <-returned:
	default:
		t.Fatal("stopping claims canceled the provider call instead of draining it")
	}

	var untouched, queued bool
	if err := right.pool.QueryRow(ctx, `SELECT t.finished_at IS NULL AND
		w.generation = $2 AND w.lease_until > clock_timestamp() AND
		NOT EXISTS (SELECT 1 FROM storage_staged_sources WHERE reference = 'stale'),
		EXISTS (SELECT 1 FROM storage_io WHERE id = $3::text::uuid AND kind = 'backend'
			AND generation = 0 AND lease_until IS NULL AND due_at <= clock_timestamp())
		FROM storage_transfers t JOIN storage_io w USING (id) WHERE t.id = $1::text::uuid`, original.ID, claim.generation, batchID).
		Scan(&untouched, &queued); err != nil || !untouched || !queued {
		t.Fatalf("stale pull must leave the new lease untouched and the backend operation unclaimed: untouched=%t queued=%t, %v", untouched, queued, err)
	}

	// Issued work remains recoverable even after the destination loses eligibility.
	if _, err := right.pool.Exec(ctx, `UPDATE storage_datasets SET eligible = false WHERE id = $1::text::uuid`, datasetID); err != nil {
		t.Fatal(err)
	}
	cfg.Providers[0].Operations = &controlledPullSP{protectionSP: protectionSP{id: "B"}, pull: func(_ context.Context, req PullRequest) (PullResult, error) {
		if req != original {
			return PullResult{}, errors.New("takeover changed the issued pull request")
		}
		return resultFor(req, "recovered"), nil
	}}
	replica, err := NewWorker(right, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := replica.advancePull(ctx, claim); err != nil {
		t.Fatal(err)
	}
	var recovered bool
	if err := right.pool.QueryRow(ctx, `SELECT t.finished_at IS NOT NULL AND w.lease_until IS NULL
		AND EXISTS (SELECT 1 FROM storage_staged_sources s WHERE s.piece_cid = t.piece_cid
			AND s.provider_id = t.provider_id AND s.reference = 'recovered')
		FROM storage_transfers t JOIN storage_io w USING (id)
		WHERE t.id = $1::text::uuid`, original.ID).Scan(&recovered); err != nil || !recovered {
		t.Fatalf("takeover did not commit the recovered pull: %t, %v", recovered, err)
	}
}

func TestPostgresPullIssueRequiresLockedDestination(t *testing.T) {
	f := newBackendTest(t)
	first := registerTestDataset(t, f.ctx, f.first.store, "B", 22)
	second := registerTestDataset(t, f.ctx, f.first.store, "B", 23)
	f.exec(`UPDATE storage_datasets SET eligible = false WHERE id = $1::text::uuid`, second)
	var pulls []PullRequest
	destination := &controlledPullSP{pull: func(_ context.Context, req PullRequest) (PullResult, error) {
		pulls = append(pulls, req)
		return PullResult{PieceCID: req.PieceCID, StagingReference: req.ID,
			RetrievalURL: "https://b.test/piece/" + req.PieceCID, RetainedUntil: time.Now().Add(time.Hour)}, nil
	}}
	w, err := NewWorker(f.second.store, Config{Binding: f.first.binding, Assessment: testAssessment("B"), AuditBatch: matchBatchAudit,
		Providers: []Provider{
			{ID: "A", Payee: testProviderPayee("A"), Operations: f.sp},
			{ID: "B", Payee: testProviderPayee("B"), Operations: destination},
		}})
	if err != nil {
		t.Fatal(err)
	}
	planPull := func() ioClaim {
		t.Helper()
		f.exec(`UPDATE piece_work SET plan_after = statement_timestamp()`)
		if planned, err := w.planOne(f.ctx); err != nil || !planned {
			t.Fatalf("plan pull = %t, %v", planned, err)
		}
		var id string
		if err := w.store.pool.QueryRow(f.ctx, `SELECT id::text FROM storage_transfers WHERE finished_at IS NULL`).
			Scan(&id); err != nil {
			t.Fatal(err)
		}
		return f.claim(id)
	}
	original := planPull()

	// The first issue sees only the old destination, then blocks taking
	// its share lock. Committing the swap also makes the other row visible
	// to the fresh recheck, without it ever having been locked for issue.
	tx, err := f.first.store.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if _, err := tx.Exec(f.ctx, `UPDATE storage_datasets SET eligible = (id = $2::text::uuid)
		WHERE id IN ($1::text::uuid, $2::text::uuid)`, first, second); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- w.advancePull(f.ctx, original) }()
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
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("pull did not wait for the initially eligible destination: %v", err)
		case <-ticker.C:
		case <-wait.Done():
			t.Fatal(wait.Err())
		}
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var canceled bool
	if err := w.store.pool.QueryRow(f.ctx, `SELECT issued_at IS NULL AND finished_at IS NOT NULL
		FROM storage_transfers WHERE id = $1::text::uuid`,
		original.id).Scan(&canceled); err != nil || !canceled || len(pulls) != 0 {
		t.Fatalf("unlocked destination authorized first issue: canceled=%t, pulls=%+v, err=%v", canceled, pulls, err)
	}

	retry := planPull()
	if err := w.advancePull(f.ctx, retry); err != nil {
		t.Fatal(err)
	}
	want := PullRequest{ID: retry.id, PieceCID: f.piece, ByteLimit: 127, SourceURL: "https://a.test/piece/" + f.piece}
	if !slices.Equal(pulls, []PullRequest{want}) {
		t.Fatalf("fresh pull with the newly eligible destination: got %+v, want %+v", pulls, want)
	}
}
