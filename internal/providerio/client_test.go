package providerio

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testCID = "bafkzcibcpybwiktap34inmaex4wbs6cghlq5i2j2yd2bb2zndn5ep7ralzphkdy"

func testSigner(t *testing.T) (*Signer, ed25519.PublicKey) {
	t.Helper()
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	signer, err := NewSigner("test-msp", "test-key", key)
	if err != nil {
		t.Fatal(err)
	}
	return signer, key.Public().(ed25519.PublicKey)
}

func verifyGrant(t *testing.T, token string, public ed25519.PublicKey) grantClaims {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Errorf("expected a JWT with three portions")
		return grantClaims{}
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !ed25519.Verify(public, []byte(parts[0]+"."+parts[1]), sig) {
		t.Errorf("grant does not verify with the configured MSP public key")
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Error(err)
	}
	var claims grantClaims
	if err := json.Unmarshal(body, &claims); err != nil {
		t.Error(err)
	}
	if claims.ExpiresAt <= time.Now().Unix() || claims.Issuer != "test-msp" || claims.Audience != "sp-service" {
		t.Errorf("grant has wrong issuer, audience or lifetime: %+v", claims)
	}
	return claims
}

func TestUploadCreationGrantBindsKnownConstraints(t *testing.T) {
	signer, public := testSigner(t)
	size := uint64(128)
	deadline := time.Now().Add(time.Hour).Truncate(time.Second)
	token, err := signer.UploadCreationGrant(CreationGrant{
		Audience: "sp-service", UploadID: "upload-1", Client: "authenticated-client", Size: &size,
		MaxSize: 1024, PieceCID: testCID, ExpiresAt: deadline,
	})
	if err != nil {
		t.Fatal(err)
	}
	claims := verifyGrant(t, token, public)
	if claims.Operation != "tus.create" || claims.UploadID != "upload-1" || claims.Subject != "authenticated-client" ||
		claims.Size == nil || *claims.Size != size || claims.MaxSize != 1024 || claims.PieceCID != testCID || claims.ExpiresAt != deadline.Unix() {
		t.Fatalf("creation grant omitted constraints: %+v", claims)
	}
}

func TestProviderEffectsRequireScopedCredentialsAndCorrelatedResults(t *testing.T) {
	signer, public := testSigner(t)
	until := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	pull := PullRequest{TransferID: "transfer-1", PieceCID: testCID, SourceURL: "https://source.example/piece/" + testCID, MaxSize: 128}
	provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			t.Error("provider operation omitted the bearer credential")
		}
		grant := verifyGrant(t, token, public)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		var wantOp string
		var result any
		switch r.Method + " " + r.URL.Path {
		case "POST /refresh":
			wantOp = "parking.refresh"
			var request RefreshRequest
			if err := json.Unmarshal(body, &request); err != nil || request.StagingRef != "staged-1" || !request.RetainUntil.Equal(until) {
				t.Errorf("uncorrelated refresh request: %+v, %v", request, err)
			}
			result = RefreshResult{PieceCID: testCID, StagingRef: "staged-1", RetainedUntil: until, WitnessReady: true}
		case "POST /pull":
			wantOp = "pull.create"
			var request PullRequest
			if err := json.Unmarshal(body, &request); err != nil || request != pull || grant.TransferID != pull.TransferID {
				t.Errorf("uncorrelated pull request: %+v, %v", request, err)
			}
			result = PullResult{TransferID: pull.TransferID, PieceCID: testCID, State: PullPending}
		case "GET /status":
			wantOp = "pull.status"
			if len(body) != 0 || r.URL.Query().Get("transferId") != pull.TransferID || grant.TransferID != pull.TransferID {
				t.Error("pull status changed transfer identity or sent a body")
			}
			body, _ = json.Marshal(pull)
			result = PullResult{TransferID: "unrelated", PieceCID: testCID, State: PullParked, StagingRef: "staged-1", RetainedUntil: until}
		default:
			t.Errorf("unexpected provider route: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		digest := sha256.Sum256(body)
		if grant.Operation != wantOp || grant.RequestDigest != hex.EncodeToString(digest[:]) {
			t.Errorf("grant does not authorize exact operation and parameters: %+v", grant)
		}
		if err := json.NewEncoder(w).Encode(result); err != nil {
			t.Error(err)
		}
	}))
	defer provider.Close()
	client, err := NewClient(Config{
		Audience: "sp-service", RefreshURL: provider.URL + "/refresh", PullURL: provider.URL + "/pull",
		PullStatusURL: provider.URL + "/status", Timeout: time.Second, GrantTTL: time.Minute,
	}, signer)
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport.(*http.Transport).TLSClientConfig = provider.Client().Transport.(*http.Transport).TLSClientConfig
	refresh, err := client.Refresh(t.Context(), RefreshRequest{PieceCID: testCID, StagingRef: "staged-1", RetainUntil: until})
	if err != nil || !refresh.WitnessReady || !refresh.RetainedUntil.Equal(until) {
		t.Fatalf("refresh = %+v, %v", refresh, err)
	}
	pending, err := client.Pull(t.Context(), pull)
	if err != nil || pending.State != PullPending {
		t.Fatalf("pull = %+v, %v", pending, err)
	}
	if _, err := client.PullStatus(t.Context(), pull); err == nil {
		t.Fatal("status published an unrelated provider result")
	}
	client.cfg.PullStatusURL = ""
	if _, err := client.PullStatus(t.Context(), pull); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("missing status endpoint = %v", err)
	}
}
