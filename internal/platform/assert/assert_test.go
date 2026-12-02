package assert

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace"
)

func TestAssertionTerminatesHTTPProcess(t *testing.T) {
	const traceID = "f0000000000000000000000000000001"
	if os.Getenv("RHIZOME_TEST_ASSERTION") == "1" {
		id, _ := trace.TraceIDFromHex(traceID)
		ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: id, SpanID: trace.SpanID{1},
		}))
		server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			That(r.Context(), true, "must not emit this")
			That(trace.ContextWithSpanContext(r.Context(), trace.SpanContextFromContext(ctx)), false,
				"missing confirmed dataset", "operation", "admission-42")
		}))
		defer server.Close()
		res, err := server.Client().Get(server.URL)
		if res != nil {
			res.Body.Close()
		}
		t.Fatalf("assertion did not terminate process: %v", err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestAssertionTerminatesHTTPProcess$")
	cmd.Env = append(os.Environ(), "RHIZOME_TEST_ASSERTION=1")
	output, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || strings.Contains(string(output), "assertion did not terminate") {
		t.Fatalf("expected assertion exit 1, got %v\n%s", err, output)
	}
	for _, want := range []string{"missing confirmed dataset", "admission-42", "trace_id=" + traceID, "assert.That", "goroutine "} {
		if !strings.Contains(string(output), want) {
			t.Errorf("missing %q in diagnostic:\n%s", want, output)
		}
	}
	if strings.Contains(string(output), "must not emit this") {
		t.Errorf("successful assertion emitted a diagnostic:\n%s", output)
	}
}
