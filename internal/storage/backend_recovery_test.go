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
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/jackc/pgx/v5"
)

type backendTestSP struct {
	protectionSP
	onPrepare func(Intent) error
	onSubmit  func(context.Context, []byte, *Inclusion) (string, error)
	onObserve func(Intent, string, *Inclusion, *Inclusion) (Observation, error)
}

func (p *backendTestSP) Prepare(ctx context.Context, intent Intent) ([]byte, error) {
	if p.onPrepare != nil {
		if err := p.onPrepare(intent); err != nil {
			return nil, err
		}
	}
	return p.protectionSP.Prepare(ctx, intent)
}

func (p *backendTestSP) Submit(ctx context.Context, req []byte, creation *Inclusion) (string, error) {
	if p.onSubmit != nil {
		return p.onSubmit(ctx, req, creation)
	}
	return p.protectionSP.Submit(ctx, req, creation)
}

func (p *backendTestSP) Observe(ctx context.Context, req []byte, status string, creation, previous *Inclusion) (Observation, error) {
	if p.onObserve == nil {
		return p.protectionSP.Observe(ctx, req, status, creation, previous)
	}
	var intent Intent
	if err := json.Unmarshal(req, &intent); err != nil {
		return Observation{}, err
	}
	return p.onObserve(intent, status, creation, previous)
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
	dataset := registerTestDataset(t, ctx, first.store, binding, "A", "scope-a", sp.dataset)
	f := &backendTest{t: t, ctx: ctx, first: first, second: second, sp: sp, dataset: dataset}
	f.piece = f.addPiece(1)
	return f
}

func (f *backendTest) addPiece(index byte) string {
	f.t.Helper()
	key := testPiece(f.t, index)
	now := time.Now()
	store := f.first.store
	if err := store.begin(f.ctx, func(tx pgx.Tx) error {
		if err := store.LockProtection(f.ctx, tx, []string{key}, placementprofile.Standard); err != nil {
			return err
		}
		if err := store.RecordStagedSources(f.ctx, tx, []StagedSource{{PieceCID: key, ProviderID: "A", ProviderScope: "scope-a",
			AccessMode: PublicSource, RetrievalURL: "https://a.test/piece/" + key,
			ObservedAt: now, RetainedUntil: now.Add(time.Hour)}}); err != nil {
			return err
		}
		admission := fmt.Sprintf("00000000-0000-4000-8000-%012x", index)
		return setTestDemand(f.t, f.ctx, store, tx, f.first.binding, admission, []string{key})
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
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT id::text FROM storage_batches
		ORDER BY frozen_at DESC LIMIT 1`).Scan(&id); err != nil {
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
	f.advance(f.first, first)
	if err := f.first.advanceBackend(f.ctx, f.claim(first)); !errors.Is(err, errLostProviderResponse) {
		t.Fatalf("lost first POST: %v", err)
	}
	f.sp.onObserve = func(Intent, string, *Inclusion, *Inclusion) (Observation, error) {
		return Observation{}, errors.New("attempted discovery without an attributed status Location")
	}
	f.advance(f.second, first) // Before the budget ends, do not POST or observe.
	f.progress(nil, []string{"A"})
	f.expirePlan(first)
	f.progress(nil, nil)
	f.sp.onObserve = nil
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
	for _, add := range f.sp.adds {
		if add.Nonce == 0 || add.Nonce >= 1<<63 {
			t.Fatalf("AddPieces nonce %d is outside the worker range", add.Nonce)
		}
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
		FROM storage_batches WHERE id = $1::text::uuid`, id).Scan(&issuedWithoutStatus); err != nil || !issuedWithoutStatus || posts.Load() != 1 {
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
	f.sp.onObserve = func(intent Intent, status string, _, previous *Inclusion) (Observation, error) {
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
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT effect_tx_hash IS NULL AND effect_block_hash IS NULL
			AND effect_block_number IS NULL AND status_hash IS NOT NULL AND track_until IS NULL
			AND assignment_first IS NULL AND assignment_count IS NULL
		FROM storage_batches WHERE id = $1::text::uuid`, old).Scan(&retired); err != nil || !retired {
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
	f.advance(f.first, id) // Save the original status Location.
	// No worker recorded release before takeover. Its cutoff is nonetheless
	// determined by the expired reservation, not the time takeover sees it.
	f.exec(`UPDATE storage_batches SET plan_until = statement_timestamp() - interval '16 minutes'
		WHERE id = $1::text::uuid`, id)
	f.sp.onObserve = func(Intent, string, *Inclusion, *Inclusion) (Observation, error) {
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

func TestPostgresBackendRotatesAcrossRegisteredDatasetsAndRetiresOnlyOnPositiveLoss(t *testing.T) {
	f := newBackendTest(t)
	first := f.newBatch()
	f.assertTarget(first, f.dataset)
	for range 3 {
		f.advance(f.first, first)
	}
	f.progress([]string{"A"}, nil)
	f.exec(`UPDATE storage_staged_sources SET observed_at = statement_timestamp() - interval '2 hours',
		retained_until = statement_timestamp() - interval '1 hour' WHERE retrieval_url = $1`, "https://a.test/piece/"+f.piece)
	routes, err := f.second.WitnessSources(f.ctx, f.piece)
	if err != nil || !slices.Equal(routes, []string{"https://a.test/piece/" + f.piece}) {
		t.Fatalf("committed copy did not supply a witness route without staging: %v, %v", routes, err)
	}

	alternate := registerTestDataset(t, f.ctx, f.first.store, f.first.binding, "A", "scope-a", 52)
	f.addPiece(2)
	second := f.newBatch()
	f.assertTarget(second, alternate)
	for range 3 {
		f.advance(f.second, second)
	}
	// A restricted dataset must not take the next rotation slot even though
	// its profile matches and it has never been selected.
	restricted := registerTestDataset(t, f.ctx, f.first.store, f.first.binding, "A", "scope-a", 53)
	f.exec(`UPDATE storage_datasets SET access_mode = 'restricted', access_scope = 'tenant' WHERE id = $1::text::uuid`, restricted)
	f.addPiece(3)
	third := f.newBatch()
	f.assertTarget(third, f.dataset)

	// Unknown health cannot retire existing copies or prevent retry of the
	// original prepared authorization. Positive anchor loss is different.
	unknown := errors.New("canonical RPC unavailable")
	f.sp.onPrepare = func(Intent) error { return unknown }
	if err := f.first.advanceBackend(f.ctx, f.claim(third)); !errors.Is(err, unknown) {
		t.Fatalf("unknown creation readiness = %v; want transient failure", err)
	}
	f.progress([]string{"A"}, nil)
	f.sp.onPrepare = func(Intent) error { return ErrDatasetCreationLost }
	f.advance(f.second, third)
	f.progress(nil, nil)
	f.sp.onPrepare = nil

	// Re-using the numeric verifier ID after a reorg cannot make the lost
	// membership usable again, even when the new destination is eligible.
	f.exec(`INSERT INTO storage_datasets (provider_id, provider_scope, registry_id, profile, payer, payee,
			assigned_dataset_id, client_dataset_id, creation_tx_hash, creation_block_hash, creation_block_number)
		SELECT provider_id, provider_scope, registry_id, profile, payer, payee,
			assigned_dataset_id, client_dataset_id, $2, $3, creation_block_number + 1
		FROM storage_datasets WHERE id = $1::text::uuid`, f.dataset, hash(2000), hash(2001))
	f.progress(nil, nil)
	routes, err = f.second.WitnessSources(f.ctx, f.piece)
	if err != nil || len(routes) != 0 {
		t.Fatalf("obsolete registered creation supplied a witness: %v, %v", routes, err)
	}
	f.sp.onObserve = func(Intent, string, *Inclusion, *Inclusion) (Observation, error) {
		return Observation{}, errors.New("polled an Add after loss of its exact parent")
	}
	f.advance(f.second, first)
	f.progress(nil, nil)
}

func TestPostgresBackendSavedStatusRequiresExactCreation(t *testing.T) {
	f := newBackendTest(t)
	confirmed := f.newBatch()
	for range 3 {
		f.advance(f.first, confirmed)
	}
	oldCreation := f.sp.adds[0].Creation.TxHash
	pendingPiece := f.addPiece(2)
	pending := f.newBatch()
	f.assertTarget(pending, f.dataset)
	f.advance(f.first, pending)
	f.advance(f.first, pending)

	otherDataset := registerTestDataset(t, f.ctx, f.first.store, f.first.binding, "A", "scope-a", 52)
	otherPiece := f.addPiece(3)
	other := f.newBatch()
	f.assertTarget(other, otherDataset)
	for range 3 {
		f.advance(f.first, other)
	}

	unknown := errors.New("creation block unavailable")
	verificationErr := unknown
	f.sp.onObserve = func(intent Intent, saved string, creation, _ *Inclusion) (Observation, error) {
		// The provider can report success for a dataset with the same numeric
		// ID on another fork. Its saved handle doesn't verify the creation.
		result := Observation{Inclusion: &Inclusion{TxHash: saved, BlockHash: hash(701), BlockNumber: 100,
			DataSetID: intent.Creation.DataSetID, ClientDataSetID: intent.Creation.ClientDataSetID, PieceIDs: []uint64{3}, Success: true}}
		if creation != nil && creation.TxHash == oldCreation {
			return result, verificationErr
		}
		return result, nil
	}
	for _, batch := range []string{pending, confirmed} {
		if err := f.second.advanceBackend(f.ctx, f.claim(batch)); !errors.Is(err, unknown) {
			t.Fatalf("unknown creation for %s: %v", batch, err)
		}
	}
	f.progress([]string{"A"}, nil)
	if got, err := f.second.Progress(f.ctx, pendingPiece); err != nil || len(got.EstablishedProviders) != 0 {
		t.Fatalf("unverified confirmation became coverage: %+v, %v", got, err)
	}

	verificationErr = ErrDatasetCreationLost
	f.advance(f.second, pending)
	f.progress(nil, nil)
	if got, err := f.second.Progress(f.ctx, otherPiece); err != nil || !slices.Equal(got.EstablishedProviders, []string{"A"}) {
		t.Fatalf("creation loss affected a different registered dataset: %+v, %v", got, err)
	}
	var retiredWithoutAssignment bool
	if err := f.second.store.pool.QueryRow(f.ctx, `SELECT d.lost_at IS NOT NULL AND b.assignment_count IS NULL
		AND b.abandoned_at IS NOT NULL AND b.status_hash IS NOT NULL AND b.effect_tx_hash IS NULL
		FROM storage_batches b JOIN storage_datasets d ON d.id = b.dataset_id
		WHERE b.id = $1::text::uuid`, pending).Scan(&retiredWithoutAssignment); err != nil || !retiredWithoutAssignment {
		t.Fatalf("saved handle on orphaned creation was not retired without assignment: %t, %v", retiredWithoutAssignment, err)
	}
}

func TestPostgresBackendIneligibilityReleasesOnlyUnissuedBatches(t *testing.T) {
	f := newBackendTest(t)
	established := f.newBatch()
	for range 3 {
		f.advance(f.first, established)
	}
	issuedPiece := f.addPiece(2)
	issued := f.newBatch()
	f.advance(f.first, issued)
	f.advance(f.first, issued)
	frozenPiece := f.addPiece(3)
	frozen := f.newBatch()
	f.advance(f.first, frozen) // Persist the signed request without issue.
	alternate := registerTestDataset(t, f.ctx, f.first.store, f.first.binding, "A", "scope-a", 53)
	if err := f.first.store.SetDatasetEligible(f.ctx, f.dataset, false); err != nil {
		t.Fatal(err)
	}
	f.advance(f.second, issued)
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
	if err := f.first.store.SetDatasetEligible(f.ctx, f.dataset, true); err != nil {
		t.Fatal(err)
	}
	checkReleased()
	f.advance(f.second, frozen)
	if len(f.sp.adds) != 2 || f.sp.adds[1].ID != issued || f.sp.adds[1].Creation.DataSetID != f.sp.dataset {
		t.Fatalf("ineligibility retargeted the issued batch or posted the frozen one: %+v", f.sp.adds)
	}
	for range 2 {
		f.plan()
	}
	replacement := f.newBatch()
	f.assertTarget(replacement, alternate)
	for range 3 {
		f.advance(f.second, replacement)
	}
	if got, err := f.second.Progress(f.ctx, frozenPiece); err != nil || !slices.Equal(got.EstablishedProviders, []string{"A"}) {
		t.Fatalf("unissued batch was not replanned on the eligible destination: %+v, %v", got, err)
	}
}

func TestPostgresBackendCapsPendingBatches(t *testing.T) {
	f := newBackendTest(t)
	oldest := f.newBatch()
	registerTestDataset(t, f.ctx, f.first.store, f.first.binding, "A", "scope-a", 54)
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
	f.sp.onObserve = func(intent Intent, saved string, _, prior *Inclusion) (Observation, error) {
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
	if woke, err := f.second.wakeOneSource(f.ctx); err != nil || !woke {
		t.Fatalf("consume initial source wake: woke=%v err=%v", woke, err)
	}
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
	if woke, err := f.second.wakeOneSource(f.ctx); err != nil || !woke {
		t.Fatalf("refresh did not wake protection: woke=%v err=%v", woke, err)
	}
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
