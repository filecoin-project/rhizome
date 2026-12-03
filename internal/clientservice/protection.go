package clientservice

import (
	"context"
	"slices"

	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/jackc/pgx/v5"
)

func (s *Store) acceptProtection(ctx context.Context, tx pgx.Tx, pieces []string, a Acceptance) error {
	if err := s.storage.ScheduleProtection(ctx, tx, pieces, a.RequiredProfile); err != nil {
		return err
	}
	seen := make(map[storage.StagedSource]struct{}, len(a.Entries))
	staged := make([]storage.StagedSource, 0, len(a.Entries))
	for _, entry := range a.Entries {
		source := storage.StagedSource{
			PieceCID: entry.PieceCID, ProviderID: string(entry.ProviderID), RetrievalURL: entry.RetrievalURL,
			AccessMode: storage.PublicSource,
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
	return s.storage.AcceptStagedSources(ctx, tx, staged, a.MinimumSourceUntil)
}
