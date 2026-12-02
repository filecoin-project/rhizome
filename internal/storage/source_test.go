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

func TestPostgresWitnessSourcesRankCurrentDistinctRoutes(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	if err := postgres.Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	first, second := New(pools[0]), New(pools[1])
	cid := testPiece(t, 1)
	now := time.Now().UTC().Truncate(time.Second)
	record := func(store *Store, sources []StagedSource) {
		t.Helper()
		if err := store.begin(ctx, func(tx pgx.Tx) error {
			return store.RecordStagedSources(ctx, tx, sources)
		}); err != nil {
			t.Fatal(err)
		}
	}

	const best = "https://best.test/piece"
	sources := []StagedSource{
		testPublicSource(cid, "A", "A-live", best, now, now.Add(3*time.Hour)),
		testPublicSource(cid, "B", "B-live", best, now, now.Add(2*time.Hour)),
		testPublicSource(cid, "expired", "expired-live", "https://expired.test/piece", now.Add(-time.Hour), now.Add(-time.Minute)),
	}
	want := []string{best}
	for i := 1; i <= 8; i++ {
		id := fmt.Sprintf("fallback-%d", i)
		route := "https://" + id + ".test/piece"
		sources = append(sources, testPublicSource(cid, id, id+"-live", route, now, now.Add(time.Duration(10-i)*time.Minute)))
		if i < 8 {
			want = append(want, route)
		}
	}
	restricted := testPublicSource(cid, "A", "A-live", "https://restricted.test/piece", now, now.Add(4*time.Hour))
	restricted.AccessMode, restricted.AccessScope = RestrictedSource, "tenant-a"
	rebound := testPublicSource(cid, "A", "A-old", "https://old.test/piece", now, now.Add(4*time.Hour))
	record(first, []StagedSource{restricted, rebound})
	record(first, sources)
	// A delayed observation with a longer guarantee must not replace the
	// newer route or increase its known retention.
	record(second, []StagedSource{testPublicSource(cid, "fallback-2", "fallback-2-live", "https://stale.test/piece",
		now.Add(-time.Minute), now.Add(4*time.Hour))})
	reader := &Worker{store: second}
	for _, source := range sources {
		reader.providerIDs = append(reader.providerIDs, source.ProviderID)
		reader.providerScopes = append(reader.providerScopes, source.ProviderScope)
		reader.routeBases = append(reader.routeBases, "")
	}
	got, err := reader.WitnessSources(ctx, cid)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("witness routes = %v, %v; want %v", got, err, want)
	}
}

func testPublicSource(cid, provider, scope, route string, observed, retained time.Time) StagedSource {
	return StagedSource{
		PieceCID: cid, ProviderID: provider, ProviderScope: scope, RetrievalURL: route, AccessMode: PublicSource,
		ObservedAt: observed, RetainedUntil: retained,
	}
}

func TestPostgresSourceGuaranteeAtObservationAndLossBoundaries(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	if err := postgres.Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	writer, reader := New(pools[0]), pools[1]
	cid := testPiece(t, 1)
	now := time.Now().UTC().Truncate(time.Second)
	const (
		originalRoute = "https://original.test/piece"
		tiedRoute     = "https://tied.test/piece"
		newerRoute    = "https://newer.test/piece"
		freshRoute    = "https://fresh.test/piece"
	)
	record := func(route string, observed, retained time.Time) {
		t.Helper()
		if err := writer.begin(ctx, func(tx pgx.Tx) error {
			return writer.RecordStagedSources(ctx, tx, []StagedSource{
				testPublicSource(cid, "A", "test-A", route, observed, retained),
			})
		}); err != nil {
			t.Fatal(err)
		}
	}
	assertSource := func(wantRoute string, wantObserved, wantRetained time.Time, wantLoss *time.Time) {
		t.Helper()
		var route string
		var observed, retained time.Time
		var loss *time.Time
		if err := reader.QueryRow(ctx, `SELECT retrieval_url, observed_at, retained_until, unavailable_at
			FROM storage_staged_sources`).Scan(&route, &observed, &retained, &loss); err != nil {
			t.Fatal(err)
		}
		lossMatches := loss == nil && wantLoss == nil || loss != nil && wantLoss != nil && loss.Equal(*wantLoss)
		if route != wantRoute || !observed.Equal(wantObserved) || !retained.Equal(wantRetained) || !lossMatches {
			t.Fatalf("source = (%q, %v, %v, %v); want (%q, %v, %v, %v)",
				route, observed, retained, loss, wantRoute, wantObserved, wantRetained, wantLoss)
		}
	}

	short, long := now.Add(5*time.Minute), now.Add(10*time.Minute)
	const subMicrosecond = 400 * time.Nanosecond
	record(originalRoute, now, short)
	record(tiedRoute, now.Add(subMicrosecond), long)
	assertSource(originalRoute, now, long, nil)

	newerAt := now.Add(time.Microsecond)
	record(newerRoute, newerAt, short)
	assertSource(newerRoute, newerAt, long, nil)

	lostAt := newerAt.Add(time.Microsecond)
	if _, err := writer.pool.Exec(ctx, `UPDATE storage_staged_sources SET unavailable_at = $1`, lostAt); err != nil {
		t.Fatal(err)
	}
	// An observation that ties the source cannot extend a lost guarantee,
	// and a strictly newer observation must still be later than the loss.
	record(tiedRoute, newerAt.Add(subMicrosecond), long.Add(time.Minute))
	assertSource(newerRoute, newerAt, long, &lostAt)
	record(tiedRoute, lostAt.Add(subMicrosecond), long.Add(time.Minute))
	assertSource(newerRoute, newerAt, long, &lostAt)

	freshAt := lostAt.Add(time.Microsecond)
	record(freshRoute, freshAt, short)
	assertSource(freshRoute, freshAt, short, nil)
}

func TestPostgresStagedSourceCurrentGuaranteeVetoesAcceptance(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	if err := postgres.Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	writer, acceptor := New(pools[0]), New(pools[1])
	now := time.Now().UTC().Truncate(time.Microsecond)
	for i, lost := range []bool{false, true} {
		name := "newer guarantee is too short"
		if lost {
			name = "newer loss supersedes witness-ready observation"
		}
		t.Run(name, func(t *testing.T) {
			cid := testPiece(t, byte(i+1))
			stale := testPublicSource(cid, "A", "scope-a", "https://a.test/piece/"+cid, now, now.Add(time.Hour))
			current := stale
			current.ObservedAt = now.Add(time.Microsecond)
			current.RetainedUntil = now.Add(time.Minute)
			if err := writer.begin(ctx, func(tx pgx.Tx) error {
				return writer.RecordStagedSources(ctx, tx, []StagedSource{current})
			}); err != nil {
				t.Fatal(err)
			}
			if lost {
				if _, err := writer.pool.Exec(ctx, `UPDATE storage_staged_sources SET unavailable_at = $1 WHERE retrieval_url = $2`,
					current.ObservedAt.Add(time.Microsecond), current.RetrievalURL); err != nil {
					t.Fatal(err)
				}
			}
			accept := func(observation StagedSource) error {
				return acceptor.begin(ctx, func(tx pgx.Tx) error {
					if err := acceptor.LockProtection(ctx, tx, []string{cid}, placementprofile.Standard); err != nil {
						return err
					}
					return acceptor.AcceptStagedSources(ctx, tx, []StagedSource{observation}, now.Add(30*time.Minute))
				})
			}
			if err := accept(stale); !errors.Is(err, ErrStagedSourceUnavailable) {
				t.Fatalf("accept using stale observation: %v", err)
			}
			fresh := stale
			fresh.ObservedAt = now.Add(3 * time.Microsecond)
			if err := accept(fresh); err != nil {
				t.Fatalf("accept using fresh qualifying guarantee: %v", err)
			}
		})
	}
}

func TestPostgresStagedSourceWakeSurvivesWriterAndDoesNotGrantAccess(t *testing.T) {
	f := newBackendTest(t)
	writer := f.first.store
	const otherProfile = "indexed" // Future profile: Storage keys are independent of current admission support.
	if err := writer.begin(f.ctx, func(tx pgx.Tx) error {
		return writer.LockProtection(f.ctx, tx, []string{f.piece}, otherProfile)
	}); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE piece_work SET plan_after = NULL`)
	f.exec(`UPDATE storage_staged_sources SET unavailable_at = statement_timestamp(), wake_due = false`)
	now := time.Now()
	source := testPublicSource(f.piece, "A", "scope-a", "https://private.test/piece/"+f.piece, now, now.Add(time.Hour))
	source.AccessMode, source.AccessScope = RestrictedSource, "tenant-a"
	if err := writer.begin(f.ctx, func(tx pgx.Tx) error {
		return writer.RecordStagedSources(f.ctx, tx, []StagedSource{source})
	}); err != nil {
		t.Fatal(err)
	}
	// No planner key was directly woken by the source writer. Another
	// replica consumes its durable marker and can now reconcile both profiles.
	if planned, err := f.second.planOne(f.ctx); err != nil || planned {
		t.Fatalf("planning should remain asleep until fanout: %v, %v", planned, err)
	}
	if woke, err := f.second.wakeOneSource(f.ctx); err != nil || !woke {
		t.Fatalf("takeover source fanout: %v, %v", woke, err)
	}
	for range 2 {
		if planned, err := f.second.planOne(f.ctx); err != nil || !planned {
			t.Fatalf("one profile missed the source wake: %v, %v", planned, err)
		}
	}
	if got, err := f.second.Progress(f.ctx, f.piece); err != nil || len(got.PlannedProviders) != 0 {
		t.Fatalf("restricted copy satisfied public demand: %+v, %v", got, err)
	}
}

func TestPostgresStagedSourceLossVetoesFirstPullIssue(t *testing.T) {
	f := newBackendTest(t)
	registerTestDataset(t, f.ctx, f.first.store, f.first.binding, "B", "scope-b", 22)
	destination := &controlledPullSP{pull: func(_ context.Context, req PullRequest) (PullResult, error) {
		t.Errorf("issued pull against a lost source: %+v", req)
		return PullResult{DefinitiveFailure: true}, nil
	}}
	w, err := NewWorker(f.second.store, Config{
		Binding: f.first.binding, Assessment: testAssessment("A", "B"),
		Providers: []Provider{
			{ID: "A", Scope: "scope-a", Operations: f.sp},
			{ID: "B", Scope: "scope-b", Operations: destination},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE piece_work SET plan_after = statement_timestamp()`)
	if planned, err := w.planOne(f.ctx); err != nil || !planned {
		t.Fatalf("plan staged pull: %v, %v", planned, err)
	}
	var id string
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT id::text FROM storage_transfers WHERE source_id IS NOT NULL`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE storage_staged_sources SET unavailable_at = statement_timestamp(), wake_due = true`)
	if err := w.advancePull(f.ctx, f.claim(id)); err != nil {
		t.Fatal(err)
	}
	var vetoed bool
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT p.state = 'canceled' AND t.issued_at IS NULL AND t.finished_at IS NOT NULL
		FROM storage_transfers t JOIN storage_placements p ON p.id = t.placement_id WHERE t.id = $1::text::uuid`, id).
		Scan(&vetoed); err != nil || !vetoed {
		t.Fatalf("unissued pull survived confirmed source loss: vetoed=%v, %v", vetoed, err)
	}
}

type scriptedRefreshSP struct {
	protectionSP
	refreshResult func(context.Context, RefreshRequest) (RefreshResult, error)
}

func (p *scriptedRefreshSP) Refresh(ctx context.Context, req RefreshRequest) (RefreshResult, error) {
	return p.refreshResult(ctx, req)
}

func TestPostgresRefreshUnknownAndLateLossPreserveCurrentSource(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	if err := postgres.Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	first, second := New(pools[0]), New(pools[1])
	cid := testPiece(t, 2)
	now := time.Now().UTC().Truncate(time.Second)
	initial := testPublicSource(cid, "A", "test-A", "https://initial.test/piece", now, now.Add(5*time.Minute))
	binding := Binding{ChainID: 314159, FWSS: fmt.Sprintf("0x%040x", 1), Verifier: fmt.Sprintf("0x%040x", 2),
		FilecoinPay: fmt.Sprintf("0x%040x", 3), Payer: fmt.Sprintf("0x%040x", 4)}
	installTestDeployment(t, ctx, pools[0], binding)
	const admission = "00000000-0000-4000-8000-000000000001"
	if err := first.begin(ctx, func(tx pgx.Tx) error {
		if err := first.LockProtection(ctx, tx, []string{cid}, placementprofile.Standard); err != nil {
			return err
		}
		if err := first.RecordStagedSources(ctx, tx, []StagedSource{initial}); err != nil {
			return err
		}
		return setTestDemand(t, ctx, first, tx, binding, admission, []string{cid})
	}); err != nil {
		t.Fatal(err)
	}

	var original RefreshRequest
	var calls int
	fresh := initial
	fresh.RetrievalURL = "https://fresh.test/piece"
	fresh.RetainedUntil = initial.RetainedUntil.Add(time.Minute)
	operations := &scriptedRefreshSP{refreshResult: func(ctx context.Context, req RefreshRequest) (RefreshResult, error) {
		calls++
		if calls == 1 {
			original = req
			return RefreshResult{}, errLostProviderResponse
		}
		if req != original {
			return RefreshResult{}, fmt.Errorf("replay changed exact refresh: got %+v, want %+v", req, original)
		}
		if calls == 2 {
			return RefreshResult{}, nil // Unknown, not a retention guarantee.
		}
		// Simulate resubmission taking time while a different replica accepts
		// newer attributed evidence. The old result must not remove it.
		if err := first.begin(ctx, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT issued_at + interval '1 microsecond' FROM storage_refreshes WHERE id = $1::text::uuid`, req.ID).
				Scan(&fresh.ObservedAt); err != nil {
				return err
			}
			return first.RecordStagedSources(ctx, tx, []StagedSource{fresh})
		}); err != nil {
			return RefreshResult{}, err
		}
		return RefreshResult{DefinitiveFailure: true}, nil
	}}
	cfg := Config{
		Binding:    binding,
		Assessment: testAssessment("A"),
		Providers:  []Provider{{ID: "A", Scope: "test-A", Operations: operations}},
	}
	worker, err := NewWorker(first, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if planned, err := worker.planOne(ctx); err != nil || !planned {
		t.Fatalf("staging refresh was not planned: %t, %v", planned, err)
	}
	claim, err := first.claimIO(ctx)
	if err != nil || claim.kind != "refresh" {
		t.Fatalf("claim initial refresh: %+v, %v", claim, err)
	}
	if err := worker.advanceRefresh(ctx, claim); !errors.Is(err, errLostProviderResponse) {
		t.Fatalf("lost refresh response: %v", err)
	}

	replica, err := NewWorker(second, cfg)
	if err != nil {
		t.Fatal(err)
	}
	retry := func() {
		t.Helper()
		// Skip waiting for lease expiry or retry backoff.
		if _, err := second.pool.Exec(ctx, `UPDATE storage_io SET lease_until = NULL, due_at = statement_timestamp()
			WHERE id = $1::text::uuid`, claim.id); err != nil {
			t.Fatal(err)
		}
		next, err := second.claimIO(ctx)
		if err != nil || next.id != claim.id {
			t.Fatalf("reclaim exact refresh: %+v, %v", next, err)
		}
		if err := replica.advanceRefresh(ctx, next); err != nil {
			t.Fatal(err)
		}
	}
	retry()
	var retained time.Time
	var retryScheduled bool
	if err := second.pool.QueryRow(ctx, `SELECT s.retained_until, r.finished_at IS NULL AND w.due_at IS NOT NULL AND w.lease_until IS NULL
		FROM storage_refreshes r JOIN storage_staged_sources s ON s.id = r.source_id JOIN storage_io w ON w.id = r.id
		WHERE r.id = $1::text::uuid`, claim.id).
		Scan(&retained, &retryScheduled); err != nil || !retryScheduled || !retained.Equal(initial.RetainedUntil) {
		t.Fatalf("unknown refresh: retained=%s retry scheduled=%t, %v", retained, retryScheduled, err)
	}

	retry()
	got, err := replica.WitnessSources(ctx, cid)
	if err != nil || !slices.Equal(got, []string{fresh.RetrievalURL}) {
		t.Fatalf("late failure hid newer witness route: %v, %v", got, err)
	}
	var failed bool
	if err := second.pool.QueryRow(ctx, `SELECT failed AND finished_at IS NOT NULL FROM storage_refreshes WHERE id = $1::text::uuid`, claim.id).
		Scan(&failed); err != nil || !failed {
		t.Fatalf("exact refresh failure not recorded: %t, %v", failed, err)
	}
}
