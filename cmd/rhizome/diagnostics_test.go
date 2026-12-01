package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestInvalidDatabaseURLDoesNotLeak(t *testing.T) {
	t.Setenv("RHIZOME_DATABASE_URL", "postgres://private-user:private-password@127.0.0.1:bad-port/private-database")
	genesis := "0x" + strings.Repeat("12", 32)
	address := "0x" + strings.Repeat("ab", 20)
	t.Setenv("RHIZOME_BACKEND", fmt.Sprintf(`{"ChainID":"1","Genesis":%q,"FWSS":%q,"Verifier":%q,"FilecoinPay":%q,"Payer":%q,"RPCURL":"http://127.0.0.1:18545","CreationDepth":2}`,
		genesis, address, address, address, address))
	t.Setenv("RHIZOME_CHAIN_ID", "1")
	t.Setenv("RHIZOME_CHAIN_GENESIS", genesis)
	t.Setenv("RHIZOME_RPC_URL", "http://127.0.0.1:18545")
	t.Setenv("RHIZOME_FWSS_ADDRESS", address)
	t.Setenv("RHIZOME_PDP_ADDRESS", address)
	t.Setenv("RHIZOME_FILECOIN_PAY_ADDRESS", address)
	err := run(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)), []string{"migrate"})
	if err == nil || err.Error() != "invalid RHIZOME_DATABASE_URL: invalid PostgreSQL connection settings" {
		t.Fatalf("unexpected migration startup error: %v", err)
	}
}

func TestPostgresDiagnosticUsesOnlyValidSQLState(t *testing.T) {
	for _, tc := range []struct{ code, want string }{
		{"28P01", "migration failed: SQLSTATE 28P01"},
		{"pass!", "migration failed: PostgreSQL server error"},
	} {
		err := fmt.Errorf("install migration with private SQL: %w", &pgconn.PgError{
			Code: tc.code, Message: "server echoed credentials", Detail: "private connection details",
		})
		if got := diagnostic("migration failed", err).Error(); got != tc.want {
			t.Errorf("diagnostic = %q, want %q", got, tc.want)
		}
	}
}

func TestSignerScopeDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"different scope", http.StatusOK, `"result":[{"chainId":"0x1"}]`, "signer scope check failed (check signer availability and configuration)"},
		{"HTTP failure", http.StatusUnauthorized, `private response text`, "signer scope check failed (check signer availability and configuration): HTTP status 401"},
		{"RPC failure", http.StatusOK, `"error":{"code":-32601,"message":"private response text","data":"private signed payload"}`, "signer scope check failed (check signer availability and configuration): JSON-RPC code -32601"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ ID json.RawMessage }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				if tc.status != http.StatusOK {
					_, _ = io.WriteString(w, tc.body)
					return
				}
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,%s}`, req.ID, tc.body)
			}))
			defer server.Close()
			signer, err := connectSigner(t.Context(), config{signerURL: server.URL, chain: evm.Config{ChainID: big.NewInt(31415926)}})
			if signer != nil {
				signer.Close()
				t.Fatal("opened a signer without the configured scope")
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("startup error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestTelemetryConfigurationDiagnosticDropsRawValues(t *testing.T) {
	var output bytes.Buffer
	logger := logr.FromSlogHandler(telemetryLogHandler{slog.NewJSONHandler(&output, nil)})
	logger.WithValues("private", "secret-attached-attribute").Error(
		errors.New("secret-invalid-header"), "parse headers", "input", "secret-auth-header",
	)
	logger.Error(errors.New("secret-runtime-error"), "secret-runtime-message")
	if got := output.String(); !strings.Contains(got, `"configuration":"parse headers"`) || strings.Contains(got, "secret-") {
		t.Fatalf("telemetry diagnostics did not retain only the safe configuration class: %s", got)
	}
}
