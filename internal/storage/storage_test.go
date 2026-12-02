package storage

import (
	"context"
	"crypto/sha256"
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
	wantURL := "https://" + strings.ToLower(req.SourceProviderID) + ".test/piece/" + req.PieceCID
	if (p.id != "D" && req.SourceProviderID != "A") || req.SourceProviderID == p.id ||
		req.DestinationProviderID != p.id || req.ByteLimit != 127 || req.SourceURL != wantURL {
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
func registerTestDataset(t *testing.T, ctx context.Context, store *Store, binding Binding, provider, scope string, dataset uint64) string {
	t.Helper()
	var id string
	if err := store.pool.QueryRow(ctx, `INSERT INTO storage_datasets
		(provider_id, provider_scope, registry_id, profile, payer, payee, assigned_dataset_id, client_dataset_id,
		 creation_tx_hash, creation_block_hash, creation_block_number)
		VALUES ($1, $2, $3::numeric, $4, $5, $6, $7::numeric, $7::numeric, $8, $8, 8)
		RETURNING id::text`, provider, scope, uint64(provider[0]), placementprofile.Standard, binding.Payer,
		fmt.Sprintf("0x%040x", provider[0]), dataset, hash(dataset)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func setTestDemand(t *testing.T, ctx context.Context, store *Store, tx pgx.Tx, binding Binding, admissionID string, entries []string) error {
	t.Helper()
	if len(entries) == 0 {
		if _, err := tx.Exec(ctx, `UPDATE client_admissions SET failed = true, applied_outcome_revision = 1
			WHERE id = $1::text::uuid`, admissionID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE piece_work w SET plan_after = LEAST(w.plan_after, clock_timestamp())
			FROM client_entries e WHERE e.admission_id = $1::text::uuid AND e.piece_cid = w.piece_cid AND w.required_profile = $2`,
			admissionID, placementprofile.Standard)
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
				(id, caller_module, caller_operation_id, wake_key, chain_id, fwss, sender, target,
				 value, gas_limit, calldata, expected_entry_count)
			VALUES ($1::text::uuid, 'client', $1::text::uuid, $1::text::uuid, $2, $3, $4, $3, 0, 1, '\x01'::bytea, $7)
			RETURNING id
		)
		INSERT INTO client_admissions
			(id, transaction_request_id, client, chain_id, fwss, payer, payee, add_nonce, create_nonce,
			 client_dataset_id, client_dataset_ref, binding, entry_count)
		SELECT request.id, request.id, $8, $2, $3, $4, $5, dataset.client_dataset_id + 1, dataset.client_dataset_id,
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
				INSERT INTO client_uploads (client, chain_id, fwss, provider_id, provider_scope, creation_deadline, max_size, piece_cid, piece_size)
				VALUES ($2, $3, $4, 'A', 'scope-a', clock_timestamp() + interval '1 hour', $5::numeric, $6, $5)
				RETURNING id
			)
			INSERT INTO client_entries (admission_id, entry_index, client, chain_id, fwss, upload_id, piece_cid)
			SELECT $1::text::uuid, $7, $2, $3, $4, upload.id, $8 FROM upload`,
			admissionID, client, binding.ChainID, binding.FWSS, int64(piece.RawSize()), cid, i, piece.Bytes); err != nil {
			return err
		}
	}
	return store.WakeProtection(ctx, tx, entries, placementprofile.Standard)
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
	registerTestDataset(t, ctx, left, binding, "A", "scope-a", a.dataset)
	bDataset := registerTestDataset(t, ctx, left, binding, "B", "scope-b", b.dataset)
	registerTestDataset(t, ctx, left, binding, "C", "scope-c", c.dataset)
	cfg := Config{Binding: binding, Assessment: testAssessment("A", "B", "C"), Providers: []Provider{
		{ID: "A", Scope: "scope-a", Operations: a, RetrievalURL: "https://a.test/piece"},
		{ID: "B", Scope: "scope-b", Operations: b, RetrievalURL: "https://b.test/piece"},
		{ID: "C", Scope: "scope-c", Operations: c, RetrievalURL: "https://c.test/piece"},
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
		{PieceCID: p, ProviderID: "A", ProviderScope: "scope-a", AccessMode: PublicSource,
			RetrievalURL: "https://a.test/piece/" + p, ObservedAt: now, RetainedUntil: now.Add(5 * time.Minute)},
		{PieceCID: q, ProviderID: "A", ProviderScope: "scope-a", AccessMode: PublicSource,
			RetrievalURL: "https://a.test/piece/" + q, ObservedAt: now, RetainedUntil: now.Add(time.Hour)},
	}
	apply := func(store *Store, keys []string, fn func(pgx.Tx) error) {
		t.Helper()
		if err := store.begin(ctx, func(tx pgx.Tx) error {
			if err := store.LockProtection(ctx, tx, keys, placementprofile.Standard); err != nil {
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
	assertProgress(takeover, p, nil, providers)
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
				_, err = worker.store.pool.Exec(ctx, `UPDATE storage_placements SET commit_by = clock_timestamp()
					WHERE state = 'ready' AND commit_by > clock_timestamp()`)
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
			'placements', (SELECT json_agg(ARRAY[provider_id, state]) FROM storage_placements),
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
	add := a.adds[0]
	batch := add.ID
	var digest []byte
	if err := right.pool.QueryRow(ctx, `SELECT authorization_digest FROM tx_fwss_nonce_claims
		WHERE owner_module = 'storage' AND operation_id = $1::text::uuid AND role = 'add' AND nonce = $2::numeric`, batch, add.Nonce).Scan(&digest); err != nil {
		t.Fatal(err)
	}
	// Reproduce the original digest input, including a quoted chain ID and
	// unquoted unsigned identifiers, so retained authorizations stay identical.
	wantDigest := sha256.Sum256(fmt.Appendf(nil,
		`{"ID":%q,"ProviderID":"A","ProviderScope":"scope-a","Binding":{"ChainID":"314159","FWSS":%q,"Verifier":%q,"FilecoinPay":%q,"Payer":%q},"Nonce":%d,"DataSetID":%d,"ClientDataSetID":%d,"PieceCIDs":[%q,%q]}`,
		batch, binding.FWSS, binding.Verifier, binding.FilecoinPay, binding.Payer, add.Nonce,
		add.Creation.DataSetID, add.Creation.ClientDataSetID, add.PieceCIDs[0], add.PieceCIDs[1]))
	if !slices.Equal(digest, wantDigest[:]) {
		t.Fatalf("frozen add digest = %x, want %x", digest, wantDigest)
	}
	assertMembership := func(id string, expected []uint64) {
		t.Helper()
		rows, err := right.pool.Query(ctx, `SELECT m.dataset_id::numeric, m.piece_id::numeric FROM storage_batch_entries e
			JOIN storage_established_placements m ON m.id = e.placement_id
			WHERE e.batch_id = $1::text::uuid ORDER BY e.entry_index`, id)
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
	for range 2 {
		if planned, err := takeover.planOne(ctx); err != nil || !planned {
			t.Fatalf("orphaned batch entry was not replanned: %t, %v", planned, err)
		}
	}
	if _, err := right.pool.Exec(ctx, `UPDATE storage_placements SET commit_by = clock_timestamp() WHERE provider_id = 'A' AND state = 'ready'`); err != nil {
		t.Fatal(err)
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
	registerTestDataset(t, ctx, right, binding, "D", "scope-d", d.dataset)
	cfg.Assessment = testAssessment("A", "B", "C", "D")
	cfg.Providers = append(cfg.Providers, Provider{ID: "D", Scope: "scope-d", Operations: d, RetrievalURL: "https://d.test/piece"})
	future, err := NewWorker(right, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := right.pool.Exec(ctx, `UPDATE storage_staged_sources
		SET observed_at = clock_timestamp() - interval '2 hours', retained_until = clock_timestamp() - interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		if i >= 32 {
			t.Fatal("source wakes did not drain before dataset loss")
		}
		woke, err := future.wakeOneSource(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !woke {
			break
		}
	}
	if _, err := right.pool.Exec(ctx, `UPDATE piece_work SET plan_after = NULL`); err != nil {
		t.Fatal(err)
	}
	if err := right.MarkDatasetLost(ctx, bDataset); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if woke, err := future.wakeOneSource(ctx); err != nil || !woke {
			t.Fatalf("publish committed loss wake: woke=%v err=%v", woke, err)
		}
	}
	if planned, err := future.planOne(ctx); err != nil || !planned {
		t.Fatalf("committed-source plan: planned=%v err=%v", planned, err)
	}
	var pullID string
	if err := right.pool.QueryRow(ctx, `SELECT t.id::text FROM storage_transfers t
		JOIN storage_placements p ON p.id = t.placement_id
		WHERE p.provider_id = 'D' AND t.source_placement_id IS NOT NULL`).Scan(&pullID); err != nil {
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
	assertProgress(future, request.PieceCID, []string{"A", "C"}, []string{"D"})
	if _, err := right.pool.Exec(ctx, `UPDATE storage_placements SET commit_by = clock_timestamp() WHERE provider_id = 'D' AND state = 'ready'`); err != nil {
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

func TestCommitDeadlineKeepsUrgencyInsideRetention(t *testing.T) {
	now := time.Unix(1, 0)
	retained := now.Add(time.Hour)
	first, second, third := commitDeadline(now, retained, 0), commitDeadline(now, retained, 1), commitDeadline(now, retained, 2)
	if !first.Equal(now) || !second.After(first) || !third.After(second) {
		t.Fatalf("deadlines do not prioritize earlier copies: %v, %v, %v", first, second, third)
	}
	retained = now.Add(2*readyMargin + time.Second)
	if due := commitDeadline(now, retained, 2); !due.Equal(now.Add(time.Second)) {
		t.Fatalf("less urgent batch can outwait its source: %v", due)
	}
}
