package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/filecoin-project/rhizome/internal/provider"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var errLostProviderResponse = errors.New("provider applied the request but its response was lost")

const testPieceIDBase = 1 << 63

type protectionSP struct {
	id           string
	dataset      uint64
	pulls        map[string]PullRequest
	lostPull     bool
	fork         bool
	adds         []Intent
	refresh      *RefreshRequest
	refreshCalls int
	loseNextAdd  bool
}

func (p *protectionSP) Pull(_ context.Context, req PullRequest) (PullResult, error) {
	source := strings.TrimSuffix(req.SourceURL, "/"+req.PieceCID)
	if source != "https://a.test/piece" && !(p.id == "D" && source == "https://c.test/piece") ||
		p.id == "A" || req.ByteLimit != 127 || req.SourceURL != source+"/"+req.PieceCID {
		return PullResult{}, fmt.Errorf("unexpected pull %+v", req)
	}
	if prior, ok := p.pulls[req.ID]; ok && prior != req {
		return PullResult{}, errors.New("pull replay changed its exact request")
	}
	p.pulls[req.ID] = req
	if p.id == "B" && !p.lostPull {
		p.lostPull = true
		return PullResult{}, errLostProviderResponse
	}
	return PullResult{PieceCID: req.PieceCID, StagingReference: req.ID,
		RetrievalURL: "https://" + p.id + ".test/piece/" + req.PieceCID, RetainedUntil: time.Now().Add(time.Hour)}, nil
}

func (p *protectionSP) Refresh(_ context.Context, req RefreshRequest) (RefreshResult, error) {
	p.refreshCalls++
	if p.refresh == nil {
		p.refresh = &req
		return RefreshResult{}, errLostProviderResponse
	}
	if *p.refresh != req {
		return RefreshResult{}, errors.New("refresh replay changed its identity or deadline")
	}
	return RefreshResult{RetainedUntil: req.RetainUntil}, nil
}

func (p *protectionSP) Prepare(_ context.Context, intent Intent) ([]byte, error) {
	if a := intent.Creation; intent.ProviderID != p.id || a == nil || !a.Finalized || a.BlockHash == "" || len(intent.PieceCIDs) == 0 {
		return nil, errors.New("prepared AddPieces without a registered creation")
	}
	return json.Marshal(intent)
}

func (p *protectionSP) Submit(_ context.Context, request []byte, creation *Inclusion) (string, error) {
	var intent Intent
	if err := json.Unmarshal(request, &intent); err != nil {
		return "", err
	}
	if creation == nil || intent.Creation == nil || !creation.Finalized || !sameEffect(creation, intent.Creation) {
		return "", errors.New("submitted without the original registered creation")
	}
	p.adds = append(p.adds, intent)
	if p.loseNextAdd {
		p.loseNextAdd = false
		return "", errLostProviderResponse
	}
	return hash(creation.DataSetID*100 + uint64(len(p.adds))), nil
}

func (p *protectionSP) Observe(_ context.Context, request []byte, submitted string, _ *Inclusion, previous *Inclusion) (Observation, error) {
	var intent Intent
	if err := json.Unmarshal(request, &intent); err != nil {
		return Observation{}, err
	}
	if submitted == "" {
		return Observation{}, errors.New("observed backend operation without a saved status handle")
	}
	if p.fork && previous != nil {
		p.fork = false
		return Observation{Orphaned: true}, errors.New("replacement receipt unavailable during reorg")
	}
	var batch int
	for i, add := range p.adds {
		if add.ID == intent.ID {
			batch = i + 1
			break
		}
	}
	if batch == 0 {
		return Observation{}, errors.New("no frozen AddPieces submitted")
	}
	ids := make([]uint64, len(intent.PieceCIDs))
	for i := range ids {
		ids[i] = testPieceIDBase + uint64(100*batch+i)
	}
	block := intent.Creation.DataSetID*100 + uint64(batch)
	if submitted != hash(block) {
		return Observation{}, errors.New("observed a different AddPieces status resource")
	}
	return Observation{Inclusion: &Inclusion{TxHash: submitted, BlockHash: hash(block), BlockNumber: 10,
		DataSetID: intent.Creation.DataSetID, ClientDataSetID: intent.Creation.ClientDataSetID, PieceIDs: ids, Success: true}}, nil
}

func hash(n uint64) string { return fmt.Sprintf("0x%064x", n) }

func testPiece(t *testing.T, root byte) string {
	t.Helper()
	key := [39]byte{0x01, 0x55, 0x91, 0x20, 0x22, 0x00, 0x02}
	key[len(key)-1] = root
	piece, err := piececid.ParseBinary(key[:])
	if err != nil {
		t.Fatal(err)
	}
	return piece.String()
}

func testAssessment(ids ...string) *provider.Policy {
	policy := new(provider.Policy)
	for _, id := range ids {
		policy.AddConfigured(provider.Configured{ID: provider.ID(id), Approved: true})
	}
	return policy
}

func installTestDeployment(t *testing.T, ctx context.Context, pool *pgxpool.Pool, binding Binding) {
	t.Helper()
	testdb.Deployments(t, ctx, pool, chainevidence.Deployment{
		ChainID: binding.ChainID, FWSS: common.HexToAddress(binding.FWSS),
		Verifier: common.HexToAddress(binding.Verifier), FilecoinPay: common.HexToAddress(binding.FilecoinPay),
	})
}

// These fixtures seed verified registrations and accepted Client rows without a
// chain endpoint. Storage must still reconcile the real demand view and FK graph.
func testProviderPayee(provider string) string { return fmt.Sprintf("0x%040x", provider[0]) }

func registerTestDataset(t *testing.T, ctx context.Context, store *Store, binding Binding, provider string, dataset uint64) string {
	t.Helper()
	var id string
	if err := store.pool.QueryRow(ctx, `INSERT INTO storage_datasets
		(provider_id, profile, payer, payee, assigned_dataset_id, client_dataset_id,
		 creation_tx_hash, creation_block_hash, creation_block_number)
		VALUES ($1, $2, $3, $4, $5::numeric, $5::numeric, $6, $6, 8)
		RETURNING id::text`, provider, placementprofile.Standard, binding.Payer,
		testProviderPayee(provider), dataset, hash(dataset)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func setTestDemand(t *testing.T, ctx context.Context, store *Store, tx pgx.Tx, binding Binding, admissionID string, entries []string) error {
	t.Helper()
	if len(entries) == 0 {
		_, err := tx.Exec(ctx, `UPDATE tx_requests SET state = 'stopped' WHERE id = $1::text::uuid`, admissionID)
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO chain_reconciliation_basis (chain_id) VALUES ($1) ON CONFLICT DO NOTHING`, binding.ChainID); err != nil {
		return err
	}
	const client, payee = "test-client", "0x0000000000000000000000000000000000000010"
	if _, err := tx.Exec(ctx, `INSERT INTO senders (chain_id, sender) VALUES ($1, $2) ON CONFLICT DO NOTHING`, binding.ChainID, binding.Payer); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `WITH dataset AS (
			INSERT INTO client_datasets (chain_id, fwss, payer, payee, client_dataset_id, required_profile)
			VALUES ($2, $3, $4, $5, abs(hashtextextended($1::text, 0)::numeric) + 1, $6)
			RETURNING id, client_dataset_id
		), request AS (
			INSERT INTO tx_requests
				(id, caller_module, wake_key, chain_id, fwss, sender, target,
				 value, gas_limit, calldata, expected_entry_count)
			VALUES ($1::text::uuid, 'client', $1::text::uuid, $2, $3, $4, $3, 0, 1, '\x01'::bytea, $7)
			RETURNING id
		)
		INSERT INTO client_admissions
			(id, client, chain_id, fwss, payer, payee, add_nonce, create_nonce,
			 client_dataset_id, client_dataset_ref, binding, entry_count)
		SELECT request.id, $8, $2, $3, $4, $5, dataset.client_dataset_id + 1, dataset.client_dataset_id,
			dataset.client_dataset_id, dataset.id, '\x01'::bytea, $7
		FROM dataset, request`, admissionID, binding.ChainID, binding.FWSS, binding.Payer, payee,
		placementprofile.Standard, len(entries), client); err != nil {
		return err
	}
	for i, cid := range entries {
		piece, err := piececid.ParseText(cid)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `WITH upload AS (
				INSERT INTO client_uploads (client, chain_id, fwss, provider_id, creation_deadline, max_size, piece_cid, piece_size)
				VALUES ($2, $3, $4, 'A', clock_timestamp() + interval '1 hour', $5::numeric, $6, $5)
				RETURNING id
			)
			INSERT INTO client_entries (admission_id, entry_index, client, chain_id, fwss, upload_id, piece_cid)
			SELECT $1::text::uuid, $7, $2, $3, $4, upload.id, $8 FROM upload`,
			admissionID, client, binding.ChainID, binding.FWSS, int64(piece.RawSize()), cid, i, piece.Bytes); err != nil {
			return err
		}
	}
	return nil
}

func TestPostgresProtectionReconcilesSharedDemandAndExactOutcomes(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	if err := postgres.Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	left, right := New(pools[0]), New(pools[1])
	binding := Binding{ChainID: 314159, FWSS: fmt.Sprintf("0x%040x", 1), Verifier: fmt.Sprintf("0x%040x", 2),
		FilecoinPay: fmt.Sprintf("0x%040x", 3), Payer: fmt.Sprintf("0x%040x", 4)}
	installTestDeployment(t, ctx, pools[0], binding)
	if err := left.VerifyBinding(ctx, binding); err == nil {
		t.Fatal("startup silently installed a missing binding")
	}
	if err := left.begin(ctx, func(tx pgx.Tx) error { return left.InstallBinding(ctx, tx, binding) }); err != nil {
		t.Fatal(err)
	}
	if err := right.VerifyBinding(ctx, binding); err != nil {
		t.Fatal(err)
	}
	a := &protectionSP{id: "A", dataset: math.MaxUint64, pulls: make(map[string]PullRequest)}
	b := &protectionSP{id: "B", dataset: 22, pulls: make(map[string]PullRequest)}
	c := &protectionSP{id: "C", dataset: 23, pulls: make(map[string]PullRequest)}
	registerTestDataset(t, ctx, left, binding, "A", a.dataset)
	bDataset := registerTestDataset(t, ctx, left, binding, "B", b.dataset)
	registerTestDataset(t, ctx, left, binding, "C", c.dataset)
	cfg := Config{Binding: binding, Assessment: testAssessment("A", "B", "C"), Providers: []Provider{
		{ID: "A", Payee: testProviderPayee("A"), Operations: a, RetrievalURL: "https://a.test/piece"},
		{ID: "B", Payee: testProviderPayee("B"), Operations: b, RetrievalURL: "https://b.test/piece"},
		{ID: "C", Payee: testProviderPayee("C"), Operations: c, RetrievalURL: "https://c.test/piece"},
	}}
	w, err := NewWorker(left, cfg)
	if err != nil {
		t.Fatal(err)
	}
	takeover, err := NewWorker(right, cfg)
	if err != nil {
		t.Fatal(err)
	}
	p, q := testPiece(t, 7), testPiece(t, 8)
	now := time.Now()
	const duplicateAdmission = "00000000-0000-4000-8000-000000000001"
	const remainingAdmission = "00000000-0000-4000-8000-000000000002"
	sources := []StagedSource{
		{PieceCID: p, ProviderID: "A", AccessMode: PublicSource,
			RetrievalURL: "https://a.test/piece/" + p, ObservedAt: now, RetainedUntil: now.Add(5 * time.Minute)},
		{PieceCID: q, ProviderID: "A", AccessMode: PublicSource,
			RetrievalURL: "https://a.test/piece/" + q, ObservedAt: now, RetainedUntil: now.Add(time.Hour)},
	}
	apply := func(store *Store, keys []string, fn func(pgx.Tx) error) {
		t.Helper()
		if err := store.begin(ctx, func(tx pgx.Tx) error {
			if err := store.ScheduleProtection(ctx, tx, keys, placementprofile.Standard); err != nil {
				return err
			}
			return fn(tx)
		}); err != nil {
			t.Fatal(err)
		}
	}
	apply(left, []string{p, q}, func(tx pgx.Tx) error {
		if err := left.RecordStagedSources(ctx, tx, sources); err != nil {
			return err
		}
		if err := setTestDemand(t, ctx, left, tx, binding, duplicateAdmission, []string{p, p}); err != nil {
			return err
		}
		return setTestDemand(t, ctx, left, tx, binding, remainingAdmission, []string{p, q})
	})
	apply(right, []string{p}, func(tx pgx.Tx) error {
		return setTestDemand(t, ctx, right, tx, binding, duplicateAdmission, nil)
	})
	raceWorkers := func(run func(*Worker) (bool, error)) {
		t.Helper()
		start := make(chan struct{})
		results := make(chan error, 2)
		for _, replica := range []*Worker{w, takeover} {
			go func() {
				<-start
				_, err := run(replica)
				results <- err
			}()
		}
		close(start)
		for range 2 {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
	}
	raceWorkers(func(worker *Worker) (bool, error) { return worker.planOne(ctx) })
	assertProgress := func(worker *Worker, key string, established, planned []string) {
		t.Helper()
		progress, err := worker.Progress(ctx, key)
		if err != nil || !slices.Equal(progress.EstablishedProviders, established) || !slices.Equal(progress.PlannedProviders, planned) {
			t.Fatalf("protection for %s: %+v, %v; want established=%v planned=%v", key, progress, err, established, planned)
		}
	}
	providers := []string{"A", "B", "C"}
	assertProgress(takeover, p, nil, []string{"B", "C"})
	for i := range 60 {
		worker := w
		if i%2 == 1 {
			worker = takeover
		}
		if _, err := worker.planOne(ctx); err != nil {
			t.Fatal(err)
		}
		raceWorkers(func(worker *Worker) (bool, error) { return worker.freezeOne(ctx) })
		claim, err := worker.store.claimIO(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			// Run future observation passes deterministically without sleeping.
			_, err = worker.store.pool.Exec(ctx, `UPDATE storage_io SET due_at = clock_timestamp() WHERE due_at IS NOT NULL AND lease_until IS NULL`)
			if err == nil {
				_, err = worker.store.pool.Exec(ctx, `UPDATE storage_staged_sources
					SET staged_at = clock_timestamp() - interval '30 seconds'`)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		switch claim.kind {
		case "backend":
			err = worker.advanceBackend(ctx, claim)
		case "pull":
			err = worker.advancePull(ctx, claim)
		case "refresh":
			err = worker.advanceRefresh(ctx, claim)
			if errors.Is(err, errLostProviderResponse) {
				var protected bool
				if err := worker.store.pool.QueryRow(ctx, `SELECT s.retained_until < r.retain_until
					FROM storage_refreshes r JOIN storage_staged_sources s ON s.id = r.source_id
					WHERE r.id = $1::text::uuid`, claim.id).Scan(&protected); err != nil || !protected {
					t.Fatalf("unknown refresh advanced the known guarantee: %v", err)
				}
			}
		}
		if errors.Is(err, errLostProviderResponse) {
			// The other replica must recover the exact transfer or refresh
			// after owner expiry, without starting another operation.
			_, err = worker.store.pool.Exec(ctx, `UPDATE storage_io SET lease_until = clock_timestamp() - interval '1 second'
				WHERE id = $1::text::uuid`, claim.id)
		}
		if err != nil {
			t.Fatal(err)
		}
		progress, err := takeover.Progress(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		other, err := takeover.Progress(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		if len(progress.EstablishedProviders) == 3 && len(other.EstablishedProviders) == 3 {
			break
		}
	}
	if status, _ := takeover.Progress(ctx, p); len(status.EstablishedProviders) != 3 {
		var details []byte
		err := right.pool.QueryRow(ctx, `SELECT json_build_object(
			'batches', (SELECT json_agg(ARRAY[d.provider_id, (b.effect_tx_hash IS NOT NULL)::text])
				FROM storage_batches b JOIN storage_datasets d ON d.id = b.dataset_id),
			'work', (SELECT json_agg(ARRAY[kind, generation::text, due_at::text, lease_until::text]) FROM storage_io))`).Scan(&details)
		t.Logf("protection did not converge: %s (%v)", details, err)
	}
	assertProgress(takeover, p, providers, nil)
	assertProgress(takeover, q, providers, nil)
	if len(a.pulls) != 0 || !b.lostPull || len(b.pulls) != 2 || len(c.pulls) != 2 ||
		len(a.adds) != 1 || len(a.adds[0].PieceCIDs) != 2 || a.refreshCalls != 2 {
		t.Fatalf("wrong local reuse, recovery, or batch: A pulls=%d adds=%d refreshes=%d B pulls=%d C pulls=%d",
			len(a.pulls), len(a.adds), a.refreshCalls, len(b.pulls), len(c.pulls))
	}
	batch := a.adds[0].ID
	assertMembership := func(id string, expected []uint64) {
		t.Helper()
		rows, err := right.pool.Query(ctx, `SELECT dataset_id::numeric, piece_id::numeric FROM storage_established_placements
			WHERE batch_id = $1::text::uuid ORDER BY entry_index`, id)
		if err != nil {
			t.Fatal(err)
		}
		actual, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (uint64, error) {
			var dataset, piece uint64
			if err := row.Scan(&dataset, &piece); err != nil {
				return 0, err
			}
			if dataset != a.dataset {
				return 0, fmt.Errorf("membership dataset = %d, want %d", dataset, a.dataset)
			}
			return piece, nil
		})
		if err != nil || !slices.Equal(actual, expected) {
			t.Fatalf("batch memberships=%v, %v; want %v", actual, err, expected)
		}
	}
	assertMembership(batch, []uint64{testPieceIDBase + 100, testPieceIDBase + 101})
	claimOperation := func(id string) ioClaim {
		t.Helper()
		// Make only this operation eligible for its next observation.
		var claim ioClaim
		if err := right.pool.QueryRow(ctx, `UPDATE storage_io SET generation = generation + 1, due_at = NULL,
			lease_until = clock_timestamp() + interval '30 seconds' WHERE id = $1::text::uuid
			RETURNING id::text, kind, generation`, id).Scan(&claim.id, &claim.kind, &claim.generation); err != nil {
			t.Fatal(err)
		}
		return claim
	}
	reconcileBatch := func() {
		t.Helper()
		claim := claimOperation(batch)
		if err := takeover.advanceBackend(ctx, claim); err != nil {
			t.Fatal(err)
		}
	}
	a.fork = true
	reconcileBatch()
	assertMembership(batch, nil)
	assertProgress(takeover, p, []string{"B", "C"}, nil)
	reconcileBatch()
	assertMembership(batch, nil) // A stale status cannot reestablish the orphan.
	if _, err := right.pool.Exec(ctx, `UPDATE storage_batches SET retry_after = clock_timestamp() WHERE id = $1::text::uuid`, batch); err != nil {
		t.Fatal(err)
	}
	if _, err := right.pool.Exec(ctx, `UPDATE storage_staged_sources SET staged_at = clock_timestamp() - interval '30 seconds'
		WHERE provider_id = 'A'`); err != nil {
	}
	if frozen, err := takeover.freezeOne(ctx); err != nil || !frozen {
		t.Fatalf("orphaned batch was not replaced: %t, %v", frozen, err)
	}
	var fresh string
	if err := right.pool.QueryRow(ctx, `SELECT b.id::text FROM storage_batches b JOIN storage_datasets d ON d.id = b.dataset_id
		WHERE d.provider_id = 'A' AND b.id <> $1::text::uuid`, batch).Scan(&fresh); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := takeover.advanceBackend(ctx, claimOperation(fresh)); err != nil {
			t.Fatal(err)
		}
	}
	assertMembership(fresh, []uint64{testPieceIDBase + 200, testPieceIDBase + 201})
	assertProgress(takeover, p, providers, nil)

	// With the staging guarantees exhausted and B's exact registered dataset
	// lost, D can repair directly from a remaining committed copy.
	d := &protectionSP{id: "D", dataset: 24, pulls: make(map[string]PullRequest)}
	registerTestDataset(t, ctx, right, binding, "D", d.dataset)
	cfg.Assessment = testAssessment("A", "B", "C", "D")
	cfg.Providers = append(cfg.Providers, Provider{ID: "D", Payee: testProviderPayee("D"), Operations: d, RetrievalURL: "https://d.test/piece"})
	future, err := NewWorker(right, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := right.pool.Exec(ctx, `UPDATE storage_staged_sources
		SET observed_at = clock_timestamp() - interval '2 hours', retained_until = clock_timestamp() - interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if err := right.MarkDatasetLost(ctx, bDataset); err != nil {
		t.Fatal(err)
	}
	// Advance the indexed piece sweep instead of relying on per-membership wakes.
	if _, err := right.pool.Exec(ctx, `UPDATE piece_work SET plan_after = statement_timestamp()`); err != nil {
		t.Fatal(err)
	}
	if planned, err := future.planOne(ctx); err != nil || !planned {
		t.Fatalf("committed-source plan: planned=%v err=%v", planned, err)
	}
	var pullID string
	if err := right.pool.QueryRow(ctx, `SELECT id::text FROM storage_transfers
		WHERE provider_id = 'D' AND source_entry_id IS NOT NULL`).Scan(&pullID); err != nil {
		t.Fatal(err)
	}
	if err := future.advancePull(ctx, claimOperation(pullID)); err != nil {
		t.Fatal(err)
	}
	request := d.pulls[pullID]
	witnesses, err := future.WitnessSources(ctx, request.PieceCID)
	if err != nil || !slices.Contains(witnesses, request.SourceURL) {
		t.Fatalf("committed witness route %q missing after staging expires: %v, %v", request.SourceURL, witnesses, err)
	}
	assertProgress(future, request.PieceCID, []string{"A", "C"}, nil)
	if _, err := right.pool.Exec(ctx, `UPDATE storage_staged_sources SET staged_at = clock_timestamp() - interval '30 seconds'
		WHERE provider_id = 'D'`); err != nil {
		t.Fatal(err)
	}
	if frozen, err := future.freezeOne(ctx); err != nil || !frozen {
		t.Fatalf("repair batch freeze: frozen=%v err=%v", frozen, err)
	}
	var repairBatch string
	if err := right.pool.QueryRow(ctx, `SELECT b.id::text FROM storage_batches b JOIN storage_datasets d ON d.id = b.dataset_id
		WHERE d.provider_id = 'D'`).Scan(&repairBatch); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := future.advanceBackend(ctx, claimOperation(repairBatch)); err != nil {
			t.Fatal(err)
		}
	}
	assertProgress(future, request.PieceCID, []string{"A", "C", "D"}, nil)
}
