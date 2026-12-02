package clientservice

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/filecoin-project/rhizome/internal/platform/curio/staging"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	dbschema "github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/protocol/fwsshash"
	"github.com/filecoin-project/rhizome/internal/protocol/pdphttp"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/provider"
	"github.com/filecoin-project/rhizome/internal/storage"

	"github.com/filecoin-project/rhizome/internal/platform/telemetry"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

func TestAddRequestPreservesSignedPieceOrder(t *testing.T) {
	payer := common.HexToAddress("0x1234")
	piece := func(cid string) pdphttp.Piece {
		return pdphttp.Piece{PieceCID: cid, SubPieces: []pdphttp.SubPiece{{SubPieceCID: cid}}}
	}
	req, err := addRequest(payer, new(uint64(17)), pdphttp.AddRequest{
		Pieces:    []pdphttp.Piece{piece("second"), piece("first"), piece("second")},
		UploadIDs: []string{"one", "two", "three"}, ExtraData: "0x80a1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if req.Payer != payer || *req.DataSetID != 17 || !bytes.Equal(req.ExtraData, []byte{0x80, 0xa1}) ||
		!slices.Equal(req.PieceCIDs, []string{"second", "first", "second"}) {
		t.Fatalf("incorrect ordered authorization input: %+v", req)
	}
}

func TestCreateHTTPRejectsMalformedEnvelopeInOrder(t *testing.T) {
	const keeper = "0x1111111111111111111111111111111111111111"
	h, err := deploymentHandler(&service{cfg: Config{Chain: evm.Config{ChainID: 314, FWSS: common.HexToAddress(keeper)}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, keeper, ids, data, message string
	}{
		{"record keeper", "wrong-keeper", `[]`, "bad-hex", "unexpected record keeper"},
		{"cardinality", keeper, `[]`, "bad-hex", "expected one upload ID per ordered piece"},
		{"hex", keeper, `["upload"]`, "bad-hex", "invalid signed payload"},
		{"packed piece", keeper, `["upload"]`, "0xaa", "expected unpacked pieces and their upload IDs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"recordKeeper":"` + tc.keeper + `","uploadIds":` + tc.ids + `,"extraData":"` + tc.data + `","pieces":[{"pieceCid":"outer","subPieces":[{"subPieceCid":"inner"}]}]}`
			r := httptest.NewRequest(http.MethodPost, "/deployments/314/"+keeper+"/pdp/data-sets/create-and-add", strings.NewReader(body))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != tc.message {
				t.Fatalf("response = %d %q; want 400 %q", w.Code, w.Body, tc.message)
			}
		})
	}
}

func TestUploadConstraintsInferPieceSize(t *testing.T) {
	const cid = "bafkzcibcpybwiktap34inmaex4wbs6cghlq5i2j2yd2bb2zndn5ep7ralzphkdy"
	inferred, err := uploadConstraints(pdphttp.PreflightRequest{PieceCID: cid})
	if err != nil || inferred.Size == nil || *inferred.Size != 128 || inferred.PieceCID != cid {
		t.Fatalf("incorrect normalized constraint: %+v, %v", inferred, err)
	}
	wrong := uint64(129)
	if _, err := uploadConstraints(pdphttp.PreflightRequest{PieceCID: cid, Size: &wrong}); err == nil {
		t.Fatal("accepted raw size incompatible with the supplied PieceCID")
	}
}

func TestPreflightRoutesOnlyEnabledDeployment(t *testing.T) {
	const fwss = "0x1111111111111111111111111111111111111111"
	const providerID = "eligible-provider"
	const creation = "https://provider.example/deployment/tus"
	const providerScope = "provider-binding"
	signer, err := staging.NewSigner("msp", "test-key", ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)))
	if err != nil {
		t.Fatal(err)
	}
	obs, _, err := telemetry.New(t.Context(), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	db := &preflightStore{}
	var policy provider.Policy
	policy.AddConfigured(provider.Configured{ID: providerID, Endorsed: true, HasCreationEndpoint: true})
	selections := 0
	core := &service{
		cfg: Config{
			Chain:      evm.Config{ChainID: 314, FWSS: common.HexToAddress(fwss)},
			Assessment: &policy,
			LookupUpload: func(id provider.ID) (UploadProvider, bool) {
				selections++
				return UploadProvider{
					ID: ProviderID(id), Scope: providerScope, CreationURL: creation, Audience: "provider", MaxSize: 1024,
					ServiceURL: "https://provider.example/deployment", RetrievalURL: "https://provider.example/deployment/public",
					Refresh: func(context.Context, staging.RefreshRequest) (staging.RefreshResult, error) {
						t.Fatal("preflight contacted provider instead of returning staging authority")
						return staging.RefreshResult{}, nil
					},
				}, true
			},
			GrantSigner: signer, GrantTTL: time.Minute, MinimumRetention: time.Hour,
		},
		db: db, obs: obs,
	}
	h, err := deploymentHandler(core)
	if err != nil {
		t.Fatal(err)
	}
	post := func(path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		return w
	}
	for _, tc := range []struct {
		chain  string
		status int
	}{
		{"315", http.StatusNotFound},
		{"9223372036854775807", http.StatusNotFound},
		{"9223372036854775808", http.StatusBadRequest},
	} {
		if w := post("/deployments/"+tc.chain+"/"+fwss+"/uploads/preflight", `{}`); w.Code != tc.status || selections != 0 {
			t.Fatalf("chain %s response = %d, want %d; selections = %d", tc.chain, w.Code, tc.status, selections)
		}
	}
	path := "/deployments/314/" + fwss + "/uploads/preflight"
	lookup := core.cfg.LookupUpload
	core.cfg.Assessment = &provider.Policy{}
	if w := post(path, `{}`); w.Code != http.StatusServiceUnavailable || selections != 0 || db.upload.ID != "" {
		t.Fatalf("no eligible provider response = %d, lookups = %d, upload = %+v", w.Code, selections, db.upload)
	}
	core.cfg.Assessment = &policy
	for _, tc := range []struct {
		name   string
		lookup func(provider.ID) (UploadProvider, bool)
	}{
		{"missing", func(provider.ID) (UploadProvider, bool) { return UploadProvider{}, false }},
		{"wrong identity", func(id provider.ID) (UploadProvider, bool) {
			p, ok := lookup(id)
			p.ID = "another-provider"
			return p, ok
		}},
		{"invalid route", func(id provider.ID) (UploadProvider, bool) {
			p, ok := lookup(id)
			p.RetrievalURL = "http://insecure.example"
			return p, ok
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core.cfg.LookupUpload = tc.lookup
			if w := post(path, `{}`); w.Code != http.StatusServiceUnavailable || db.upload.ID != "" {
				t.Fatalf("invalid provider response = %d, upload = %+v", w.Code, db.upload)
			}
		})
	}
	core.cfg.LookupUpload = lookup
	if w := post(path, `{"size":1025}`); w.Code != http.StatusBadRequest || db.upload.ID != "" {
		t.Fatalf("oversized preflight response = %d, upload = %+v", w.Code, db.upload)
	}
	w := post(path, `{}`)
	var grant pdphttp.PreflightResponse
	if err := json.Unmarshal(w.Body.Bytes(), &grant); err != nil || w.Code != http.StatusOK {
		t.Fatalf("preflight = %d %q, decode error = %v", w.Code, w.Body, err)
	}
	if db.deployment != (Deployment{ChainID: 314, FWSS: fwss}) ||
		db.upload.ProviderID != providerID || db.upload.Constraints.Size != nil || db.upload.ProviderScope != providerScope ||
		grant.UploadID != db.upload.ID || grant.CreationURL != creation || grant.UploadGrant == "" ||
		grant.MaxSize != 1024 || !grant.CreationExpiresAt.Equal(db.upload.Constraints.CreationDeadline) {
		t.Fatalf("preflight grant does not match scoped upload: response = %+v, upload = %+v", grant, db.upload)
	}
}

func TestConfiguredReplicaShortfallCombinesWithEvidence(t *testing.T) {
	for _, tc := range []struct {
		name              string
		count             int
		funding, capacity EvidenceState
		wantCapacity      EvidenceState
		wantErr           error
	}{
		{"configured shortfall", 2, Unknown, Sufficient, KnownShortfall, errBackendSPs},
		{"observed shortfall", 3, Unknown, KnownShortfall, KnownShortfall, errBackendSPs},
		{"unknown remains unknown", 3, Unknown, Unknown, Unknown, nil},
		{"observed sufficient", 3, Sufficient, Sufficient, Sufficient, nil},
		{"funding remains distinct", 2, KnownShortfall, Unknown, KnownShortfall, errBackendFunds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var policy provider.Policy
			for range tc.count {
				policy.AddConfigured(provider.Configured{Endorsed: true})
			}
			s := service{cfg: Config{Assessment: &policy, BackendEvidence: func() BackendEvidence {
				return BackendEvidence{Funding: tc.funding, Capacity: tc.capacity}
			}}}
			evidence, err := s.checkBackendEvidence()
			if !errors.Is(err, tc.wantErr) || evidence.Capacity != tc.wantCapacity || evidence.Funding != tc.funding {
				t.Fatalf("evidence = %+v, error = %v; want capacity %q, funding %q, error %v",
					evidence, err, tc.wantCapacity, tc.funding, tc.wantErr)
			}
		})
	}
}

type preflightStore struct {
	clientStore
	deployment Deployment
	upload     Upload
}

func (s *preflightStore) CreateDeploymentUpload(_ context.Context, deployment Deployment, client string, provider ProviderID,
	providerScope string, constraints UploadConstraints) (Upload, error) {
	s.deployment = deployment
	s.upload = Upload{ID: "11111111-1111-1111-1111-111111111111", Client: client,
		ProviderID: provider, ProviderScope: providerScope, Constraints: constraints}
	return s.upload, nil
}

func TestAddHTTPReplayAfterDisconnect(t *testing.T) {
	const (
		cid  = "bafkzcibcpybwiktap34inmaex4wbs6cghlq5i2j2yd2bb2zndn5ep7ralzphkdy"
		hash = "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
	)
	ctx, pools := testdb.Postgres(t, 2)
	if err := dbschema.Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	cfg := evm.Config{
		ChainID: 31415926, Verifier: common.HexToAddress("0x9d9"), FWSS: common.HexToAddress("0xf055"),
		Sender: crypto.PubkeyToAddress(key.PublicKey),
		Payee:  common.HexToAddress("0x70997970C51812dc3A010C7d01b50e0d17dc79C8"),
	}
	testdb.Deployments(t, ctx, pools[0], chainevidence.Deployment{
		ChainID: cfg.ChainID, Verifier: cfg.Verifier, FWSS: cfg.FWSS,
	})
	chain, err := evm.New(cfg, new(ethclient.Client), new(evm.LocalSigner))
	if err != nil {
		t.Fatal(err)
	}
	piece, err := piececid.ParseText(cid)
	if err != nil {
		t.Fatal(err)
	}
	nonce := big.NewInt(2)
	meaning := fwsshash.AddPieces(big.NewInt(12345), nonce, 2, func(int) []byte { return piece.Bytes }, 0, nil)
	digest := fwsshash.Digest(fwsshash.Domain(big.NewInt(cfg.ChainID), cfg.FWSS), meaning)
	sig, err := crypto.Sign(digest[:], key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := contractevents.FWSSAdd.Pack(nonce, [][]string{}, [][]string{}, sig)
	if err != nil {
		t.Fatal(err)
	}
	var heads atomic.Int32
	pieceServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		heads.Add(1)
		w.Header().Set("Content-Length", "128")
	}))
	defer pieceServer.Close()
	obs, _, err := telemetry.New(context.Background(), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	requestCtx, disconnect := context.WithCancel(ctx)
	defer disconnect()
	wakes := txmanager.Wakes{Client: WakeAdmissionOutcome}
	writerWork, worker := txmanager.NewStore(pools[0], wakes), txmanager.NewStore(pools[1], wakes)
	admissions := NewStore(pools[0], writerWork, storage.New(pools[0]))
	reader := NewStore(pools[1], worker, storage.New(pools[1]))
	db := &disconnectStore{Store: admissions, disconnect: disconnect}
	deployment := Deployment{ChainID: cfg.ChainID, FWSS: cfg.FWSS.Hex()}
	nonceKey := NonceKey{ChainID: deployment.ChainID, FWSS: deployment.FWSS, Payer: cfg.Sender.Hex(), Nonce: uint256.FromUint64(2)}
	retrievalPrefix := pieceServer.URL + "/provider%2Fpublic/"
	const selectedID ProviderID = "selected"
	const providerScope = "original-binding"
	const reboundScope = "rebound"
	constraints := UploadConstraints{MaxSize: 1024, CreationDeadline: time.Now().Add(time.Hour)}
	upload := must(admissions.CreateDeploymentUpload(ctx, deployment, cfg.Sender.Hex(), selectedID, providerScope, constraints))(t)
	rebound := must(admissions.CreateDeploymentUpload(ctx, deployment, cfg.Sender.Hex(), selectedID, reboundScope, constraints))(t)
	witnessReady, sufficientRetention, providerFound := true, true, false
	funding, capacity := Unknown, Unknown
	refresh := func(_ context.Context, req staging.RefreshRequest) (staging.RefreshResult, error) {
		if req.PieceCID != cid || req.StagingRef != "" {
			t.Fatalf("incorrect source refresh request=%+v", req)
		}
		until := req.RetainUntil
		if !sufficientRetention {
			until = time.Now().Add(time.Minute)
		}
		return staging.RefreshResult{PieceCID: cid, WitnessReady: witnessReady, RetainedUntil: until}, nil
	}
	core := &service{
		cfg: Config{
			Chain: cfg, Client: cfg.Sender, BasePath: "/msp", MinimumRetention: time.Hour,
			LookupUpload: func(id provider.ID) (UploadProvider, bool) {
				return UploadProvider{ID: selectedID, Scope: providerScope, RetrievalURL: retrievalPrefix,
					Refresh: refresh}, providerFound && id == provider.ID(selectedID)
			},
			BackendEvidence: func() BackendEvidence { return BackendEvidence{Funding: funding, Capacity: capacity} },
		},
		db: db, chain: appendAdmissionChain{chain}, obs: obs,
	}
	// A second configured address must not be able to resolve this hash.
	otherCfg := core.cfg
	otherCfg.Chain.FWSS = common.HexToAddress("0x9876")
	h, err := deploymentHandler(core, &service{cfg: otherCfg, db: db})
	if err != nil {
		t.Fatal(err)
	}
	chainID := strconv.FormatInt(cfg.ChainID, 10)
	prefix := "/msp/deployments/" + chainID + "/" + strings.ToLower(cfg.FWSS.Hex())
	requestPrefix := "/msp/deployments/" + chainID + "/0x" + strings.ToUpper(cfg.FWSS.Hex()[2:])
	postPair := func(ctx context.Context, dataset, first, second string, payload []byte) *httptest.ResponseRecorder {
		entry := `{"pieceCid":"` + cid + `","subPieces":[{"subPieceCid":"` + cid + `"}]}`
		body := `{"uploadIds":["` + first + `","` + second + `"],"extraData":"0x` + hex.EncodeToString(payload) +
			`","pieces":[` + entry + `,` + entry + `]}`
		r := httptest.NewRequest(http.MethodPost, requestPrefix+"/pdp/data-sets/"+dataset+"/pieces", strings.NewReader(body)).WithContext(ctx)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	post := func(ctx context.Context, dataset, uploadID string, payload []byte) *httptest.ResponseRecorder {
		return postPair(ctx, dataset, uploadID, uploadID, payload)
	}

	blockedResponse := func(w *httptest.ResponseRecorder, message string) {
		t.Helper()
		if w.Code != http.StatusServiceUnavailable || strings.TrimSpace(w.Body.String()) != message {
			t.Fatalf("response = %d %q; want 503 %q", w.Code, w.Body, message)
		}
		if _, err := reader.FindByNonce(ctx, nonceKey); !errors.Is(err, ErrNotFound) {
			t.Fatalf("rejected admission left a nonce owner: %v", err)
		}
	}
	blocked := func(message string) {
		t.Helper()
		blockedResponse(post(requestCtx, "42", upload.ID, data), message)
	}
	blocked(errSourceUnconfirmed.Error())
	providerFound = true
	blockedResponse(postPair(requestCtx, "42", upload.ID, rebound.ID, data), errSourceUnconfirmed.Error())
	if got := heads.Load(); got != 0 {
		t.Fatalf("%d source HEADs ran before the batch's bindings were validated", got)
	}
	witnessReady = false
	blocked(errSourceUnconfirmed.Error())
	witnessReady, sufficientRetention = true, false
	blocked(errSourceUnconfirmed.Error())
	sufficientRetention, funding = true, KnownShortfall
	blocked(errBackendFunds.Error())
	funding, capacity = Unknown, KnownShortfall
	blocked(errBackendSPs.Error())
	capacity = Unknown

	w := post(requestCtx, "42", upload.ID, data)
	if want := "operation saved; resend the original signed request to recover its transaction hash"; w.Code != http.StatusServiceUnavailable || strings.TrimSpace(w.Body.String()) != want {
		t.Fatalf("disconnected response = %d %q; want 503 %q", w.Code, w.Body, want)
	}
	saved, err := reader.FindByNonce(ctx, nonceKey)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Entries) != 2 {
		t.Fatalf("missing ordered entries: %+v", saved.Entries)
	}
	for _, entry := range saved.Entries {
		if entry != (Entry{PieceCID: cid, UploadID: upload.ID}) {
			t.Fatalf("unexpected retained entry: %+v", entry)
		}
	}
	assertInterests := func() {
		t.Helper()
		var count int
		err := pools[1].QueryRow(ctx, `SELECT count(*) FROM storage_interests WHERE admission_id = $1::text::uuid AND protect`, saved.ID).Scan(&count)
		if err != nil || count != 2 {
			t.Fatalf("repeated piece has %d protected interests; want 2 (error: %v)", count, err)
		}
	}
	assertInterests()
	var observed, retained time.Time
	var sourceURL string
	requireError(t, pools[1].QueryRow(ctx, `SELECT retrieval_url, observed_at, retained_until FROM storage_staged_sources
		WHERE piece_cid = $1 AND provider_id = $2 AND reference = ''`, piece.Bytes, string(upload.ProviderID)).
		Scan(&sourceURL, &observed, &retained), nil)
	if sourceURL != retrievalPrefix+cid || observed.IsZero() || retained.Sub(observed) < time.Hour {
		t.Fatalf("wrong staged source guarantee: %s [%s, %s]", sourceURL, observed, retained)
	}

	// The worker can sign after the HTTP request is gone. Neither the old
	// staging endpoint nor the original upload ID is needed for a replay.
	pieceServer.Close()
	core.cfg.LookupUpload = func(provider.ID) (UploadProvider, bool) {
		t.Fatal("accepted replay resolved an upload binding")
		return UploadProvider{}, false
	}
	funding = KnownShortfall
	claim, err := worker.ClaimDue(ctx, time.Minute)
	if err != nil || claim.ID != saved.ID {
		t.Fatalf("accepted work not discoverable: %+v, %v", claim, err)
	}
	if _, err := worker.ReserveNonce(ctx, claim, 7); err != nil {
		t.Fatal(err)
	}
	if err := worker.SaveSigned(ctx, claim, txmanager.SignedTx{Hash: hash, Raw: []byte{1}}); err != nil {
		t.Fatal(err)
	}
	w = post(ctx, "42", "replacement", data)
	if want := prefix + "/pdp/data-sets/42/pieces/added/" + hash; w.Code != http.StatusCreated || w.Header().Get("Location") != want {
		t.Fatalf("replay response = %d location %q body %q; want 201 location %q", w.Code, w.Header().Get("Location"), w.Body, want)
	}
	assertInterests()

	for _, status := range []struct {
		path string
		code int
	}{
		{w.Header().Get("Location"), http.StatusOK},
		{"/msp/deployments/" + chainID + "/" + otherCfg.Chain.FWSS.Hex() + "/pdp/data-sets/42/pieces/added/" + hash, http.StatusNotFound},
		{"/msp/deployments/0" + chainID + "/" + cfg.FWSS.Hex() + "/pdp/data-sets/42/pieces/added/" + hash, http.StatusBadRequest},
		{prefix + "/pdp/data-sets/18446744073709551616/pieces/added/" + hash, http.StatusBadRequest},
		{"/pdp/data-sets/42/pieces/added/" + hash, http.StatusNotFound},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, status.path, nil))
		if w.Code != status.code {
			t.Fatalf("status at %s = %d %q; want %d", status.path, w.Code, w.Body, status.code)
		}
	}

	w = post(context.Background(), "43", "replacement", data)
	if want := "authorization nonce already belongs to another request"; w.Code != http.StatusConflict || strings.TrimSpace(w.Body.String()) != want {
		t.Fatalf("conflicting replay = %d %q; want 409 %q", w.Code, w.Body, want)
	}

	invalid := slices.Clone(data)
	invalid[len(invalid)-32] ^= 0x80 // Change the signature without changing the ABI envelope.
	w = post(context.Background(), "42", "replacement", invalid)
	if want := "invalid request authorization"; w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != want {
		t.Fatalf("unauthorized replay = %d %q; want 400 %q", w.Code, w.Body, want)
	}
}

// Use real signature verification while substituting the pinned chain reads
// and simulation needed only for a new append.
type appendAdmissionChain struct{ *evm.Adapter }

func (a appendAdmissionChain) VerifyAuthorizationAgainstChain(_ context.Context, req evm.Request) (evm.Authorization, error) {
	auth, err := a.VerifySignedRequest(req, new(uint256.FromUint64(12345)))
	auth.View = evm.View{BlockHash: common.HexToHash("0x1234"), BlockNumber: 8}
	return auth, err
}

func (appendAdmissionChain) EstimateGasLimit(context.Context, []byte, uint256.Int, evm.View) (uint64, error) {
	return 100_000, nil
}

type disconnectStore struct {
	*Store
	disconnect context.CancelFunc
}

func (s *disconnectStore) Accept(ctx context.Context, intent Acceptance) (Admission, error) {
	saved, err := s.Store.Accept(ctx, intent)
	if err == nil {
		s.disconnect()
	}
	return saved, err
}
