package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/jackc/pgx/v5"
)

type backendTestSP struct {
	protectionSP
	onSubmit  func(context.Context, []byte, *Inclusion) (string, error)
	onObserve func(Intent, string, *Inclusion) (Observation, error)
	onCreation func(Intent, string, *Inclusion) (Observation, error)
}

func (p *backendTestSP) Submit(ctx context.Context, req []byte, creation *Inclusion) (string, error) {
	if creation != nil && p.onSubmit != nil {
		return p.onSubmit(ctx, req, creation)
	}
	return p.protectionSP.Submit(ctx, req, creation)
}

func (p *backendTestSP) Observe(ctx context.Context, req []byte, status string, previous *Inclusion) (Observation, error) {
	var intent Intent
	if err := json.Unmarshal(req, &intent); err != nil {
		return Observation{}, err
	}
	if intent.Creation != nil && p.onObserve != nil {
		return p.onObserve(intent, status, previous)
	}
	if intent.Creation == nil && p.onCreation != nil {
		return p.onCreation(intent, status, previous)
	}
	return p.protectionSP.Observe(ctx, req, status, previous)
}

type backendTest struct {
	t       *testing.T
	ctx     context.Context
	first   *Worker
	second  *Worker
	sp      *backendTestSP
	piece   string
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
	cfg := Config{Binding: binding, Assessment: testAssessment("A"), Providers: []Provider{
		{ID: "A", Scope: "scope-a", RetrievalURL: "https://a.test/piece", Operations: sp},
	}}
	first, err := NewWorker(New(pools[0]), cfg)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewWorker(New(pools[1]), cfg)
	if err != nil {
		t.Fatal(err)
	}
	f := &backendTest{t: t, ctx: ctx, first: first, second: second, sp: sp}
	f.piece = f.addPiece(1)
	f.freeze(true)
	var create string
	if err := second.store.pool.QueryRow(ctx, `SELECT current_id::text FROM storage_dataset_slots WHERE provider_id = 'A'`).Scan(&create); err != nil {
		t.Fatal(err)
	}
	for range 3 { // Prepare, submit, then observe an inclusion without depth.
		f.advance(first, create)
	}
	f.freeze(false)
	f.advance(second, create) // Creation reaches depth after takeover.
	return f
}

func (f *backendTest) addPiece(index byte) string {
	f.t.Helper()
	key := testPiece(f.t, index)
	now := time.Now()
	store := f.first.store
	if err := store.begin(f.ctx, func(tx pgx.Tx) error {
		if err := store.LockPieces(f.ctx, tx, []string{key}); err != nil {
			return err
		}
		if err := store.RecordStagedSources(f.ctx, tx, []StagedSource{{PieceCID: key, ProviderID: "A", RetrievalURL: "https://a.test/piece/" + key,
			ObservedAt: now, RetainedUntil: now.Add(time.Hour)}}); err != nil {
			return err
		}
		return store.ApplyInterests(f.ctx, tx, []Interest{{AdmissionID: "00000000-0000-4000-8000-000000000001", EntryIndex: int(index), PieceCID: key, Protect: true}})
	}); err != nil {
		f.t.Fatal(err)
	}
	f.plan()
	return key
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
	f.freeze(true)
	var id string
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT id::text FROM storage_backend_operations
		WHERE kind = 'add' ORDER BY frozen_at DESC LIMIT 1`).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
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
	f.exec(`UPDATE storage_backend_operations SET plan_until = statement_timestamp() - interval '1 second' WHERE id = $1::text::uuid`, id)
	f.advance(f.second, id)
}

func (f *backendTest) allowRetry(id string) {
	f.t.Helper()
	f.exec(`UPDATE storage_backend_operations SET retry_after = statement_timestamp() - interval '1 second' WHERE id = $1::text::uuid`, id)
	f.exec(`UPDATE storage_pieces SET plan_after = statement_timestamp()`)
	f.plan()
}

func TestPostgresBackendLostStatusReplansWithoutResubmitting(t *testing.T) {
	f := newBackendTest(t)
	f.sp.loseNextAdd = true
	first := f.newBatch()
	f.advance(f.first, first)
	if err := f.first.advanceBackend(f.ctx, f.claim(first)); !errors.Is(err, errLostProviderResponse) {
		t.Fatalf("lost first POST: %v", err)
	}
	f.advance(f.second, first) // Before the budget ends, do not POST or observe.
	f.progress(nil, []string{"A"})
	f.expirePlan(first)
	f.progress(nil, nil)
	f.plan() // The retirement wakes the piece, but the cooldown still applies.
	f.freeze(false)
	f.allowRetry(first)
	second := f.newBatch()
	f.advance(f.second, second)
	f.advance(f.first, second)
	f.advance(f.second, second)
	f.progress([]string{"A"}, nil)
	if len(f.sp.adds) != 2 || f.sp.adds[0].ID != first || f.sp.adds[1].ID != second || f.sp.adds[0].Nonce == f.sp.adds[1].Nonce {
		t.Fatalf("replacement did not use a distinct authorization: %+v", f.sp.adds)
	}
	var exact bool
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT a.id <> b.id AND a.source_id = b.source_id
		FROM storage_batch_entries x JOIN storage_placements a ON a.id = x.placement_id
		CROSS JOIN storage_batch_entries y JOIN storage_placements b ON b.id = y.placement_id
		WHERE x.batch_id = $1::text::uuid AND y.batch_id = $2::text::uuid`, first, second).Scan(&exact); err != nil || !exact {
		t.Fatalf("fresh placement did not reuse the existing parked source: %v, %v", exact, err)
	}
}

func TestPostgresBackendTakeoverFencesPossiblyIssuedPOST(t *testing.T) {
	f := newBackendTest(t)
	id := f.newBatch()
	f.advance(f.first, id)
	entered, release := make(chan struct{}), make(chan struct{})
	var posts atomic.Int32
	f.sp.onSubmit = func(ctx context.Context, req []byte, anchor *Inclusion) (string, error) {
		if posts.Add(1) != 1 {
			return "", errors.New("duplicate POST for one authorization")
		}
		close(entered)
		select {
		case <-release:
			return f.sp.protectionSP.Submit(ctx, req, anchor)
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	c := f.claim(id)
	done := make(chan error, 1)
	go func() { done <- f.first.advanceBackend(f.ctx, c) }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("POST was not reached: %v", err)
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	f.exec(`UPDATE storage_io SET lease_until = statement_timestamp() - interval '1 second' WHERE id = $1::text::uuid`, id)
	claim, err := f.second.store.claimIO(f.ctx)
	if err != nil || claim.id != id || claim.generation <= c.generation {
		t.Fatalf("takeover claim = %+v, %v", claim, err)
	}
	if err := f.second.advanceBackend(f.ctx, claim); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; !errors.Is(err, errLostClaim) {
		t.Fatalf("stale POST returned %v, want lost lease", err)
	}
	var issuedWithoutStatus bool
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT issued_at IS NOT NULL AND status_hash IS NULL
		FROM storage_backend_operations WHERE id = $1::text::uuid`, id).Scan(&issuedWithoutStatus); err != nil || !issuedWithoutStatus || posts.Load() != 1 {
		t.Fatalf("takeover changed the issued identity: durable=%t posts=%d err=%v", issuedWithoutStatus, posts.Load(), err)
	}
}

func TestPostgresBackendSavedHashTracksLateSuccessAndReorg(t *testing.T) {
	f := newBackendTest(t)
	old := f.newBatch()
	f.advance(f.first, old)
	f.advance(f.first, old)
	var calls int
	var success, orphan bool
	f.sp.onObserve = func(intent Intent, status string, previous *Inclusion) (Observation, error) {
		calls++
		if intent.ID != old || status != hash(f.sp.dataset*100+1) {
			return Observation{}, fmt.Errorf("takeover used wrong frozen status resource: %s %s", intent.ID, status)
		}
		if orphan {
			if previous == nil || !slices.Equal(previous.PieceIDs, []uint64{math.MaxUint64}) {
				return Observation{}, errors.New("previous compact assignment was not recovered")
			}
			return Observation{Orphaned: true}, nil
		}
		if !success {
			return Observation{}, nil
		}
		return Observation{Inclusion: &Inclusion{TxHash: hash(701), DataSetID: intent.Creation.DataSetID,
			ClientDataSetID: intent.Creation.ClientDataSetID, PieceIDs: []uint64{math.MaxUint64}, Success: true}}, nil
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
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT e.batch_id::text, m.piece_id::numeric FROM storage_established_placements m
		JOIN storage_batch_entries e ON e.placement_id = m.id`).Scan(&establishedBatch, &pieceID); err != nil || establishedBatch != old || pieceID != math.MaxUint64 {
		t.Fatalf("late result retargeted (%s, %d, %v), want original batch %s at MaxUint64", establishedBatch, pieceID, err, old)
	}
	orphan = true
	f.advance(f.first, old)
	f.progress(nil, []string{"A"}) // The fresh batch, not the orphaned placement.
	var retired bool
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT op.effect_tx_hash IS NULL AND op.effect_block_hash IS NULL
			AND op.effect_block_number IS NULL AND op.status_hash IS NOT NULL AND op.track_until IS NULL
			AND b.assignment_first IS NULL AND b.assignment_count IS NULL
		FROM storage_batches b JOIN storage_backend_operations op ON op.id = b.id WHERE b.id = $1::text::uuid`, old).Scan(&retired); err != nil || !retired {
		t.Fatalf("orphaned Add not retired with its original status: %t, %v (replacement %s)", retired, err, fresh)
	}
	orphan = false // A stale successful response must not be solicited again.
	f.advance(f.second, old)
	if calls != 3 || len(f.sp.adds) != 1 {
		t.Fatalf("orphaned status was polled or the attempt was resubmitted: %d observations, %d POSTs", calls, len(f.sp.adds))
	}
}

func TestPostgresBackendStopsTrackingUnresolvedStatusAtDeadline(t *testing.T) {
	f := newBackendTest(t)
	id := f.newBatch()
	f.advance(f.first, id) // Prepare.
	f.advance(f.first, id) // Issue and save the original status.
	f.expirePlan(id) // Provider effect is unresolved as the reservation ends.
	f.exec(`UPDATE storage_backend_operations SET track_until = statement_timestamp() - interval '1 second'
		WHERE id = $1::text::uuid`, id)
	f.sp.onObserve = func(Intent, string, *Inclusion) (Observation, error) {
		return Observation{}, errors.New("polled unresolved backend status past its deadline")
	}
	f.advance(f.second, id)
	f.progress(nil, nil)
}

func TestPostgresBackendPlacementRequiresExactCreationGeneration(t *testing.T) {
	f := newBackendTest(t)
	var parent string
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT current_id::text FROM storage_dataset_slots WHERE provider_id = 'A'`).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	batch := f.newBatch()
	for range 3 {
		f.advance(f.first, batch)
	}
	f.progress([]string{"A"}, nil)
	f.exec(`UPDATE storage_staged_sources SET observed_at = statement_timestamp() - interval '2 hours',
		retained_until = statement_timestamp() - interval '1 hour'`)
	rotated, err := NewWorker(f.second.store, Config{Binding: f.second.binding, Assessment: testAssessment("A"), Providers: []Provider{
		{ID: "A", Scope: "scope-a", RetrievalURL: "https://rotated.test/piece/", Operations: f.sp},
	}})
	if err != nil {
		t.Fatal(err)
	}
	// Calling a different replica's configuration does not stage a new copy.
	// The witness fallback resolves the established provider from that replica.
	routes, err := rotated.WitnessSources(f.ctx, f.piece)
	if err != nil || !slices.Equal(routes, []string{"https://rotated.test/piece/" + f.piece}) {
		t.Fatalf("established witness did not use configured route: %v, %v", routes, err)
	}
	f.exec(`UPDATE storage_dataset_slots SET current_id = NULL WHERE provider_id = 'A'`)
	f.progress([]string{"A"}, nil) // Slot rotation alone does not affect membership.

	var old Inclusion
	f.sp.onCreation = func(_ Intent, _ string, previous *Inclusion) (Observation, error) {
		if previous != nil {
			old = *previous
			return Observation{Orphaned: true}, nil
		}
		return Observation{Inclusion: &old}, nil // Even an identical creation is a newer generation.
	}
	f.advance(f.second, parent)
	f.progress(nil, nil)
	f.advance(f.first, parent)
	f.progress(nil, nil)
	routes, err = rotated.WitnessSources(f.ctx, f.piece)
	if err != nil || len(routes) != 0 {
		t.Fatalf("obsolete parent generation supplied witness fallback: %v, %v", routes, err)
	}
	f.sp.onObserve = func(Intent, string, *Inclusion) (Observation, error) {
		return Observation{}, errors.New("polled Add after exact parent was invalidated")
	}
	f.advance(f.second, batch)
	f.progress(nil, nil)
}

func TestPostgresBackendCapsPendingBatches(t *testing.T) {
	f := newBackendTest(t)
	oldest := f.newBatch()
	for j := 1; j < maxPendingBatches; j++ {
		f.addPiece(byte(j + 1))
		f.newBatch()
	}
	f.addPiece(byte(maxPendingBatches + 1))
	f.freeze(false)
	f.expirePlan(oldest)
	f.freeze(true)
}

func TestPostgresBackendDefersOverlappingAssignmentUntilOrphan(t *testing.T) {
	f := newBackendTest(t)
	first := f.newBatch()
	laterPiece := f.addPiece(2)
	second := f.newBatch()
	for _, id := range []string{first, second} {
		f.advance(f.first, id)
		f.advance(f.first, id)
	}
	orphan := false
	f.sp.onObserve = func(intent Intent, saved string, prior *Inclusion) (Observation, error) {
		if intent.ID == first && orphan && prior != nil {
			return Observation{Orphaned: true, Failed: true}, nil
		}
		return Observation{Inclusion: &Inclusion{TxHash: saved, DataSetID: intent.Creation.DataSetID,
			ClientDataSetID: intent.Creation.ClientDataSetID, PieceIDs: []uint64{math.MaxUint64}, Success: true}}, nil
	}
	f.exec(`UPDATE storage_staged_sources SET observed_at = statement_timestamp() - interval '2 hours',
		retained_until = statement_timestamp() - interval '1 hour' WHERE retrieval_url = $1`, "https://a.test/piece/"+laterPiece)
	f.advance(f.first, first)
	f.advance(f.second, second)
	f.progress([]string{"A"}, nil)
	got, err := f.second.Progress(f.ctx, laterPiece)
	if err != nil || len(got.EstablishedProviders) != 0 {
		t.Fatalf("reused piece ID became current for two placements: %+v, %v", got, err)
	}
	routes, err := f.second.WitnessSources(f.ctx, laterPiece)
	if err != nil || len(routes) != 0 {
		t.Fatalf("conflicting assignment published a witness route: %v, %v", routes, err)
	}
	orphan = true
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
	f.exec(`UPDATE storage_pieces SET plan_after = statement_timestamp()`)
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
	f.plan()
	f.progress(nil, []string{"A"})
}

func TestValidateBackendAssignment(t *testing.T) {
	intent := Intent{Creation: &Inclusion{DataSetID: 4, ClientDataSetID: 7}, PieceCIDs: []string{"p", "q"}}
	tests := []struct {
		name string
		ids  []uint64
		ok   bool
	}{
		{"ends_at_max", []uint64{math.MaxUint64 - 1, math.MaxUint64}, true},
		{"wraps", []uint64{math.MaxUint64, 0}, false},
		{"gap", []uint64{7, 9}, false},
		{"duplicate", []uint64{7, 7}, false},
		{"missing", []uint64{7}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateObservation(intent, Observation{Inclusion: &Inclusion{TxHash: hash(1), DataSetID: 4, ClientDataSetID: 7,
				PieceIDs: tc.ids, Success: true}})
			if (err == nil) != tc.ok {
				t.Fatalf("validateObservation(%v) = %v; want valid=%v", tc.ids, err, tc.ok)
			}
		})
	}
}
