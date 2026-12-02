package clientservice

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/filecoin-project/rhizome/internal/clientservice/internal/admission"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
)

func nextOutcome(t *testing.T, ctx context.Context, s *Store, id string) admission.DueOutcomesRow {
	t.Helper()
	for _, row := range must(s.q.DueOutcomes(ctx, initialOutcomeCursor()))(t) {
		if row.AdmissionID.String() == id {
			return row
		}
	}
	t.Fatalf("no durable outcome wake for %s", id)
	return admission.DueOutcomesRow{}
}

type pausingStorage struct {
	Storage
	atRelease chan uint32
	resume    chan struct{}
}

func (s *pausingStorage) WakeProtection(ctx context.Context, tx pgx.Tx, pieces []string, profile string) error {
	if len(pieces) != 0 {
		s.atRelease <- tx.Conn().PgConn().PID()
		select {
		case <-s.resume:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.Storage.WakeProtection(ctx, tx, pieces, profile)
}

func TestPostgresOutcomeRacePreservesReorgWakeAndSharedDemand(t *testing.T) {
	ctx, writer, reader := newAdmissionStores(t)
	blocking := &pausingStorage{Storage: reader.storage, atRelease: make(chan uint32, 1), resume: make(chan struct{})}
	reader.storage = blocking
	resume := sync.OnceFunc(func() { close(blocking.resume) })
	defer resume()

	constraints := testUploadConstraints()
	admit := func(client, nonce string, dataset uint64, pieces ...string) Admission {
		t.Helper()
		u := must(writer.CreateDeploymentUpload(ctx, testDeployment, client, "provider-A", testUploadScope, constraints))(t)
		saved := must(reader.GetDeploymentUpload(ctx, testDeployment, client, u.ID))(t)
		if saved.ProviderID != "provider-A" || saved.ProviderScope != testUploadScope || saved.Constraints.MaxSize != constraints.MaxSize ||
			!saved.Constraints.CreationDeadline.Equal(constraints.CreationDeadline) {
			t.Fatalf("lost selected upload binding or grant constraints: %+v", saved)
		}
		return must(writer.Accept(ctx, withCreate(acceptance(u, nonce, pieces...), uint256.FromUint64(dataset))))(t)
	}
	alice := admit("alice", "100", 42, testPieceA, testPieceA)
	tm := writer.transactions
	claim := must(tm.ClaimDue(ctx, time.Minute))(t)
	must(tm.ReserveNonce(ctx, claim, 7))(t)
	requireError(t, tm.SaveSigned(ctx, claim, txmanager.SignedTx{Hash: "0x" + strings.Repeat("a", 64), Raw: []byte{1}}), nil)
	requireError(t, tm.RecordReceipt(ctx, claim, txmanager.Receipt{BlockHash: "0x" + strings.Repeat("b", 64), BlockNumber: 9}, 0), nil)
	claim = must(tm.ClaimDue(ctx, time.Minute))(t)
	bob := admit("bob", "101", 43, testPieceA)

	assertDemand := func(a Admission, protected, total int) {
		t.Helper()
		var haveProtected, haveTotal int
		err := writer.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE NOT a.failed), count(*)
			FROM client_entries e JOIN client_admissions a ON a.id = e.admission_id
			WHERE a.id = $1::text::uuid`, a.ID).Scan(&haveProtected, &haveTotal)
		requireError(t, err, nil)
		if haveProtected != protected || haveTotal != total {
			t.Fatalf("admission %s has %d/%d protected interests; want %d/%d", a.Client, haveProtected, haveTotal, protected, total)
		}
	}
	assertDemand(alice, 2, 2)
	assertDemand(bob, 1, 1)
	work := nextOutcome(t, ctx, reader, alice.ID)
	applied := make(chan error, 1)
	go func() { applied <- reader.applyOutcome(ctx, work) }()
	var consumerPID uint32
	select {
	case consumerPID = <-blocking.atRelease:
	case err := <-applied:
		t.Fatalf("failed outcome did not reach interest release: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	published := make(chan error, 1)
	go func() { published <- tm.ClearReceipt(ctx, claim, 0) }()
	// Verify the publisher is actually waiting on the consumer's transaction,
	// not merely running later because of goroutine scheduling.
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		err := writer.pool.QueryRow(wait, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE '%chain_reconciliation_basis%FOR NO KEY UPDATE%'
			AND $1::integer = ANY(pg_blocking_pids(pid)))`, int32(consumerPID)).Scan(&blocked)
		requireError(t, err, nil)
		if blocked {
			break
		}
		select {
		case err := <-published:
			t.Fatalf("orphan publication passed the in-flight consumer: %v", err)
		case <-ticker.C:
		case <-wait.Done():
			t.Fatal(wait.Err())
		}
	}
	resume()
	requireError(t, <-applied, nil)
	requireError(t, <-published, nil)
	reader.storage = blocking.Storage
	assertDemand(alice, 0, 2)
	assertDemand(bob, 1, 1)

	// The reorg published after the failure application consumed its wake.
	// A different replica can recover the new wake and restore only the original
	// demand, rather than producing duplicate interests for the repeated piece.
	requireError(t, writer.applyOutcome(ctx, nextOutcome(t, ctx, writer, alice.ID)), nil)
	assertDemand(alice, 2, 2)
	assertDemand(bob, 1, 1)
}

func TestPostgresStaleInclusionWakesAfterBranchRevalidation(t *testing.T) {
	ctx, writer, reader := newAdmissionStores(t)
	upload := must(writer.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-a", testUploadScope, testUploadConstraints()))(t)
	tm := writer.transactions
	settle := func(nonce, hash string, dataset uint64, receipt txmanager.Receipt, delay time.Duration) Admission {
		t.Helper()
		accepted := must(writer.Accept(ctx, withCreate(acceptance(upload, nonce), uint256.FromUint64(dataset))))(t)
		claim := must(tm.ClaimDue(ctx, time.Minute))(t)
		if claim.ID != accepted.ID {
			t.Fatalf("claimed %s, expected %s", claim.ID, accepted.ID)
		}
		must(tm.ReserveNonce(ctx, claim, 0))(t)
		requireError(t, tm.SaveSigned(ctx, claim, txmanager.SignedTx{Hash: hash, Raw: []byte{1}}), nil)
		requireError(t, tm.RecordReceipt(ctx, claim, receipt, delay), nil)
		return accepted
	}

	inclusion := txmanager.Receipt{BlockHash: "0x" + strings.Repeat("a", 64), BlockNumber: 8,
		Success: true, DatasetID: new(uint64(21)), PieceIDs: []uint64{0, 1, 2}}
	first := settle("102", "0x"+strings.Repeat("b", 64), 42, inclusion, time.Hour)
	orphan := settle("103", "0x"+strings.Repeat("c", 64), 43,
		txmanager.Receipt{BlockHash: "0x" + strings.Repeat("d", 64), BlockNumber: 9}, 0)
	claim := must(tm.ClaimDue(ctx, time.Minute))(t)
	if claim.ID != orphan.ID {
		t.Fatalf("recheck claimed %s, expected %s", claim.ID, orphan.ID)
	}
	requireError(t, tm.ClearReceipt(ctx, claim, time.Hour), nil)

	requireError(t, reader.applyOutcome(ctx, nextOutcome(t, ctx, reader, first.ID)), nil)
	if _, err := reader.CurrentDataset(ctx, first.Call.ChainID, first.DatasetRef); err != ErrNotFound {
		t.Fatalf("stale transaction result published a membership: %v", err)
	}
	for _, row := range must(reader.q.DueOutcomes(ctx, initialOutcomeCursor()))(t) {
		if row.AdmissionID.String() == first.ID {
			t.Fatal("stale wake was retained instead of awaiting transaction revalidation")
		}
	}
	claim = must(tm.ClaimDue(ctx, time.Minute))(t)
	if claim.ID != first.ID {
		t.Fatalf("stale admission was not immediately eligible for revalidation, got %s", claim.ID)
	}
	requireError(t, tm.RecordReceipt(ctx, claim, inclusion, time.Hour), nil)
	requireError(t, reader.applyOutcome(ctx, nextOutcome(t, ctx, reader, first.ID)), nil)
	current := must(reader.CurrentDataset(ctx, first.Call.ChainID, first.DatasetRef))(t)
	if member := must(reader.MembershipForDataset(ctx, first.Call.ChainID, current, 0))(t); member.PieceCID != testPieceA {
		t.Fatalf("revalidated outcome restored wrong membership: %+v", member)
	}
}
