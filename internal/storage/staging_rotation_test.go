package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestPostgresCommittedPullRouteRotation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		issued bool
	}{
		{name: "before issue"},
		{name: "after issue", issued: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBackendTest(t)
			registerTestDataset(t, f.ctx, f.first.store, "B", 22)
			batch := f.newBatch()
			for range 3 {
				f.advance(f.first, batch)
			}
			f.progress([]string{"A"}, nil)
			f.exec(`UPDATE storage_staged_sources SET observed_at = statement_timestamp() - interval '2 hours',
				retained_until = statement_timestamp() - interval '1 hour'`)
			f.exec(`UPDATE piece_work SET plan_after = statement_timestamp()`)

			destination := &protectionSP{id: "B", pulls: make(map[string]PullRequest)}
			worker := func(store *Store, base string) *Worker {
				t.Helper()
				w, err := NewWorker(store, Config{Binding: f.first.binding, AuditBatch: matchBatchAudit, Providers: []Provider{
					{ID: "A", Payee: testProviderPayee("A"), RetrievalURL: base, Operations: f.sp, ReplicaEligible: true},
					{ID: "B", Payee: testProviderPayee("B"), RetrievalURL: "https://b.test/piece", Operations: destination, ReplicaEligible: true},
				}})
				if err != nil {
					t.Fatal(err)
				}
				return w
			}
			const oldBase = "https://a.test/piece"
			const newBase = "https://rotated.test/piece"
			original := worker(f.first.store, oldBase+"/")
			if planned, err := original.planOne(f.ctx); err != nil || !planned {
				t.Fatalf("committed pull plan = %v, %v", planned, err)
			}
			var id string
			if err := f.first.store.pool.QueryRow(f.ctx, `SELECT id::text FROM storage_transfers
				WHERE source_entry_id IS NOT NULL`).Scan(&id); err != nil {
				t.Fatal(err)
			}
			if tc.issued {
				if err := original.advancePull(f.ctx, f.claim(id)); !errors.Is(err, errLostProviderResponse) {
					t.Fatalf("first pull response = %v, want lost response", err)
				}
			}

			rotated := worker(f.second.store, newBase)
			if err := rotated.advancePull(f.ctx, f.claim(id)); err != nil {
				t.Fatal(err)
			}
			var issued, finished bool
			if err := f.second.store.pool.QueryRow(f.ctx, `SELECT issued_at IS NOT NULL, finished_at IS NOT NULL
				FROM storage_transfers WHERE id = $1::text::uuid`, id).Scan(&issued, &finished); err != nil {
				t.Fatal(err)
			}
			if tc.issued {
				if !issued || !finished || destination.pulls[id].SourceURL != oldBase+"/"+f.piece {
					t.Fatalf("issued pull did not finish using the original route: issued=%v finished=%v request=%+v",
						issued, finished, destination.pulls[id])
				}
			} else if issued || !finished || len(destination.pulls) != 0 {
				t.Fatalf("unissued pull survived route rotation: issued=%v finished=%v requests=%v",
					issued, finished, destination.pulls)
			}
		})
	}
}

type routeRecoverySP struct {
	protectionSP
	failedRoute string
}

func (sp *routeRecoverySP) Pull(_ context.Context, req PullRequest) (PullResult, error) {
	sp.failedRoute = req.SourceURL
	return PullResult{DefinitiveFailure: true}, nil
}

func (*routeRecoverySP) Refresh(_ context.Context, req RefreshRequest) (RefreshResult, error) {
	return RefreshResult{RetainedUntil: req.RetainUntil}, nil
}

func TestPostgresCommittedPullFailureDoesNotStrandProtection(t *testing.T) {
	for _, rotate := range []bool{false, true} {
		name := "refresh expired local copy"
		if rotate {
			name = "retry at rotated route"
		}
		t.Run(name, func(t *testing.T) {
			f := newBackendTest(t)
			registerTestDataset(t, f.ctx, f.first.store, "B", 22)
			batch := f.newBatch()
			for range 3 {
				f.advance(f.first, batch)
			}
			// A's committed route is the only immediately usable source. B's
			// parked copy can only be used after a positive retention renewal.
			f.exec(`UPDATE storage_staged_sources SET unavailable_at = statement_timestamp()`)
			now := time.Now()
			if err := f.first.store.begin(f.ctx, func(tx pgx.Tx) error {
				return f.first.store.RecordStagedSources(f.ctx, tx, []StagedSource{{
					PieceCID: testPieceBytes(t, f.piece), ProviderID: "B", AccessMode: PublicSource,
					RetrievalURL: "https://b.test/piece/" + f.piece,
					ObservedAt:   now.Add(-2 * time.Hour), RetainedUntil: now.Add(-time.Hour),
				}})
			}); err != nil {
				t.Fatal(err)
			}
			f.exec(`UPDATE storage_staged_sources SET staged_at = statement_timestamp() - interval '30 seconds'`)
			destination := &routeRecoverySP{protectionSP: protectionSP{id: "B", dataset: 22}}
			worker := func(store *Store, base string) *Worker {
				t.Helper()
				w, err := NewWorker(store, Config{Binding: f.first.binding, AuditBatch: matchBatchAudit, Providers: []Provider{
					{ID: "A", Payee: testProviderPayee("A"), RetrievalURL: base, Operations: f.sp, ReplicaEligible: true},
					{ID: "B", Payee: testProviderPayee("B"), Operations: destination, ReplicaEligible: true},
				}})
				if err != nil {
					t.Fatal(err)
				}
				return w
			}
			plan := func(w *Worker) {
				t.Helper()
				f.exec(`UPDATE piece_work SET plan_after = statement_timestamp()`)
				if planned, err := w.planOne(f.ctx); err != nil || !planned {
					t.Fatalf("planOne = %t, %v", planned, err)
				}
			}
			const oldBase = "https://a.test/piece"
			const newBase = "https://rotated.test/piece"
			first := worker(f.first.store, oldBase)
			plan(first)
			var pull string
			if err := f.first.store.pool.QueryRow(f.ctx, `SELECT id::text FROM storage_transfers`).Scan(&pull); err != nil {
				t.Fatal(err)
			}
			if err := first.advancePull(f.ctx, f.claim(pull)); err != nil {
				t.Fatal(err)
			}
			if destination.failedRoute != oldBase+"/"+f.piece {
				t.Fatalf("initial pull never attempted the old route: %q", destination.failedRoute)
			}

			if rotate {
				replica := worker(f.second.store, newBase)
				plan(replica)
				var retry string
				if err := replica.store.pool.QueryRow(f.ctx, `SELECT id::text FROM storage_transfers
					WHERE finished_at IS NULL`).Scan(&retry); err != nil {
					t.Fatal(err)
				}
				if err := replica.advancePull(f.ctx, f.claim(retry)); err != nil || destination.failedRoute != newBase+"/"+f.piece {
					t.Fatalf("new route excluded by old pull failure: %q, %v", destination.failedRoute, err)
				}
			}

			plan(first)
			var refresh string
			if err := first.store.pool.QueryRow(f.ctx, `SELECT r.id::text FROM storage_refreshes r
				JOIN storage_staged_sources s ON s.id = r.source_id WHERE r.finished_at IS NULL AND s.provider_id = 'B'`).
				Scan(&refresh); err != nil {
				t.Fatalf("failed committed route prevented renewal of expired local copy: %v", err)
			}
			if err := first.advanceRefresh(f.ctx, f.claim(refresh)); err != nil {
				t.Fatal(err)
			}
			if frozen, err := first.freezeOne(f.ctx); err != nil || !frozen {
				t.Fatalf("renewed local evidence did not recover B's protection: %t, %v", frozen, err)
			}
			var fresh string
			if err := first.store.pool.QueryRow(f.ctx, `SELECT b.id::text FROM storage_batches b
				JOIN storage_datasets d ON d.id = b.dataset_id WHERE d.provider_id = 'B'`).Scan(&fresh); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				f.advance(first, fresh)
			}
			f.progress([]string{"A", "B"}, nil)
		})
	}
}
