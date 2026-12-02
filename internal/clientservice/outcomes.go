package clientservice

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/filecoin-project/rhizome/internal/clientservice/internal/admission"
	"github.com/filecoin-project/rhizome/internal/platform/assert"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func (s *Store) acceptInterests(ctx context.Context, tx pgx.Tx, q *admission.Queries, id pgtype.UUID, pieces []string) error {
	if err := s.storage.LockPieces(ctx, tx, pieces); err != nil {
		return err
	}
	sources, err := q.AdmissionSources(ctx, id)
	if err != nil {
		return err
	}
	changes := make([]storage.Interest, len(sources))
	admissionID := id.String()
	for i, source := range sources {
		changes[i] = storage.Interest{AdmissionID: admissionID, EntryIndex: int(source.EntryIndex), PieceCID: source.PieceCid,
			ProviderID: source.ProviderID, RetrievalURL: (ProviderRoute{RetrievalURL: source.RetrievalUrl}).PieceURL(source.PieceCid),
			ObservedAt: source.ObservedAt.Time, RetainedUntil: source.RetainedUntil.Time, Protect: true}
	}
	return s.storage.ApplyInterests(ctx, tx, changes)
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
		sources, err := q.AdmissionSources(ctx, work.AdmissionID)
		if err != nil {
			return err
		}
		pieces := make([]string, len(sources))
		for i, source := range sources {
			pieces[i] = source.PieceCid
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
		if current.CurrentInclusionRevision.Valid && current.CurrentInclusionRevision.Int64 != outcome.InclusionRevision {
			// Retire in a separate commit. On a fork, two admissions may swap
			// membership IDs; neither new binding can block the other's retirement.
			if err := q.RemoveMemberships(ctx, work.AdmissionID); err != nil {
				return err
			}
			if err := q.ClearInclusion(ctx, work.AdmissionID); err != nil {
				return err
			}
			due, err := q.CheckOutcomeWake(ctx, work.AdmissionID)
			if err == nil && !due {
				return errWakeNotDue
			}
			return err
		}
		if outcome.InclusionRevision != 0 && !current.CurrentInclusionRevision.Valid {
			receipt := outcome.Receipt
			assert.That(ctx, receipt != nil && receipt.DatasetID != nil,
				"published client inclusion must have a dataset ID", "admission", work.AdmissionID, "revision", outcome.InclusionRevision)
			dataset := current.DatasetID
			if len(receipt.PieceIDs) != int(current.EntryCount) || dataset != nil && *dataset != *receipt.DatasetID {
				return errors.New("admission outcome does not match the admitted entries or dataset")
			}
			if err := q.InsertInclusion(ctx, admission.InsertInclusionParams{AdmissionID: work.AdmissionID,
				InclusionRevision: outcome.InclusionRevision, DatasetID: *receipt.DatasetID, BlockHash: receipt.BlockHash}); err != nil {
				return err
			}
			if err := q.InstallMemberships(ctx, admission.InstallMembershipsParams{AdmissionID: work.AdmissionID,
				InclusionRevision: outcome.InclusionRevision, PieceIds: receipt.PieceIDs}); err != nil {
				return err
			}
		}
		failed := outcome.Receipt != nil && !outcome.Receipt.Success
		if failed != current.Failed {
			changes := make([]storage.Interest, 0, len(sources))
			id := work.AdmissionID.String()
			for _, source := range sources {
				if source.ServiceRequested {
					changes = append(changes, storage.Interest{AdmissionID: id, EntryIndex: int(source.EntryIndex),
						PieceCID: source.PieceCid, Protect: !failed})
				}
			}
			if err := s.storage.ApplyInterests(ctx, tx, changes); err != nil {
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

func consumeOutcomeWake(ctx context.Context, q *admission.Queries, id pgtype.UUID) error {
	count, err := q.ConsumeOutcomeWake(ctx, id)
	if err == nil && count == 0 {
		return errWakeNotDue
	}
	return err
}
