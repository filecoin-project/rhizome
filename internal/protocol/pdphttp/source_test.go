package pdphttp

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPieceSourceRequiresDirectCurrentFullLength(t *testing.T) {
	const cid = "bafkzcibaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, tc := range []struct {
		name string
		code int
		set  map[string]string
		want error
	}{
		{name: "raw length matches", code: 200, set: map[string]string{"Content-Length": "127"}},
		{name: "explicit identity", code: 200, set: map[string]string{"Content-Encoding": "identity", "Content-Length": "127"}},
		{name: "length mismatch", code: 200, set: map[string]string{"Content-Length": "128"}, want: ErrPieceSizeMismatch},
		{name: "missing length", code: 200, want: ErrPieceUnavailable},
		{name: "malformed length", code: 200, set: map[string]string{"Content-Length": "garbage"}, want: ErrPieceUnavailable},
		{name: "not parked", code: 404, set: map[string]string{"Content-Length": "127"}, want: ErrPieceUnavailable},
		{name: "compressed length", code: 200, set: map[string]string{"Content-Encoding": "gzip", "Content-Length": "127"}, want: ErrPieceUnavailable},
		{name: "partial", code: 206, set: map[string]string{"Content-Range": "bytes 0-126/128", "Content-Length": "127"}, want: ErrPieceUnavailable},
		{name: "cache hit", code: 200, set: map[string]string{"Age": "20", "Content-Length": "127"}, want: ErrPieceUnavailable},
		{name: "legacy redirect", code: 301, set: map[string]string{"Location": "/other/" + cid}, want: ErrPieceUnavailable},
		{name: "oversized headers", code: 200, set: map[string]string{"X-Overlarge": strings.Repeat("x", maxResponseHeaderBytes*2), "Content-Length": "127"}, want: ErrPieceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.EscapedPath() != "/provider%2Fpublic/"+cid {
					t.Errorf("HEAD used an unexpected route: %s", r.URL.EscapedPath())
					w.Header().Set("Content-Length", "127")
					w.WriteHeader(http.StatusOK)
					return
				}
				if r.Method != http.MethodHead || r.Header.Get("Authorization") != "" || r.Header.Get("Accept-Encoding") != "identity" ||
					!strings.Contains(r.Header.Get("Cache-Control"), "no-cache") {
					t.Errorf("request got %s and headers %v", r.Method, r.Header)
				}
				for k, v := range tc.set {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.code)
			}))
			defer s.Close()
			p, err := NewPieceSource(s.URL+"/provider%2Fpublic/", time.Second)
			if err != nil {
				t.Fatal(err)
			}
			gotURL, err := p.Head(t.Context(), cid, 127)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Head error = %v; want %v", err, tc.want)
			}
			wantURL := ""
			if tc.want == nil {
				wantURL = s.URL + "/provider%2Fpublic/" + cid
			}
			if gotURL != wantURL {
				t.Fatalf("Head URL = %q; want %q", gotURL, wantURL)
			}
		})
	}
}

func TestPieceSourceCannotEscapeConfiguredRoute(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected provider request: %s", r.URL)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer s.Close()
	p, err := NewPieceSource(s.URL+"/public", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, cid := range []string{"../private", "%2fprivate", "bafk?query=x", ""} {
		if _, err := p.Head(t.Context(), cid, 127); !errors.Is(err, ErrPieceUnavailable) {
			t.Errorf("Head(%q) error = %v", cid, err)
		}
	}
}
