package telemetry

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRequestTelemetryDoesNotExposeCredentialsOrResourceIDs(t *testing.T) {
	var logs bytes.Buffer
	m, _, err := New(t.Context(), slog.New(slog.NewJSONHandler(&logs, nil)), false)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status/{id}", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	})
	h := m.Request(mux)
	r := httptest.NewRequest(http.MethodGet, "/status/opaque-operation-identity?token=secret-query-value", nil)
	r.Header.Set("Authorization", "Bearer secret-bearer-value")
	reply := httptest.NewRecorder()
	h.ServeHTTP(reply, r)
	if reply.Code != http.StatusNotFound {
		t.Fatalf("API status = %d", reply.Code)
	}
	scrape := httptest.NewRecorder()
	m.Metrics().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	metrics := scrape.Body.String()
	if !strings.Contains(metrics, `rhizome_http_request_duration_seconds_count{route="GET /status/{id}",status="404"} 1`) {
		t.Fatal("metrics lack the normalized API route and returned status")
	}
	for _, secret := range []string{"opaque-operation-identity", "secret-query-value", "secret-bearer-value"} {
		if strings.Contains(metrics, secret) || strings.Contains(logs.String(), secret) {
			t.Fatalf("request value leaked to telemetry: %s", secret)
		}
	}
}
