package clientservice

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/filecoin-project/rhizome/internal/clientservice/internal/admission"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func (s *Store) acceptInterests(ctx context.Context, tx pgx.Tx, id pgtype.UUID, pieces []string, entries []Entry) error {
	if err := s.storage.LockPieces(ctx, tx, pieces); err != nil {
		return err
	}
	seen := make(map[storage.StagedSource]struct{}, len(entries))
	staged := make([]storage.StagedSource, 0, len(entries))
	for _, entry := range entries {
		source := storage.StagedSource{
			PieceCID: entry.PieceCID, ProviderID: string(entry.ProviderID), RetrievalURL: entry.RetrievalURL,
			ObservedAt: entry.ObservedAt, RetainedUntil: entry.RetainedUntil,
		}
		if _, exists := seen[source]; exists {
			continue
		}
		seen[source] = struct{}{}
		staged = append(staged, source)
	}
	// Storage applies the loss cutoff to each observation and merges guarantees.
	slices.SortStableFunc(staged, func(a, b storage.StagedSource) int {
		return a.ObservedAt.Compare(b.ObservedAt)
	})
	if err := s.storage.RecordStagedSources(ctx, tx, staged); err != nil {
		return err
	}
	return s.storage.ApplyInterests(ctx, tx, entryInterests(id, pieces, true))
}

func entryInterests(id pgtype.UUID, pieces []string, protect bool) []storage.Interest {
	interests := make([]storage.Interest, len(pieces))
	admissionID := id.String()
	for i, piece := range pieces {
		interests[i] = storage.Interest{AdmissionID: admissionID, EntryIndex: i, PieceCID: piece, Protect: protect}
	}
	return interests
}

const outcomeBatchSize = 32

// RunOutcomes discovers and applies durable Client wakes. Each application is
// SQL-only and active-active safe; discovery does not claim or lock wake rows.
func (s *Store) RunOutcomes(ctx context.Context) error {
	scan := time.NewTicker(150 * time.Millisecond)
	defer scan.Stop()
	cursor := initialOutcomeCursor()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-scan.C:
		}
		query, cancel := context.WithTimeout(ctx, 2*time.Second)
		rows, err := s.q.DueOutcomes(query, cursor)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "admission outcome discovery failed", "error", err)
			}
			continue
		}
		for _, row := range rows {
			apply, cancel := context.WithTimeout(ctx, 2*time.Second)
			err := s.applyOutcome(apply, row)
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "admission outcome remains due", "admission_id", row.AdmissionID.String(), "error", err)
			}
		}
		if len(rows) < outcomeBatchSize {
			cursor = initialOutcomeCursor()
		} else {
			last := rows[len(rows)-1]
			cursor = admission.DueOutcomesParams{AfterDue: last.DueAt, AfterID: last.AdmissionID}
		}
	}
}

func initialOutcomeCursor() admission.DueOutcomesParams {
	return admission.DueOutcomesParams{
		AfterDue: pgtype.Timestamptz{Valid: true, InfinityModifier: pgtype.NegativeInfinity},
		AfterID:  pgtype.UUID{Valid: true},
	}
}

var errWakeNotDue = errors.New("admission outcome wake is no longer due")

func (s *Store) applyOutcome(ctx context.Context, work admission.DueOutcomesRow) error {
	err := s.begin(ctx, func(tx pgx.Tx) error {
		basis, err := s.transactions.LockBasis(ctx, tx, work.ChainID)
		if err != nil {
			return err
		}
		q := s.q.WithTx(tx)
		current, err := q.LockAdmission(ctx, work.AdmissionID)
		if err != nil {
			return err
		}
		pieces, err := q.EntryPieces(ctx, work.AdmissionID)
		if err != nil {
			return err
		}
		if err := s.storage.LockPieces(ctx, tx, pieces); err != nil {
			return err
		}
		outcome, err := s.transactions.ReadOutcome(ctx, tx, current.TransactionRequestID, basis)
		if err != nil {
			return err
		}
		if outcome.RevalidationRequired || outcome.Revision == current.AppliedOutcomeRevision {
			return consumeOutcomeWake(ctx, q, work.AdmissionID)
		}
		if outcome.InclusionRevision != 0 && current.CurrentInclusionRevision.Int64 != outcome.InclusionRevision {
			receipt := outcome.Receipt
			first, err := inclusionStart(receipt, current.DatasetID, current.EntryCount)
			if err != nil {
				return err
			}
			n, err := q.InsertInclusion(ctx, admission.InsertInclusionParams{
				AdmissionID: work.AdmissionID, InclusionRevision: outcome.InclusionRevision, DatasetID: *receipt.DatasetID,
				BlockHash: receipt.BlockHash, FirstPieceID: first, EntryCount: current.EntryCount,
			})
			if err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("%w: inclusion does not match admission", ErrInvalid)
			}
		}
		failed := outcome.Receipt != nil && !outcome.Receipt.Success
		if failed != current.Failed {
			if err := s.storage.ApplyInterests(ctx, tx, entryInterests(work.AdmissionID, pieces, !failed)); err != nil {
				return err
			}
		}
		if err := q.ApplyOutcome(ctx, admission.ApplyOutcomeParams{ID: work.AdmissionID, OutcomeRevision: outcome.Revision,
			Failed: failed, InclusionRevision: pgtype.Int8{Int64: outcome.InclusionRevision, Valid: outcome.InclusionRevision != 0}}); err != nil {
			return err
		}
		return consumeOutcomeWake(ctx, q, work.AdmissionID)
	})
	if errors.Is(err, errWakeNotDue) {
		return nil
	}
	return err
}

func inclusionStart(receipt *txmanager.Receipt, dataset *uint64, count int32) (uint64, error) {
	if receipt == nil || !receipt.Success || receipt.DatasetID == nil ||
		(dataset != nil && *dataset != *receipt.DatasetID) || count <= 0 || len(receipt.PieceIDs) != int(count) {
		return 0, fmt.Errorf("%w: inclusion does not match the admitted entries or dataset", ErrInvalid)
	}
	first := receipt.PieceIDs[0]
	if first > math.MaxUint64-uint64(count-1) {
		return 0, fmt.Errorf("%w: assigned piece ID range overflows uint64", ErrInvalid)
	}
	for i, id := range receipt.PieceIDs[1:] {
		if id != first+uint64(i)+1 {
			return 0, fmt.Errorf("%w: assigned piece IDs are not contiguous and ordered", ErrInvalid)
		}
	}
	return first, nil
}

func consumeOutcomeWake(ctx context.Context, q *admission.Queries, id pgtype.UUID) error {
	count, err := q.ConsumeOutcomeWake(ctx, id)
	if err == nil && count == 0 {
		return errWakeNotDue
	}
	return err
}
