package pdphttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	originalHash    = "0xaabbccddeeff00112233445566778899aabbccddeeff00112233445566778899"
	replacementHash = "0x112233445566778899aabbccddeeff00112233445566778899aabbccddeeff00"
	addJSON         = `{"pieces":[{"pieceCid":"P","subPieces":[{"subPieceCid":"P"}]},{"pieceCid":"P","subPieces":[{"subPieceCid":"P"}]}],"extraData":"0xABcd","uploadIds":["u2","u1"]}`
)

type backendStub struct {
	add    func(uint64, AddRequest) (string, error)
	create func(CreateRequest) (string, error)
	getAdd func(uint64, string) (AddStatus, error)
	getNew func(string) (CreateStatus, error)
	pre    func(PreflightRequest) (PreflightResponse, error)
}

func (b backendStub) CreateAndAdd(_ context.Context, req CreateRequest) (string, error) {
	return b.create(req)
}

func (b backendStub) AddPieces(_ context.Context, id uint64, req AddRequest) (string, error) {
	return b.add(id, req)
}

func (b backendStub) CreateStatus(_ context.Context, hash string) (CreateStatus, error) {
	return b.getNew(hash)
}

func (b backendStub) AddStatus(_ context.Context, id uint64, hash string) (AddStatus, error) {
	return b.getAdd(id, hash)
}

func (b backendStub) Preflight(_ context.Context, req PreflightRequest) (PreflightResponse, error) {
	return b.pre(req)
}

func TestSynapseSubmissionAndDistinctStatus(t *testing.T) {
	checkSubmission := func(req AddRequest) {
		t.Helper()
		piece := Piece{PieceCID: "P", SubPieces: []SubPiece{{SubPieceCID: "P"}}}
		want := AddRequest{Pieces: []Piece{piece, piece}, ExtraData: "0xABcd", UploadIDs: []string{"u2", "u1"}}
		if !reflect.DeepEqual(req, want) {
			t.Fatalf("backend got request %#v", req)
		}
	}
	backend := backendStub{
		create: func(req CreateRequest) (string, error) {
			checkSubmission(req.AddRequest)
			if req.RecordKeeper != "0xf100" {
				t.Fatalf("backend got record keeper %q", req.RecordKeeper)
			}
			return originalHash, nil
		},
		add: func(id uint64, req AddRequest) (string, error) {
			checkSubmission(req)
			if id != 77 {
				t.Fatalf("backend got dataset %d", id)
			}
			return originalHash, nil
		},
		getNew: func(hash string) (CreateStatus, error) {
			if hash != originalHash {
				t.Fatalf("creation lookup got %q", hash)
			}
			return CreateStatus{TxStatus: "pending", Service: "rhizome"}, nil
		},
		getAdd: func(id uint64, hash string) (AddStatus, error) {
			if id != 77 || hash != originalHash {
				t.Fatalf("append lookup got %d, %q", id, hash)
			}
			success := true
			return AddStatus{TxStatus: "confirmed", PieceCount: 2, AddMessageOK: &success,
				PiecesAdded: true, ConfirmedPieceIDs: []uint64{12, 13}, ConfirmedTxHash: replacementHash}, nil
		},
	}
	const prefix = "/deployments/314/0x1111111111111111111111111111111111111111"
	h := http.StripPrefix(prefix, NewHandler(prefix, backend))
	for _, tc := range []struct {
		postPath string
		location string
		body     string
		status   string
	}{
		{
			postPath: prefix + "/pdp/data-sets/create-and-add",
			location: prefix + "/pdp/data-sets/created/" + originalHash,
			body:     `{"recordKeeper":"0xf100",` + addJSON[1:],
			status:   `{"createMessageHash":"` + originalHash + `","dataSetCreated":false,"service":"rhizome","txStatus":"pending","ok":null}`,
		},
		{
			postPath: prefix + "/pdp/data-sets/77/pieces",
			location: prefix + "/pdp/data-sets/77/pieces/added/" + originalHash,
			body:     addJSON,
			status: `{"txHash":"` + originalHash + `","txStatus":"confirmed","dataSetId":77,"pieceCount":2,` +
				`"addMessageOk":true,"piecesAdded":true,"confirmedPieceIds":[12,13],"confirmedTxHash":"` + replacementHash + `"}`,
		},
	} {
		t.Run(tc.postPath, func(t *testing.T) {
			w := request(t, h, http.MethodPost, tc.postPath, tc.body, false)
			if w.Code != http.StatusCreated || w.Header().Get("Location") != tc.location || w.Body.Len() != 0 {
				t.Fatalf("post got HTTP %d, Location %q and body %q", w.Code, w.Header().Get("Location"), w.Body)
			}
			statusPath := strings.TrimSuffix(tc.location, originalHash) + strings.ToUpper(originalHash[2:])
			w = request(t, h, http.MethodGet, statusPath, "", false)
			if w.Code != http.StatusOK {
				t.Fatalf("status got HTTP %d: %s", w.Code, w.Body)
			}
			if got := w.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("status Cache-Control = %q; want no-store", got)
			}
			assertJSON(t, w.Body.Bytes(), []byte(tc.status))
		})
	}
}

func TestUploadPreflightAndRejectedBodies(t *testing.T) {
	expires := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	backend := backendStub{pre: func(req PreflightRequest) (PreflightResponse, error) {
		if req.PieceCID == "" && req.Size == nil {
			return PreflightResponse{UploadID: "u0", CreationURL: "https://curio.example/sp/tus", UploadGrant: "grant", MaxSize: 4096, CreationExpiresAt: expires}, nil
		}
		if req.PieceCID == "P" && req.Size != nil && *req.Size == 127 {
			return PreflightResponse{UploadID: "u1", CreationURL: "https://curio.example/sp/tus", UploadGrant: "grant", MaxSize: 4096, CreationExpiresAt: expires}, nil
		}
		return PreflightResponse{}, fmt.Errorf("unexpected preflight input: %+v", req)
	}}
	h := NewHandler("", backend)
	for _, tc := range []struct {
		name, body, expected string
		chunked              bool
		code                 int
	}{
		{name: "unknown upload size", body: `{}`, code: 200, expected: `{"uploadId":"u0","creationUrl":"https://curio.example/sp/tus","uploadGrant":"grant","maxSize":4096,"creationExpiresAt":"2099-01-01T00:00:00Z"}`},
		{name: "known size and CID", body: `{"size":127,"pieceCid":"P"}`, code: 200,
			expected: `{"uploadId":"u1","creationUrl":"https://curio.example/sp/tus","uploadGrant":"grant","maxSize":4096,"creationExpiresAt":"2099-01-01T00:00:00Z"}`},
		{name: "null document", body: `null`, code: 400},
		{name: "trailing JSON", body: `{} {}`, code: 400},
		{name: "wrong size type", body: `{"size":"127"}`, code: 400},
		{name: "oversized chunked whitespace", body: `{}` + strings.Repeat(" ", maxJSONBytes), chunked: true, code: 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := request(t, h, http.MethodPost, "/uploads/preflight", tc.body, tc.chunked)
			if w.Code != tc.code {
				t.Fatalf("got HTTP %d; want %d", w.Code, tc.code)
			}
			if tc.expected != "" {
				assertJSON(t, w.Body.Bytes(), []byte(tc.expected))
			}
		})
	}
}

func TestSubmissionNeverAcknowledgesAnErrorOrInvalidHash(t *testing.T) {
	for _, tc := range []struct {
		name, hash, expected string
		err                  error
		code                 int
	}{
		{name: "public conflict", hash: originalHash, err: fmt.Errorf("admission: %w", &HTTPError{StatusCode: 409, Message: "nonce conflict"}), code: 409, expected: "nonce conflict\n"},
		{name: "internal error", err: errors.New("private database value"), code: 500, expected: "Internal Server Error\n"},
		{name: "not a hash", hash: "operation-1", code: 500, expected: "Internal Server Error\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHandler("", backendStub{add: func(uint64, AddRequest) (string, error) {
				return tc.hash, tc.err
			}})
			w := request(t, h, http.MethodPost, "/pdp/data-sets/77/pieces", addJSON, false)
			if w.Code != tc.code || w.Header().Get("Location") != "" || w.Body.String() != tc.expected {
				t.Fatalf("got HTTP %d, Location %q and body %q", w.Code, w.Header().Get("Location"), w.Body)
			}
		})
	}
}

func request(t *testing.T, h http.Handler, method, path, body string, chunked bool) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if chunked {
		r.ContentLength = -1
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func assertJSON(t *testing.T, got, want []byte) {
	t.Helper()
	if !jsonEqual(got, want) {
		t.Fatalf("JSON = %s\nwant   %s", got, want)
	}
}

func jsonEqual(a, b []byte) bool {
	var v, w any
	return json.Unmarshal(a, &v) == nil && json.Unmarshal(b, &w) == nil && reflect.DeepEqual(v, w)
}
