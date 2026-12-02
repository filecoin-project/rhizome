package curio

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/curio/commitment"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

func TestSubmitRejectsChangedOrUnfinalizedDataset(t *testing.T) {
	clientID := uint256.Int{0: 0x80, 31: 11}
	saved, err := json.Marshal(commitment.Operation{DataSetID: 8, ClientDataSetID: clientID,
		Nonce: 12, PieceCount: 1, Body: []byte("{}")})
	if err != nil {
		t.Fatal(err)
	}
	hash := common.HexToHash("0xcd").Hex()
	block := common.HexToHash("0xab").Hex()
	for name, creation := range map[string]*storage.Inclusion{
		"missing":            nil,
		"unfinalized":        {DataSetID: 8, ClientDataSetID: clientID, Success: true, TxHash: hash, BlockHash: block},
		"different dataset":  {DataSetID: 9, ClientDataSetID: clientID, Success: true, TxHash: hash, BlockHash: block, Finalized: true},
		"different creation": {DataSetID: 8, ClientDataSetID: uint256.FromUint64(11), Success: true, TxHash: hash, BlockHash: block, Finalized: true},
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

func TestObserveDoesNotUsePreviousEvidenceWithoutAnOriginalHash(t *testing.T) {
	prior := &storage.Inclusion{TxHash: common.HexToHash("0xcd").Hex(), BlockHash: common.HexToHash("0xab").Hex(),
		BlockNumber: 42, DataSetID: 8, ClientDataSetID: uint256.FromUint64(11), Success: true, Finalized: true}
	got, err := (Operations{}).Observe(t.Context(), nil, "", nil, prior)
	if got != (storage.Observation{}) || err != nil {
		t.Fatalf("missing status key observation = %+v, %v", got, err)
	}
}
