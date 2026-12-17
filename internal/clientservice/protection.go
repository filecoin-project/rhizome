package clientservice

import (
	"bytes"
	"fmt"

	"github.com/filecoin-project/rhizome/internal/clientservice/internal/admission"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/jackc/pgx/v5/pgtype"
)

// SourceEvidence links each signed occurrence to a direct upload observation.
// Entries at the same provider can share one observation of the same piece.
type SourceEvidence struct {
	Sources  []storage.StagedSource
	ForEntry []int // Index into Sources, in signed entry order.
}

func (e SourceEvidence) bindEntries(entries []Entry) (admission.CreateEntriesParams, error) {
	var rows admission.CreateEntriesParams
	if len(e.ForEntry) != len(entries) {
		return rows, fmt.Errorf("%w: expected one source binding per entry", ErrInvalid)
	}
	rows.UploadIds = make([]pgtype.UUID, len(entries))
	rows.PieceCids = make([][]byte, len(entries))
	rows.ProviderIds = make([]string, len(entries))
	used := make([]bool, len(e.Sources))
	for i, entry := range entries {
		if err := rows.UploadIds[i].Scan(entry.UploadID); err != nil || rows.UploadIds[i].String() != entry.UploadID {
			return rows, ErrNotFound
		}
		index := e.ForEntry[i]
		if index < 0 || index >= len(e.Sources) {
			return rows, fmt.Errorf("%w: entry %d has no source", ErrInvalid, i)
		}
		source := &e.Sources[index]
		if !bytes.Equal(entry.PieceCID, source.PieceCID) || source.Reference != "" ||
			source.ObservedAt.IsZero() || !source.RetainedUntil.After(source.ObservedAt) {
			return rows, fmt.Errorf("%w: entry %d lacks matching direct-upload evidence", ErrInvalid, i)
		}
		used[index] = true
		// CreateEntries joins each upload against this provider, client and chain.
		rows.ProviderIds[i], rows.PieceCids[i] = source.ProviderID, entry.PieceCID
	}
	// Storage merges every supplied observation, including newer ones for the same key.
	for i, bound := range used {
		if !bound {
			return rows, fmt.Errorf("%w: source %d has no matching entry", ErrInvalid, i)
		}
	}
	return rows, nil
}
