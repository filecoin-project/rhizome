// Package txfixture supports integration tests that issue through the transaction worker.
package txfixture

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/telemetry"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

// Issuer supplies chain responses; the worker still reserves, fences and saves attempts.
type Issuer struct {
	*evm.Adapter
	Attempt     evm.Signed
	Nonce       uint64
	Call        *txmanager.Call
	Reserved    bool
	Replacement bool
	Append      func(evm.AppendBinding) bool

	SignedNonce       uint64
	t                 *testing.T
	signed, broadcast bool
}

func (c *Issuer) SenderNonce(context.Context) (uint64, error) {
	if c.Reserved {
		c.t.Fatal("worker read the chain nonce for an existing reservation")
	}
	return c.Nonce, nil
}

func (c *Issuer) CheckAppend(_ context.Context, pin evm.AppendBinding) (bool, error) {
	return c.Append == nil || c.Append(pin), nil
}

func (c *Issuer) Sign(_ context.Context, nonce uint64, data []byte, value uint256.Int, gas uint64) (evm.Signed, error) {
	if c.signed || c.Replacement || c.Call != nil &&
		(nonce != c.Nonce || !bytes.Equal(data, c.Call.Data) || value != c.Call.Value || gas != c.Call.GasLimit) {
		c.t.Fatalf("unexpected signing at nonce %d: %x %s %d", nonce, data, value, gas)
	}
	c.signed, c.SignedNonce = true, nonce
	return c.Attempt, nil
}

func (c *Issuer) SignReplacement(context.Context, evm.Signed, []byte, uint64) (evm.Signed, error) {
	if !c.Replacement || c.signed {
		c.t.Fatal("unexpected replacement signing")
	}
	c.signed = true
	return c.Attempt, nil
}

func (c *Issuer) Broadcast(_ context.Context, attempt evm.Signed) error {
	if !c.signed || c.broadcast || attempt.Hash != c.Attempt.Hash || !bytes.Equal(attempt.Raw, c.Attempt.Raw) {
		c.t.Fatalf("unexpected broadcast: %+v, want %+v", attempt, c.Attempt)
	}
	c.broadcast = true
	return nil
}

func (c *Issuer) Reconcile(t *testing.T, ctx context.Context, store *txmanager.Store, cfg evm.Config, proof txmanager.ProofPolicy) {
	t.Helper()
	c.t = t
	logger := slog.Default()
	obs, _, err := telemetry.New(ctx, logger, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := txmanager.New(store, c, cfg, obs, logger, proof).ReconcileOne(ctx, ctx); err != nil {
		t.Fatal(err)
	}
}

func (c *Issuer) RequireNotSigned(t *testing.T) {
	t.Helper()
	if c.signed {
		t.Fatal("worker unexpectedly signed")
	}
}

func (c *Issuer) RequireBroadcast(t *testing.T) {
	t.Helper()
	if !c.broadcast {
		t.Fatalf("worker did not broadcast %s", c.Attempt.Hash)
	}
}

func ClaimDue(ctx context.Context, store *txmanager.Store, cfg evm.Config, canProve bool) (txmanager.Claim, error) {
	return store.ClaimDue(ctx, time.Minute, txmanager.ExecutionScope{ChainID: cfg.ChainID,
		Sender: strings.ToLower(cfg.Sender.Hex()), Target: strings.ToLower(cfg.Verifier.Hex()), FWSS: strings.ToLower(cfg.FWSS.Hex())}, canProve)
}

func Claim(t *testing.T, ctx context.Context, store *txmanager.Store, cfg evm.Config, id string) txmanager.Claim {
	t.Helper()
	claim, err := ClaimDue(ctx, store, cfg, true)
	if err != nil || claim.ID != id {
		t.Fatalf("claim = %q, %v; want %q", claim.ID, err, id)
	}
	return claim
}

func ClaimIssued(t *testing.T, ctx context.Context, store *txmanager.Store, cfg evm.Config, id string, nonce uint64, signed txmanager.SignedTx) txmanager.Claim {
	t.Helper()
	claim := Claim(t, ctx, store, cfg, id)
	if claim.SenderNonce == nil || *claim.SenderNonce != nonce || !reflect.DeepEqual(claim.Signed, &signed) {
		t.Fatalf("lost issued attempt for %s: %+v", id, claim)
	}
	return claim
}
