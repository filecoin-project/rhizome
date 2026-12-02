package storage

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/jackc/pgx/v5"
)

func TestPostgresBatchFreezeRechecksWithdrawalAfterLock(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 3)
	if err := postgres.Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	writer, freezer := New(pools[0]), New(pools[1])
	binding := Binding{ChainID: 314159, FWSS: fmt.Sprintf("0x%040x", 1), Verifier: fmt.Sprintf("0x%040x", 2),
		FilecoinPay: fmt.Sprintf("0x%040x", 3), Payer: fmt.Sprintf("0x%040x", 4)}
	installTestDeployment(t, ctx, pools[0], binding)
	if err := writer.begin(ctx, func(tx pgx.Tx) error { return writer.InstallBinding(ctx, tx, binding) }); err != nil {
		t.Fatal(err)
	}
	registerTestDataset(t, ctx, writer, binding, "A", 21)
	sp := &protectionSP{id: "A", dataset: 21}
	w, err := NewWorker(freezer, Config{
		Binding: binding, Assessment: testAssessment("A"),
		Providers: []Provider{{ID: "A", Payee: testProviderPayee("A"), RetrievalURL: "https://a.test/piece", Operations: sp}},
	})
	if err != nil {
		t.Fatal(err)
	}

	withdrawn := testPiece(t, 1)
	want, err := piececid.ParseText(testPiece(t, 2))
	if err != nil {
		t.Fatal(err)
	}
	padded := bytes.Clone(want.Bytes)
	padded[5] = 1 // Same commitment root, different CID and later deadline.
	later, err := piececid.ParseBinary(padded)
	if err != nil {
		t.Fatal(err)
	}
	pieces := []string{withdrawn, want.String(), later.String()}
	const withdrawnAdmission = "00000000-0000-4000-8000-000000000001"
	const remainingAdmission = "00000000-0000-4000-8000-000000000002"
	now := time.Now()
	sources := make([]StagedSource, len(pieces))
	for i, piece := range pieces {
		sources[i] = StagedSource{PieceCID: piece, ProviderID: "A", AccessMode: PublicSource,
			RetrievalURL: "https://a.test/piece/" + piece, ObservedAt: now, RetainedUntil: now.Add(time.Hour)}
	}
	if err := writer.begin(ctx, func(tx pgx.Tx) error {
		if err := writer.ScheduleProtection(ctx, tx, pieces, placementprofile.Standard); err != nil {
			return err
		}
		if err := writer.RecordStagedSources(ctx, tx, sources); err != nil {
			return err
		}
		if err := setTestDemand(t, ctx, writer, tx, binding, withdrawnAdmission, pieces[:1]); err != nil {
			return err
		}
		return setTestDemand(t, ctx, writer, tx, binding, remainingAdmission, pieces[1:])
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.pool.Exec(ctx, `UPDATE storage_staged_sources SET staged_at = statement_timestamp() -
		CASE WHEN piece_cid = $1 THEN interval '2 seconds' ELSE interval '1 second' END`, want.Bytes); err != nil {
		t.Fatal(err)
	}

	tx, err := writer.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := writer.ScheduleProtection(ctx, tx, []string{withdrawn}, placementprofile.Standard); err != nil {
		t.Fatal(err)
	}
	type freezeResult struct {
		work bool
		err  error
	}
	result := make(chan freezeResult, 1)
	go func() {
		work, err := w.freezeOne(ctx)
		result <- freezeResult{work, err}
	}()

	// The freezer must have selected this placement before its coordinating
	// lock blocks, so a no-op due to discovering the withdrawal cannot pass.
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	pid := int32(tx.Conn().PgConn().PID())
	for {
		var blocked bool
		err := pools[2].QueryRow(wait, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND $1::integer = ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case got := <-result:
			t.Fatalf("freezer did not wait for the candidate lock: %+v", got)
		case <-ticker.C:
		case <-wait.Done():
			t.Fatal(wait.Err())
		}
	}
	if err := setTestDemand(t, ctx, writer, tx, binding, withdrawnAdmission, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := <-result; got.err != nil || !got.work {
		t.Fatalf("freeze remaining ready piece: %+v", got)
	}
	rows, err := writer.pool.Query(ctx, `SELECT piece_cid FROM storage_batch_entries`)
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil || len(frozen) != 1 || !bytes.Equal(frozen[0], want.Bytes) {
		t.Fatalf("frozen pieces = %x, err=%v; want only %x", frozen, err, want.Bytes)
	}
	// A later withdrawal may leave a surplus placement, but cannot veto an
	// otherwise applicable frozen batch or change its entries.
	if err := writer.begin(ctx, func(tx pgx.Tx) error {
		if err := writer.ScheduleProtection(ctx, tx, pieces[1:], placementprofile.Standard); err != nil {
			return err
		}
		return setTestDemand(t, ctx, writer, tx, binding, remainingAdmission, nil)
	}); err != nil {
		t.Fatal(err)
	}
	f := &backendTest{t: t, ctx: ctx, first: w, second: w}
	var batch string
	if err := writer.pool.QueryRow(ctx, `SELECT id::text FROM storage_batches`).Scan(&batch); err != nil {
		t.Fatal(err)
	}
	f.advance(w, batch)
	f.advance(w, batch)
	if len(sp.adds) != 1 || sp.adds[0].ID != batch || len(sp.adds[0].PieceCIDs) != 1 || sp.adds[0].PieceCIDs[0] != want.String() {
		t.Fatalf("withdrawal after freeze changed the submitted batch: %+v", sp.adds)
	}
}

func TestPostgresBackendRechecksStagedSourceAfterLock(t *testing.T) {
	for _, phase := range []string{"freeze", "first issue"} {
		t.Run(phase, func(t *testing.T) {
			f := newBackendTest(t)
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			run := func() error {
				if frozen, err := f.first.freezeOne(ctx); err != nil || frozen {
					return fmt.Errorf("freeze after source loss: frozen=%v, err=%v", frozen, err)
				}
				return nil
			}
			var batch string
			if phase == "first issue" {
				batch = f.newBatch()
				f.advance(f.first, batch) // Persist the signed request without issue.
				claim := f.claim(batch)
				run = func() error { return f.first.advanceBackend(ctx, claim) }
			}
			tx, err := f.second.store.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(f.ctx) }()
			if _, err := tx.Exec(ctx, `UPDATE storage_staged_sources SET unavailable_at = clock_timestamp()
				WHERE retrieval_url = $1`, "https://a.test/piece/"+f.piece); err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			go func() { result <- run() }()
			wait, stopWaiting := context.WithTimeout(ctx, 2*time.Second)
			defer stopWaiting()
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
				case err := <-result:
					t.Fatalf("%s did not wait for the exact staged source: %v", phase, err)
				case <-ticker.C:
				case <-wait.Done():
					t.Fatal(wait.Err())
				}
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			if batch != "" {
				var retiredUnissued bool
				if err := f.second.store.pool.QueryRow(ctx, `SELECT issued_at IS NULL AND abandoned_at IS NOT NULL
					FROM storage_batches WHERE id = $1::text::uuid`, batch).Scan(&retiredUnissued); err != nil || !retiredUnissued || len(f.sp.adds) != 0 {
					t.Fatalf("backend issued despite known staging loss: retired unissued=%t, POSTs=%d, err=%v", retiredUnissued, len(f.sp.adds), err)
				}
			}
		})
	}
}
