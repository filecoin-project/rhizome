package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"syscall"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/jackc/pgx/v5/pgconn"
)

func diagnostic(stage string, err error) error {
	if reason := errorClass(err); reason != "" {
		return fmt.Errorf("%s: %s", stage, reason)
	}
	return errors.New(stage)
}

// Only emit known error classes or validated protocol codes. Even errors from
// trusted libraries can include DSNs, URLs, SQL details, or response bodies.
func errorClass(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	case errors.Is(err, syscall.EADDRINUSE):
		return "address already in use"
	case errors.Is(err, syscall.EACCES):
		return "permission denied"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, rpc.ErrNoResult):
		return "missing JSON-RPC result"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "incomplete response"
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		if validSQLState(pgErr.Code) {
			return "SQLSTATE " + pgErr.Code
		}
		return "PostgreSQL server error"
	}
	if httpErr, ok := errors.AsType[rpc.HTTPError](err); ok {
		return "HTTP status " + strconv.Itoa(httpErr.StatusCode)
	}
	if rpcErr, ok := errors.AsType[rpc.Error](err); ok {
		return "JSON-RPC code " + strconv.Itoa(rpcErr.ErrorCode())
	}
	if _, ok := errors.AsType[*json.SyntaxError](err); ok {
		return "invalid JSON response"
	}
	if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		return "unexpected JSON result type"
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "DNS lookup failed"
	}
	if netErr, ok := errors.AsType[net.Error](err); (ok && netErr.Timeout()) || pgconn.Timeout(err) {
		return "network timeout"
	}
	if _, ok := errors.AsType[*pgconn.ConnectError](err); ok {
		return "PostgreSQL connection failed"
	}
	if _, ok := errors.AsType[*net.AddrError](err); ok {
		return "invalid network address"
	}
	if _, ok := errors.AsType[*pgconn.ParseConfigError](err); ok {
		return "invalid PostgreSQL connection settings"
	}
	if _, ok := errors.AsType[*url.Error](err); ok {
		return "HTTP transport failed"
	}
	return ""
}

func validSQLState(code string) bool {
	if len(code) != 5 {
		return false
	}
	for i := range len(code) {
		c := code[i]
		if !(c >= '0' && c <= '9') && !(c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}

// OpenTelemetry's environment parser can log raw header values and endpoint
// strings. Map its known configuration diagnostics without forwarding any data.
type telemetryLogHandler struct{ slog.Handler }

func (h telemetryLogHandler) Handle(ctx context.Context, r slog.Record) error {
	clean := slog.NewRecord(r.Time, r.Level, "OpenTelemetry diagnostic", r.PC)
	switch r.Message {
	case "parse headers", "parse url", "parse duration", "read tls ca cert file",
		"create tls cert pool", "read tls client cert", "read tls client key", "create tls client key pair":
		clean.AddAttrs(slog.String("configuration", r.Message))
	}
	r.Attrs(func(attr slog.Attr) bool {
		if err, ok := attr.Value.Any().(error); attr.Key == "err" && ok {
			if reason := errorClass(err); reason != "" {
				clean.AddAttrs(slog.String("reason", reason))
			}
			return false
		}
		return true
	})
	return h.Handler.Handle(ctx, clean)
}

func (h telemetryLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h telemetryLogHandler) WithGroup(string) slog.Handler     { return h }
