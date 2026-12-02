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
	w, err := NewWorker(freezer, Config{
		Binding: binding, Assessment: testAssessment("A"),
		Providers: []Provider{{ID: "A", Scope: "scope-a", RetrievalURL: "https://a.test/piece",
			Operations: &protectionSP{id: "A", dataset: 21}}},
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
	const admission = "00000000-0000-4000-8000-000000000001"
	now := time.Now()
	sources := make([]StagedSource, len(pieces))
	interests := make([]Interest, len(pieces))
	for i, piece := range pieces {
		interests[i] = Interest{AdmissionID: admission, EntryIndex: i, PieceCID: piece, Protect: true}
		sources[i] = StagedSource{PieceCID: piece, ProviderID: "A",
			RetrievalURL: "https://a.test/piece/" + piece, ObservedAt: now, RetainedUntil: now.Add(time.Hour)}
	}
	if err := writer.begin(ctx, func(tx pgx.Tx) error {
		if err := writer.LockPieces(ctx, tx, pieces); err != nil {
			return err
		}
		if err := writer.RecordStagedSources(ctx, tx, sources); err != nil {
			return err
		}
		return writer.ApplyInterests(ctx, tx, interests)
	}); err != nil {
		t.Fatal(err)
	}
	for range pieces {
		if planned, err := w.planOne(ctx); err != nil || !planned {
			t.Fatalf("plan staged piece: work=%v, err=%v", planned, err)
		}
	}
	if created, err := w.freezeOne(ctx); err != nil || !created {
		t.Fatalf("freeze creation: work=%v, err=%v", created, err)
	}
	advanceCreation := func() {
		t.Helper()
		if _, err := writer.pool.Exec(ctx, `UPDATE storage_io SET due_at = statement_timestamp()`); err != nil {
			t.Fatal(err)
		}
		claim, err := freezer.claimIO(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.advanceBackend(ctx, claim); err != nil {
			t.Fatal(err)
		}
	}
	for range 4 { // Prepare, submit, observe inclusion, then observe finality.
		advanceCreation()
	}
	if _, err := writer.pool.Exec(ctx, `UPDATE storage_placements SET commit_by = statement_timestamp() -
		CASE WHEN piece_cid = $1 THEN interval '2 seconds' ELSE interval '1 second' END`, want.Bytes); err != nil {
		t.Fatal(err)
	}

	tx, err := writer.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := writer.LockPieces(ctx, tx, []string{withdrawn}); err != nil {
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
	if err := writer.ApplyInterests(ctx, tx, []Interest{{AdmissionID: admission, PieceCID: withdrawn}}); err != nil {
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
}
