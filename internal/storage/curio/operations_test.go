package curio

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/filecoin-project/rhizome/internal/platform/curio/commitment"
	"github.com/filecoin-project/rhizome/internal/storage"
)

func TestSubmitRejectsChangedOrUnfinalizedDataset(t *testing.T) {
	saved, err := json.Marshal(commitment.Operation{Kind: commitment.Add, DataSetID: 8, ClientDataSetID: 11})
	if err != nil {
		t.Fatal(err)
	}
	for name, creation := range map[string]*storage.Inclusion{
		"missing":            nil,
		"unfinalized":        {DataSetID: 8, ClientDataSetID: 11, Success: true, ProviderTracked: true},
		"different dataset":  {DataSetID: 9, ClientDataSetID: 11, Success: true, ProviderTracked: true, Finalized: true},
		"different creation": {DataSetID: 8, ClientDataSetID: 12, Success: true, ProviderTracked: true, Finalized: true},
	} {
		t.Run(name, func(t *testing.T) {
			// These must fail before attempting provider I/O.
			_, err := (Operations{}).Submit(t.Context(), saved, creation)
			if !errors.Is(err, commitment.ErrDatasetNotReady) {
				t.Fatalf("got %v, want dataset not ready", err)
			}
		})
	}
}
