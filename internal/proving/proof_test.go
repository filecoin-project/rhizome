package proving

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/platform/devnetwitness"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
)

func TestChallengeIndicesMatchSolidityPackedWidths(t *testing.T) {
	// Keccak over cast abi-encode --packed 'f(uint256,uint256,uint64)'
	// with seed 42, setId 9345, and slots 0..4, reduced mod 284353.
	want := []uint64{62046, 12929, 278054, 256969, 226920}
	indices := challengeIndices(t.Context(), common.BigToHash(uintArg(42)), 9345, 5, 284353)
	for i, n := range indices {
		if n.Uint64() != want[i] {
			t.Fatalf("slot %d challenged %s, want %d", i, n, want[i])
		}
	}
}

func TestCollectDeduplicatesWithoutReorderingVerifierSlots(t *testing.T) {
	piece, err := piececid.ParseText("bafkzcibcaabn4iqku7pqecmgm3z5djypffroztafkcbdtqhnguzi2jxdcmboyfy")
	if err != nil {
		t.Fatal(err)
	}
	// A four-leaf tree whose leaves begin with bytes 1, 2, 3, 4.
	left := common.HexToHash("ff55c97976a840b4ced964ed49e3794594ba3f675238b5fd25d282b60f70a114")
	right := common.HexToHash("ae71995c8dc6ad58e031bf776a57daf59b5811ae97179ac5e2091b0268522b3a")
	paths := []devnetwitness.Proof{
		{Leaf: [32]byte{1}, Siblings: [][32]byte{{2}, right}},
		{Leaf: [32]byte{2}, Siblings: [][32]byte{{1}, right}},
		{Leaf: [32]byte{3}, Siblings: [][32]byte{{4}, left}},
		{Leaf: [32]byte{4}, Siblings: [][32]byte{{3}, left}},
	}
	targets := []target{{Piece: 8, Leaf: 3}, {Piece: 2, Leaf: 1}, {Piece: 8, Leaf: 3}, {Piece: 8, Leaf: 0}}
	pieces := map[uint64]piececid.Piece{8: piece, 2: piece}
	t.Run("exact order and distinct bindings", func(t *testing.T) {
		wantRequests := map[uint64][]uint64{8: {3, 0}, 2: {1}}
		proofs, err := collect(t.Context(), func(_ context.Context, id uint64, got piececid.Piece, leaves []uint64) ([]devnetwitness.Proof, error) {
			want, ok := wantRequests[id]
			if !ok || got.String() != piece.String() || !slices.Equal(leaves, want) {
				return nil, errors.New("wrong piece binding or leaf batch")
			}
			delete(wantRequests, id)
			out := make([]devnetwitness.Proof, len(leaves))
			for i, leaf := range leaves {
				out[i] = paths[leaf]
			}
			return out, nil
		}, targets, pieces)
		if err != nil {
			t.Fatal(err)
		}
		var order []byte
		for _, proof := range proofs {
			order = append(order, proof.Leaf[0])
		}
		if !slices.Equal(order, []byte{4, 2, 4, 1}) {
			t.Fatalf("verifier leaf order %v, want [4 2 4 1]", order)
		}
	})
	t.Run("correct branch is not interchangeable across offsets", func(t *testing.T) {
		if _, err := collect(t.Context(), func(context.Context, uint64, piececid.Piece, []uint64) ([]devnetwitness.Proof, error) {
			return []devnetwitness.Proof{paths[0], paths[3]}, nil
		}, targets, pieces); err == nil {
			t.Fatal("accepted swapped branches")
		}
	})
}

const (
	witnessPieceCID = "bafkzcibcaablqfyjsvd3rrmqmd7n4f7i73ybzuxfq4p4za6lft2jeaaaaguxefq"
	witnessFWSS     = "0x0000000000000000000000000000000000000abc"
)

func TestWitnessSourceRejectsMismatchedMembershipBeforeLookup(t *testing.T) {
	piece, err := piececid.ParseText(witnessPieceCID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, cid, fwss string
	}{
		{"wrong piece", "bafkzcibcaabn4iqku7pqecmgm3z5djypffroztafkcbdtqhnguzi2jxdcmboyfy", witnessFWSS},
		{"wrong FWSS", witnessPieceCID, "0x0000000000000000000000000000000000000abd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			member := clientservice.Membership{PieceCID: tc.cid, FWSS: tc.fwss}
			_, err := resolveWitnesses(t.Context(), member, witnessFWSS, piece, []uint64{1}, func(context.Context, string) ([]string, error) {
				t.Fatal("looked up storage sources for an unauthorized challenge")
				return nil, nil
			})
			if err == nil {
				t.Fatal("accepted a challenge outside the retained membership")
			}
		})
	}
}

func TestWitnessSourceFallsBackFromCorruptCopy(t *testing.T) {
	piece, err := piececid.ParseText(witnessPieceCID)
	if err != nil {
		t.Fatal(err)
	}
	var raw [127]byte
	for i := range raw {
		raw[i] = byte(i)
	}
	var corruptAttempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad":
			corruptAttempts.Add(1)
			var corrupt [127]byte
			_, _ = w.Write(corrupt[:])
		case "/staged":
			// A viable copy can take longer than an equal share of the
			// deadline when the catalog contains many unusable routes.
			timer := time.NewTimer(250 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write(raw[:])
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	member := clientservice.Membership{PieceCID: witnessPieceCID, FWSS: witnessFWSS}
	proofs, err := resolveWitnesses(ctx, member, witnessFWSS, piece, []uint64{1}, func(_ context.Context, cid string) ([]string, error) {
		if cid != witnessPieceCID {
			t.Fatalf("looked up the wrong piece: %q", cid)
		}
		uris := []string{server.URL + "/bad", server.URL + "/staged"}
		for i := range 30 {
			uris = append(uris, server.URL+"/missing/"+strconv.Itoa(i))
		}
		return uris, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if corruptAttempts.Load() != 1 || len(proofs) != 1 || !proofs[0].Verify(piece, 1) {
		t.Fatal("did not fall back from the highest-ranked corrupt copy to the verified staged copy")
	}
}
