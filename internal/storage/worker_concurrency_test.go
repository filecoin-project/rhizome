package storage

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/filecoin-project/rhizome/internal/db"
	"github.com/filecoin-project/rhizome/internal/testdb"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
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
	if err := db.Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	left, right := New(pools[0]), New(pools[1])
	binding := Binding{ChainID: "314159", Genesis: hash(1), FWSS: fmt.Sprintf("0x%040x", 1), Verifier: fmt.Sprintf("0x%040x", 2),
		FilecoinPay: fmt.Sprintf("0x%040x", 3), Payer: fmt.Sprintf("0x%040x", 4)}
	if err := left.begin(ctx, func(tx pgx.Tx) error { return left.InstallBinding(ctx, tx, binding) }); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	retainedUntil := now.Add(time.Hour)
	addInterest := func(index int, cid, provider string) {
		t.Helper()
		if err := right.begin(ctx, func(tx pgx.Tx) error {
			if err := right.LockPieces(ctx, tx, []string{cid}); err != nil {
				return err
			}
			return right.ApplyInterests(ctx, tx, []Interest{{
				AdmissionID: "00000000-0000-4000-8000-000000000001", EntryIndex: index, PieceCID: cid, ProviderID: provider,
				RetrievalURL: "https://source.test/piece/" + cid, ObservedAt: now, RetainedUntil: retainedUntil, Protect: true,
			}})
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
	cfg := Config{Binding: binding, Providers: []Provider{{ID: "B", Scope: "test-B", Operations: held}},
		ClaimFWSS: func(ctx context.Context, tx pgx.Tx, id string, nonce uint64, pieces []string, digest []byte) error {
			var operation pgtype.UUID
			if err := operation.Scan(id); err != nil {
				return err
			}
			role := "create"
			if len(pieces) > 0 {
				role = "add"
			}
			return txmanager.ClaimFWSS(ctx, tx, "storage", operation, []txmanager.FWSSClaim{{ChainID: binding.ChainID,
				FWSS: binding.FWSS, Payer: binding.Payer, Nonce: number(nonce), Role: role, AuthorizationDigest: digest}})
		}}
	worker, err := NewWorker(left, cfg)
	if err != nil {
		t.Fatal(err)
	}
	first := testPiece(t, 1)
	addInterest(0, first, "A")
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

	// A second interest already parked at B requires both planning and freezing
	// to publish a dataset intent. The pull stays blocked until we see it.
	addInterest(1, testPiece(t, 2), "B")
	waitCtx, cancelWait := context.WithTimeout(ctx, 3*time.Second)
	defer cancelWait()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	var datasetID string
	for {
		err := right.pool.QueryRow(waitCtx, `SELECT current_id::text FROM storage_dataset_slots
			WHERE provider_id = 'B' AND current_id IS NOT NULL`).Scan(&datasetID)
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
	if err := right.pool.QueryRow(ctx, `SELECT t.finished_at IS NULL AND t.result IS NULL AND
		w.generation = $2 AND w.lease_until > clock_timestamp() AND
		NOT EXISTS (SELECT 1 FROM storage_staged_sources WHERE reference = 'stale'),
		EXISTS (SELECT 1 FROM storage_io WHERE id = $3::text::uuid AND kind = 'backend'
			AND generation = 0 AND lease_until IS NULL AND due_at <= clock_timestamp())
		FROM storage_transfers t JOIN storage_io w USING (id) WHERE t.id = $1::text::uuid`, original.ID, claim.generation, datasetID).
		Scan(&untouched, &queued); err != nil || !untouched || !queued {
		t.Fatalf("stale pull must leave the new lease untouched and the backend operation unclaimed: untouched=%t queued=%t, %v", untouched, queued, err)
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
	if err := right.pool.QueryRow(ctx, `SELECT t.finished_at IS NOT NULL AND t.result ->> 'StagingReference' = 'recovered'
		AND p.state = 'ready' AND w.lease_until IS NULL
		FROM storage_transfers t JOIN storage_placements p ON p.id = t.placement_id JOIN storage_io w ON w.id = t.id
		WHERE t.id = $1::text::uuid`, original.ID).Scan(&recovered); err != nil || !recovered {
		t.Fatalf("takeover did not commit the recovered pull: %t, %v", recovered, err)
	}
}
