package devnetwitness_test

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/filecoin-project/rhizome/internal/platform/devnetwitness"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
)

const sequenceCID = "bafkzcibcaablqfyjsvd3rrmqmd7n4f7i73ybzuxfq4p4za6lft2jeaaaaguxefq"

func sequencePiece() []byte {
	raw := make([]byte, 127)
	for i := range raw {
		raw[i] = byte(i)
	}
	return raw
}

func TestBuildKnownBranch(t *testing.T) {
	proofs, err := devnetwitness.Build(sequenceCID, sequencePiece(), []uint64{1})
	if err != nil {
		t.Fatal(err)
	}
	proof := proofs[0]
	if got := hex.EncodeToString(proof.Leaf[:]); got != "8084888c9094989ca0a4a8acb0b4b8bcc0c4c8ccd0d4d8dce0e4e8ecf0f4f83c" {
		t.Errorf("leaf 1 = %s", got)
	}
	wantSiblings := []string{
		"000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f",
		"8cb3cba6a9d5a5181ad2bbd6020329499585a4679d074800de21d1e3dbec8e24",
	}
	if len(proof.Siblings) != len(wantSiblings) {
		t.Fatalf("proof has %d siblings, want %d", len(proof.Siblings), len(wantSiblings))
	}
	for i, want := range wantSiblings {
		if got := hex.EncodeToString(proof.Siblings[i][:]); got != want {
			t.Errorf("sibling %d = %s, want %s", i, got, want)
		}
	}
}

func TestBuildMatchesCurioFixtures(t *testing.T) {
	// Pinned Curio f5a416f633d8 lib/proof/merkle_sha254_memtree_test.go:
	// nonuniform raw fixtures with CommP validated against filecoin-ffi.
	for _, tc := range []struct {
		size   int
		height byte
		cidV1  string
	}{
		{1017, 6, "baga6ea4seaqhx2zkltpeqwlnkvxfu2auzwv6xeqk35gd2keih65iocpjnrsqeoi"},
		{65024, 11, "baga6ea4seaqgjaavyognzadlkkcwaovy4ij7grb3eso65dqvwkiqfg5g3cb3qbi"},
	} {
		t.Run(strconv.Itoa(tc.size), func(t *testing.T) {
			v1, err := cidEncoding.DecodeString(tc.cidV1[1:])
			if err != nil {
				t.Fatal(err)
			}
			root := [32]byte(v1[len(v1)-32:])
			cid := pieceCID(tc.size, tc.height, root)

			raw := make([]byte, tc.size)
			rng := rand.New(rand.NewSource(1337))
			for i := 0; i < len(raw); i += 4 {
				var word [4]byte
				binary.LittleEndian.PutUint32(word[:], rng.Uint32())
				copy(raw[i:], word[:])
			}
			positions := []uint64{(1 << tc.height) - 1, 0, 31, 32, 7, 1, 31}
			proofs, err := devnetwitness.Build(cid, raw, positions)
			if err != nil {
				t.Fatal(err)
			}
			if len(proofs) != len(positions) {
				t.Fatalf("got %d proofs for %d positions", len(proofs), len(positions))
			}
			for i, pos := range positions {
				proof := proofs[i]
				if len(proof.Siblings) != int(tc.height) || proofRoot(proof, pos) != root {
					t.Errorf("slot %d at leaf %d did not prove the expected CommP at height %d", i, pos, tc.height)
				}
			}
			if tc.size == 1017 && proofs[0].Leaf != [32]byte{} {
				t.Errorf("last leaf of the short piece was not zero-padded: %x", proofs[0].Leaf)
			}
		})
	}
}

func TestBuildRejectsInvalidInputs(t *testing.T) {
	raw := sequencePiece()
	for _, tc := range []struct {
		name    string
		cid     string
		raw     []byte
		pos     uint64
		wantErr string
	}{
		{"invalid CID", "not-a-cid", raw, 0, "PieceCIDv2"},
		{"short raw piece", sequenceCID, raw[:126], 0, "want 127"},
		{"invalid leaf", sequenceCID, raw, 4, "outside the 4-leaf piece"},
		{"wrong commitment", sequenceCID, make([]byte, len(raw)), 0, "commitment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := devnetwitness.Build(tc.cid, tc.raw, []uint64{tc.pos})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Build error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func mustPiece(t *testing.T, text string) piececid.Piece {
	t.Helper()
	piece, err := piececid.ParseText(text)
	if err != nil {
		t.Fatal(err)
	}
	return piece
}

func TestFetchValidatesDirectRawResource(t *testing.T) {
	raw := sequencePiece()
	const path = "/provider/public/" + sequenceCID
	piece := mustPiece(t, sequenceCID)
	for _, tc := range []struct {
		name    string
		status  int
		chunks  bool
		headers map[string]string
		body    []byte
		wantErr string
	}{
		{name: "direct raw", body: raw, headers: map[string]string{"Content-Encoding": "identity"}},
		{name: "chunked raw", body: raw, chunks: true},
		{name: "unexpected redirect", status: http.StatusPermanentRedirect, headers: map[string]string{"Location": "/unexpected"}, wantErr: "HTTP 308"},
		{name: "unexpected range", headers: map[string]string{"Content-Range": "bytes 0-126/128"}, body: raw, wantErr: "Content-Range"},
		{name: "encoded response", headers: map[string]string{"Content-Encoding": "gzip"}, body: raw, wantErr: "Content-Encoding"},
		{name: "wrong length", body: raw[:126], wantErr: "Content-Length"},
		{name: "oversized length", headers: map[string]string{"Content-Length": "65537"}, wantErr: "Content-Length"},
		{name: "short stream", body: raw[:126], chunks: true, wantErr: "126 of 127"},
		{name: "long stream", body: append(append([]byte(nil), raw...), 42), chunks: true, wantErr: "exceeds the expected 127"},
		{name: "wrong raw bytes", body: make([]byte, len(raw)), wantErr: "commitment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != path || r.URL.RawQuery != "scope=proof" {
					t.Errorf("unexpected request URI: %s", r.URL.RequestURI())
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if r.Method != http.MethodGet || r.Header.Get("Accept-Encoding") != "identity" || r.Header.Get("Range") != "" {
					t.Errorf("unexpected request: %s %v", r.Method, r.Header)
				}
				for key, value := range tc.headers {
					w.Header().Set(key, value)
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				if tc.chunks {
					w.(http.Flusher).Flush()
				}
				if len(tc.body) != 0 {
					_, _ = w.Write(tc.body)
				}
			}))
			defer s.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			proofs, err := devnetwitness.Fetch(ctx, s.URL+path+"?scope=proof", piece, []uint64{3, 1})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Fetch error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			binaryCID, err := cidEncoding.DecodeString(sequenceCID[1:])
			if err != nil {
				t.Fatal(err)
			}
			root := [32]byte(binaryCID[len(binaryCID)-32:])
			if len(proofs) != 2 || proofRoot(proofs[0], 3) != root || proofRoot(proofs[1], 1) != root {
				t.Fatal("Fetch did not return proofs for the requested positions in order")
			}
		})
	}
}

func TestFetchRejectsOutOfBudgetPieceBeforeRequest(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("issued an HTTP request for a PieceCID over the raw size limit")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer s.Close()
	cid := pieceCID(devnetwitness.MaxRawSize+1, 12, [32]byte{})
	_, err := devnetwitness.Fetch(t.Context(), s.URL, mustPiece(t, cid), []uint64{0})
	if err == nil || !strings.Contains(err.Error(), "witness limit") {
		t.Fatalf("Fetch error = %v, want size limit error", err)
	}
}

func TestFetchContextCancelsBodyRead(t *testing.T) {
	reading, release := make(chan struct{}), make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "127")
		_, _ = io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		close(reading)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer s.Close()
	defer close(release)

	deadline, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(deadline)
	defer cancel()
	result := make(chan error, 1)
	piece := mustPiece(t, sequenceCID)
	go func() {
		_, err := devnetwitness.Fetch(ctx, s.URL, piece, []uint64{0})
		result <- err
	}()
	select {
	case <-reading:
		cancel()
	case err := <-result:
		t.Fatalf("Fetch finished before the response body was sent: %v", err)
	case <-deadline.Done():
		t.Fatal("Fetch did not reach the test server")
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Fetch error = %v, want context cancellation", err)
		}
	case <-deadline.Done():
		t.Fatal("Fetch did not stop after context cancellation")
	}
}

var cidEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

func pieceCID(rawSize int, height byte, root [32]byte) string {
	cid := []byte{0x01, 0x55, 0x91, 0x20, 0}
	cid = binary.AppendUvarint(cid, uint64((127<<(height-2))-rawSize))
	cid = append(cid, height)
	cid = append(cid, root[:]...)
	cid[4] = byte(len(cid) - 5)
	return "b" + cidEncoding.EncodeToString(cid)
}

func proofRoot(proof devnetwitness.Proof, pos uint64) [32]byte {
	node := proof.Leaf
	for _, sibling := range proof.Siblings {
		left, right := node, sibling
		if pos&1 != 0 {
			left, right = right, left
		}
		var pair [64]byte
		copy(pair[:32], left[:])
		copy(pair[32:], right[:])
		node = sha256.Sum256(pair[:])
		node[31] &= 0x3f
		pos >>= 1
	}
	return node
}
