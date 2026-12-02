// Package assert terminates the process on internal contract violations.
package assert

import (
	"context"
	"fmt"
	"os"
	"runtime/debug"

	"go.opentelemetry.io/otel/trace"
)

// That asserts an internal invariant. Context fields must not contain secrets.
func That(ctx context.Context, ok bool, invariant string, fields ...any) {
	if ok {
		return
	}
	traceID := ""
	if ctx != nil {
		if span := trace.SpanContextFromContext(ctx); span.IsValid() {
			traceID = " trace_id=" + span.TraceID().String()
		}
	}
	fmt.Fprintf(os.Stderr, "internal assertion failed: %s%s context=%v\n%s", invariant, traceID, fields, debug.Stack())
	os.Exit(1)
}
