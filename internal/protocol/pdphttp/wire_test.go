package pdphttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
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

func TestPDPClientInteroperatesWithPrefixedCurio(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /service/pdp/data-sets/0/pieces":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				http.Error(w, "read request", http.StatusBadRequest)
				return
			}
			if !jsonEqual(body, []byte(addJSON)) {
				t.Errorf("append body = %s", body)
			}
			w.Header().Set("Location", "/pdp/data-sets/0/pieces/added/"+originalHash)
			w.WriteHeader(http.StatusCreated)
		case "POST /service/pdp/data-sets/create-and-add":
			body, err := io.ReadAll(r.Body)
			if err != nil || !jsonEqual(body, []byte(`{"recordKeeper":"0xf100",`+addJSON[1:])) {
				t.Errorf("create body = %s; read error = %v", body, err)
			}
			w.Header().Set("Location", "/pdp/data-sets/created/"+originalHash)
			w.WriteHeader(http.StatusCreated)
		case "GET /service/pdp/data-sets/0/pieces/added/" + originalHash:
			_, _ = io.WriteString(w, `{"txHash":"`+originalHash+`","dataSetId":0,"txStatus":"confirmed","pieceCount":2,"addMessageOk":true,"piecesAdded":true,"confirmedPieceIds":[8,9],"confirmedTxHash":"`+replacementHash+`"}`)
		case "GET /service/pdp/data-sets/created/" + originalHash:
			_, _ = io.WriteString(w, `{"createMessageHash":"`+originalHash+`","txStatus":"confirmed","service":"curio","dataSetCreated":true,"ok":true,"dataSetId":0}`)
		case "POST /service/uploads/preflight":
			_, _ = io.WriteString(w, `{"uploadId":"u0","creationUrl":"https://curio.example/provider/tus","uploadGrant":"grant","maxSize":4096,"creationExpiresAt":"2099-01-01T00:00:00Z"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	c, err := NewClient(s.URL+"/service/", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var req AddRequest
	if err := json.Unmarshal([]byte(addJSON), &req); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	hash, err := c.AddPieces(ctx, 0, req)
	if err != nil || hash != originalHash {
		t.Fatalf("submitted hash = %q, error = %v", hash, err)
	}
	if hash, err := c.CreateAndAdd(ctx, CreateRequest{RecordKeeper: "0xf100", AddRequest: req}); err != nil || hash != originalHash {
		t.Fatalf("create submitted hash = %q, error = %v", hash, err)
	}
	added, err := c.AddStatus(ctx, 0, hash)
	if err != nil || !slices.Equal(added.ConfirmedPieceIDs, []uint64{8, 9}) || added.ConfirmedTxHash != replacementHash {
		t.Fatalf("append status = %+v, error = %v", added, err)
	}
	created, err := c.CreateStatus(ctx, hash)
	if err != nil || created.DataSetID == nil || *created.DataSetID != 0 || !created.DataSetCreated {
		t.Fatalf("create status = %+v, error = %v", created, err)
	}
	route, err := c.Preflight(ctx, PreflightRequest{})
	if err != nil || route.UploadID != "u0" || route.CreationURL != "https://curio.example/provider/tus" || route.UploadGrant != "grant" {
		t.Fatalf("preflight = %+v, error = %v", route, err)
	}
}

func TestPDPClientRejectsUncorrelatedAndOversizedResponses(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pdp/data-sets/0/pieces/added/" + originalHash:
			_, _ = io.WriteString(w, `{"txHash":"`+originalHash+`","txStatus":"confirmed","piecesAdded":true}`)
		case "/pdp/data-sets/created/" + originalHash:
			_, _ = io.WriteString(w, `{"createMessageHash":"`+replacementHash+`","dataSetCreated":true,"ok":true,"dataSetId":4}`)
		case "/uploads/preflight":
			_, _ = io.WriteString(w, `{"uploadId":"u0","creationUrl":"https://curio.example/tus","uploadGrant":"grant","maxSize":4096,"creationExpiresAt":"2099-01-01T00:00:00Z"}`)
			_, _ = io.WriteString(w, strings.Repeat(" ", maxJSONBytes))
		}
	}))
	defer s.Close()
	c, err := NewClient(s.URL, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.AddStatus(t.Context(), 0, originalHash); err == nil {
		t.Fatal("missing dataset ID treated as zero")
	}
	if _, err := c.CreateStatus(t.Context(), originalHash); err == nil {
		t.Fatal("a status reporting the replacement as the original was accepted")
	}
	if _, err := c.Preflight(t.Context(), PreflightRequest{}); err == nil || !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("oversized preflight response error = %v", err)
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
