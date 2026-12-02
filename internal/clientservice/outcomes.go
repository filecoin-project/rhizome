package clientservice

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/filecoin-project/rhizome/internal/clientservice/internal/admission"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func (s *Store) acceptProtection(ctx context.Context, tx pgx.Tx, pieces []string, a Acceptance) error {
	if err := s.storage.LockProtection(ctx, tx, pieces, a.RequiredProfile); err != nil {
		return err
	}
	seen := make(map[storage.StagedSource]struct{}, len(a.Entries))
	staged := make([]storage.StagedSource, 0, len(a.Entries))
	for _, entry := range a.Entries {
		source := storage.StagedSource{
			PieceCID: entry.PieceCID, ProviderID: string(entry.ProviderID), RetrievalURL: entry.RetrievalURL,
			ProviderScope: entry.ProviderScope, AccessMode: storage.PublicSource,
			ObservedAt: entry.ObservedAt, RetainedUntil: entry.RetainedUntil,
		}
		if _, exists := seen[source]; exists {
			continue
		}
		seen[source] = struct{}{}
		staged = append(staged, source)
	}
	// Merge same-source observations in evidence order, not signed entry order.
	slices.SortStableFunc(staged, func(a, b storage.StagedSource) int {
		return a.ObservedAt.Compare(b.ObservedAt)
	})
	if err := s.storage.AcceptStagedSources(ctx, tx, staged, a.MinimumSourceUntil); err != nil {
		return err
	}
	return s.storage.WakeProtection(ctx, tx, pieces, a.RequiredProfile)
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

func (s *Store) applyOutcome(ctx context.Context, work admission.DueOutcomesRow) error {
	return s.begin(ctx, func(tx pgx.Tx) error {
		basis, err := s.transactions.LockBasis(ctx, tx, work.ChainID)
		if err != nil {
			return err
		}
		q := s.q.WithTx(tx)
		if _, err := q.LockAdmissionDataset(ctx, work.AdmissionID); err != nil {
			return err
		}
		current, err := q.LockAdmission(ctx, work.AdmissionID)
		if err != nil {
			return err
		}
		cids, err := q.EntryPieces(ctx, work.AdmissionID)
		if err != nil {
			return err
		}
		pieces := make([]string, len(cids))
		for i, data := range cids {
			piece, err := piececid.ParseBinary(data)
			if err != nil {
				return err
			}
			pieces[i] = piece.String()
		}
		if err := s.storage.LockProtection(ctx, tx, pieces, current.RequiredProfile); err != nil {
			return err
		}
		due, err := s.transactions.ConsumeApplication(ctx, tx, current.TransactionRequestID)
		if err != nil || !due {
			return err
		}
		outcome, err := s.transactions.ReadOutcome(ctx, tx, current.TransactionRequestID, basis)
		if err != nil {
			return err
		}
		if outcome.RevalidationRequired || outcome.Revision == current.AppliedOutcomeRevision {
			return nil
		}
		if outcome.InclusionRevision != 0 && current.CurrentInclusionRevision.Int64 != outcome.InclusionRevision {
			receipt := outcome.Receipt
			first, err := inclusionStart(receipt, current.DatasetID, current.EntryCount)
			if err != nil {
				return err
			}
			n, err := q.InsertInclusion(ctx, admission.InsertInclusionParams{
				AdmissionID: work.AdmissionID, InclusionRevision: outcome.InclusionRevision, DatasetID: *receipt.DatasetID,
				BlockHash: receipt.BlockHash, BlockNumber: receipt.BlockNumber, TransactionHash: receipt.TxHash,
				FirstPieceID: first, EntryCount: current.EntryCount,
			})
			if err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("%w: inclusion does not match admission", ErrInvalid)
			}
		}
		failed := outcome.Stopped || outcome.Canceled || outcome.Receipt != nil && !outcome.Receipt.Success
		if err := q.ApplyOutcome(ctx, admission.ApplyOutcomeParams{ID: work.AdmissionID, OutcomeRevision: outcome.Revision,
			Failed: failed, InclusionRevision: pgtype.Int8{Int64: outcome.InclusionRevision, Valid: outcome.InclusionRevision != 0}}); err != nil {
			return err
		}
		if failed != current.Failed {
			if err := s.storage.WakeProtection(ctx, tx, pieces, current.RequiredProfile); err != nil {
				return err
			}
		}
		if s.wakeProofWork != nil {
			if err := s.wakeProofWork(ctx, tx, current.ClientDatasetRef); err != nil {
				return err
			}
		}
		return nil
	})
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
