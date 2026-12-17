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
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/platform/curio/staging"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	dbschema "github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/protocol/fwsshash"
	"github.com/filecoin-project/rhizome/internal/protocol/pdphttp"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/filecoin-project/rhizome/internal/provider"
	"github.com/filecoin-project/rhizome/internal/storage"

	"github.com/filecoin-project/rhizome/internal/platform/telemetry"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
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
					ID: ProviderID(id), CreationURL: creation, Audience: "provider", MaxSize: 1024,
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
	if w := post("/deployments/314/0x2222222222222222222222222222222222222222/uploads/preflight", `{}`); w.Code != http.StatusNotFound || selections != 0 {
		t.Fatalf("wrong FWSS on enabled chain: status=%d selections=%d", w.Code, selections)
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
		db.upload.ProviderID != providerID || db.upload.Constraints.Size != nil ||
		grant.UploadID != db.upload.ID || grant.CreationURL != creation || grant.UploadGrant == "" ||
		grant.MaxSize != 1024 || !grant.CreationExpiresAt.Equal(db.upload.Constraints.CreationDeadline) {
		t.Fatalf("preflight grant does not match scoped upload: response = %+v, upload = %+v", grant, db.upload)
	}
}

func TestConfiguredReplicaShortfallCombinesWithEvidence(t *testing.T) {
	for _, tc := range []struct {
		name      string
		external  *BackendEvidence
		enough    bool
		lookupErr error
		skipRead  bool
		want      BackendEvidence
		wantErr   error
	}{
		{"destination shortfall overrides positive evidence", &BackendEvidence{Sufficient, Sufficient},
			false, nil, false, BackendEvidence{Sufficient, KnownShortfall}, errBackendSPs},
		{"observed capacity shortfall blocks without a read", &BackendEvidence{Unknown, KnownShortfall},
			true, nil, true, BackendEvidence{Unknown, KnownShortfall}, errBackendSPs},
		{"unknown remains unknown", nil,
			true, nil, false, BackendEvidence{Unknown, Unknown}, nil},
		{"positive evidence stays sufficient", &BackendEvidence{Sufficient, Sufficient},
			true, nil, false, BackendEvidence{Sufficient, Sufficient}, nil},
		{"funding takes precedence over capacity", &BackendEvidence{KnownShortfall, KnownShortfall},
			false, nil, true, BackendEvidence{KnownShortfall, KnownShortfall}, errBackendFunds},
		{"failed eligibility lookup is unavailable", nil,
			false, errors.New("lookup failed"), false, BackendEvidence{Unknown, Unknown}, errUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := service{cfg: Config{
				HasEnoughEligibleDestinations: func(context.Context, string) (bool, error) {
					if tc.skipRead {
						t.Fatal("read destinations despite a known shortfall")
					}
					return tc.enough, tc.lookupErr
				},
			}}
			if tc.external != nil {
				s.cfg.BackendEvidence = func() BackendEvidence { return *tc.external }
			}
			evidence, err := s.checkBackendEvidence(context.Background(), placementprofile.Standard)
			if evidence != tc.want || !errors.Is(err, tc.wantErr) {
				t.Fatalf("evidence = %+v, error = %v; want %+v, %v", evidence, err, tc.want, tc.wantErr)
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
	constraints UploadConstraints) (Upload, error) {
	s.deployment = deployment
	s.upload = Upload{ID: "11111111-1111-1111-1111-111111111111", Client: client,
		ProviderID: provider, Constraints: constraints}
	return s.upload, nil
}

func TestPostgresOrderedSourceBindings(t *testing.T) {
	ctx, writer, reader := newAdmissionStores(t)
	a, b := must(piececid.ParseText(testPieceA))(t), must(piececid.ParseText(testPieceB))(t)
	sizes := map[string]int64{"/" + testPieceA: a.RawSize(), "/" + testPieceB: b.RawSize()}
	var heads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heads.Add(1)
		w.Header().Set("Content-Length", strconv.FormatInt(sizes[r.URL.Path], 10))
	}))
	defer server.Close()
	var refreshed []string
	core := &service{db: writer, client: "alice", deployment: testDeployment, cfg: Config{
		MinimumRetention: time.Minute,
		LookupUpload: func(id provider.ID) (UploadProvider, bool) {
			return UploadProvider{ID: ProviderID(id), RetrievalURL: server.URL + "/",
				Refresh: func(_ context.Context, req staging.RefreshRequest) (staging.RefreshResult, error) {
					refreshed = append(refreshed, string(id)+":"+req.PieceCID)
					return staging.RefreshResult{PieceCID: req.PieceCID, WitnessReady: true, RetainedUntil: req.RetainUntil}, nil
				}}, true
		},
	}}
	upload := func(id ProviderID, constraint string) string {
		bounds := must(uploadConstraints(pdphttp.PreflightRequest{PieceCID: constraint}))(t)
		bounds.MaxSize, bounds.CreationDeadline = 1024, time.Now().Add(time.Hour)
		return must(writer.CreateDeploymentUpload(ctx, testDeployment, core.client, id, bounds))(t).ID
	}
	first := upload("A", "")
	pieces := []piececid.Piece{a, b, a}
	ids := []string{first, first, upload("B", testPieceB)}
	minimumUntil := core.minimumSourceDeadline()
	_, _, err := core.checkSources(ctx, pieces, ids, minimumUntil)
	requireError(t, err, errUploadConstraints)
	if heads.Load() != 0 || len(refreshed) != 0 {
		t.Fatal("provider contacted before final upload constraints were checked")
	}

	for i, last := range []ProviderID{"A", "B"} {
		ids[2] = upload(last, testPieceA)
		heads.Store(0)
		refreshed = nil
		entries, evidence, err := core.checkSources(ctx, pieces, ids, minimumUntil)
		requireError(t, err, nil)
		want := []string{"A:" + testPieceA, "A:" + testPieceB}
		if last == "B" {
			want = append(want, "B:"+testPieceA)
		}
		if int(heads.Load()) != len(want) || !slices.Equal(refreshed, want) {
			t.Fatalf("HEADs = %d, refreshes = %v; want one of each for %v", heads.Load(), refreshed, want)
		}
		input := withCreate(acceptanceForEntries(core.client, strconv.Itoa(10+i), entries, evidence), uint256.FromUint64(uint64(20+i)))
		input.MinimumSourceUntil = minimumUntil
		accepted := must(writer.Accept(ctx, input))(t)
		saved := must(reader.GetAdmission(ctx, accepted.ID))(t)
		requireSameAdmission(t, saved, accepted)
		requireProtectedInterests(t, ctx, reader, saved)
		if len(saved.Entries) != len(pieces) {
			t.Fatalf("retained %d of %d entries", len(saved.Entries), len(pieces))
		}
		for j, entry := range saved.Entries {
			if entry.UploadID != ids[j] || !bytes.Equal(entry.PieceCID, pieces[j].Bytes) {
				t.Fatalf("entry %d lost piece or upload attribution: %+v", j, entry)
			}
		}
		var copies int
		requireError(t, reader.pool.QueryRow(ctx, `SELECT count(*) FROM storage_staged_sources
			WHERE piece_cid = $1 AND reference = ''`, a.Bytes).Scan(&copies), nil)
		if copies != i+1 {
			t.Fatalf("staged copies of A = %d; want %d", copies, i+1)
		}
	}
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
	wire := &appendAdmissionRPC{cfg: cfg}
	server := rpc.NewServer()
	t.Cleanup(server.Stop)
	requireError(t, server.RegisterName("eth", wire), nil)
	client := rpc.DialInProc(server)
	t.Cleanup(client.Close)
	chain, err := evm.New(cfg, ethclient.NewClient(client), new(evm.LocalSigner))
	if err != nil {
		t.Fatal(err)
	}
	piece, err := piececid.ParseText(cid)
	if err != nil {
		t.Fatal(err)
	}
	clientID := big.NewInt(12345)
	domain := fwsshash.Domain(big.NewInt(cfg.ChainID), cfg.FWSS)
	sign := func(meaning common.Hash) []byte {
		digest := fwsshash.Digest(domain, meaning)
		return must(crypto.Sign(digest[:], key))(t)
	}
	packAdd := func(nonce int64, count int, piece piececid.Piece) []byte {
		n := big.NewInt(nonce)
		sig := sign(fwsshash.AddPieces(clientID, n, count, func(int) []byte { return piece.Bytes }, 0, nil))
		return must(contractevents.FWSSAdd.Pack(n, [][]string{}, [][]string{}, sig))(t)
	}
	data := packAdd(2, 2, piece)
	initial := must(piececid.ParseText(testPieceB))(t)
	createSignature := sign(fwsshash.CreateDataSet(clientID, cfg.Payee, fwsshash.Metadata(0, nil)))
	createData := must(contractevents.FWSSCreate.Pack(cfg.Sender, clientID, []string{}, []string{}, createSignature))(t)
	combined := must(contractevents.PDPCreateAndAdd.Pack(createData, packAdd(3, 1, initial)))(t)
	create := must(chain.VerifySignedRequest(evm.Request{Payer: cfg.Sender, PieceCIDs: []string{testPieceB}, ExtraData: combined}, nil))(t)
	const creationSenderNonce, datasetID = uint64(6), uint64(42)
	cleanupDeposit := uint256.FromUint64(1000)
	signed := must(types.SignTx(types.NewTx(&types.DynamicFeeTx{
		ChainID: big.NewInt(cfg.ChainID), Nonce: creationSenderNonce, To: &cfg.Verifier,
		Value: cleanupDeposit.Big(), Gas: 100_000, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(4), Data: create.Calldata,
	}), types.NewLondonSigner(big.NewInt(cfg.ChainID)), key))(t)
	wire.setCreation(t, signed, datasetID, initial, common.HexToHash("0x1234"))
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
	wakes := txmanager.Wakes{}
	writerWork, worker := txmanager.NewStore(pools[0], wakes), txmanager.NewStore(pools[1], wakes)
	admissions := NewStore(pools[0], writerWork, storage.New(pools[0]))
	reader := NewStore(pools[1], worker, storage.New(pools[1]))
	db := &disconnectStore{Store: admissions, disconnect: disconnect}
	deployment := Deployment{ChainID: cfg.ChainID, FWSS: cfg.FWSS.Hex()}
	nonceKey := NonceKey{ChainID: deployment.ChainID, Payer: cfg.Sender.Hex(), Nonce: uint256.FromUint64(2)}
	retrievalPrefix := pieceServer.URL + "/provider%2Fpublic/"
	const selectedID ProviderID = "selected"
	constraints := UploadConstraints{MaxSize: 1024, CreationDeadline: time.Now().Add(time.Hour)}
	upload := must(admissions.CreateDeploymentUpload(ctx, deployment, cfg.Sender.Hex(), selectedID, constraints))(t)
	other := must(admissions.CreateDeploymentUpload(ctx, deployment, cfg.Sender.Hex(), "other-provider", constraints))(t)
	witnessReady, providerFound := true, false
	var retentionLimit time.Time
	funding, capacity := Unknown, Unknown
	enoughDestinations := true
	var capacityErr error
	refresh := func(_ context.Context, req staging.RefreshRequest) (staging.RefreshResult, error) {
		if req.PieceCID != cid || req.StagingRef != "" {
			t.Fatalf("incorrect source refresh request=%+v", req)
		}
		until := req.RetainUntil
		if !retentionLimit.IsZero() {
			until = retentionLimit
		}
		return staging.RefreshResult{PieceCID: cid, WitnessReady: witnessReady, RetainedUntil: until}, nil
	}
	core := &service{
		cfg: Config{
			Chain: cfg, Client: cfg.Sender, BasePath: "/msp", MinimumRetention: time.Hour,
			LookupUpload: func(id provider.ID) (UploadProvider, bool) {
				return UploadProvider{ID: selectedID, RetrievalURL: retrievalPrefix,
					Refresh: refresh}, providerFound && id == provider.ID(selectedID)
			},
			BackendEvidence: func() BackendEvidence { return BackendEvidence{Funding: funding, Capacity: capacity} },
			HasEnoughEligibleDestinations: func(_ context.Context, profile string) (bool, error) {
				if profile != placementprofile.Standard {
					t.Fatalf("capacity assessed for the wrong profile: %q", profile)
				}
				return enoughDestinations, capacityErr
			},
		},
		db: db, chain: chain, obs: obs,
	}
	h, err := deploymentHandler(core)
	if err != nil {
		t.Fatal(err)
	}
	chainID := strconv.FormatInt(cfg.ChainID, 10)
	prefix := "/msp/deployments/" + chainID + "/" + strings.ToLower(cfg.FWSS.Hex())
	requestPrefix := "/msp/deployments/" + chainID + "/0x" + strings.ToUpper(cfg.FWSS.Hex()[2:])
	postPair := func(ctx context.Context, dataset, pieceCID, first, second string, payload []byte) *httptest.ResponseRecorder {
		entry := `{"pieceCid":"` + pieceCID + `","subPieces":[{"subPieceCid":"` + pieceCID + `"}]}`
		path, keeper := dataset+"/pieces", ""
		if dataset == "" {
			path, keeper = "create-and-add", `"recordKeeper":"`+cfg.FWSS.Hex()+`",`
		}
		body := `{` + keeper + `"uploadIds":["` + first + `","` + second + `"],"extraData":"0x` + hex.EncodeToString(payload) +
			`","pieces":[` + entry + `,` + entry + `]}`
		r := httptest.NewRequest(http.MethodPost, requestPrefix+"/pdp/data-sets/"+path, strings.NewReader(body)).WithContext(ctx)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	post := func(ctx context.Context, dataset, uploadID string, payload []byte) *httptest.ResponseRecorder {
		return postPair(ctx, dataset, cid, uploadID, uploadID, payload)
	}
	rejected := func(w *httptest.ResponseRecorder, status int, want error) {
		t.Helper()
		if w.Code != status || strings.TrimSpace(w.Body.String()) != want.Error() || w.Header().Get("Location") != "" {
			t.Fatalf("rejected replay = %d %q location %q; want %d %q and no location", w.Code, w.Body, w.Header().Get("Location"), status, want)
		}
	}
	invalidSignature := func(data []byte) []byte {
		invalid := slices.Clone(data)
		invalid[len(invalid)-32] ^= 0x80 // Change the signature without changing the ABI envelope.
		return invalid
	}
	external := post(requestCtx, "42", upload.ID, data)
	if external.Code != http.StatusBadRequest || strings.TrimSpace(external.Body.String()) != errAuthorization.Error() {
		t.Fatalf("same-route external dataset append = %d %q; want invalid authorization", external.Code, external.Body)
	}
	requireAcceptanceWrites(t, ctx, reader, 0, 0, 0)
	if got := heads.Load(); got != 0 {
		t.Fatalf("external append made %d source requests before rejection", got)
	}

	// The SDK can append using the signed attempt before Txmanager records
	// the creation's canonical receipt.
	seed := acceptance(upload, "3", testPieceB)
	seed = withCreate(seed, *create.CreateNonce)
	seed.FWSS, seed.Payee, seed.AddNonce = deployment.FWSS, cfg.Payee.Hex(), core.nonceKey(create.AddNonce)
	seed.CreateNonce = new(core.nonceKey(*create.CreateNonce))
	seed.Binding = create.Binding
	seed.Call = txmanager.Call{ChainID: cfg.ChainID, Sender: cfg.Sender.Hex(), Target: cfg.Verifier.Hex(),
		Value: cleanupDeposit, GasLimit: 100_000, Data: create.Calldata}
	created := must(admissions.Accept(ctx, seed))(t)
	raw := must(signed.MarshalBinary())(t)
	creationClaim := issueAdmission(t, ctx, admissions, created, creationSenderNonce, txmanager.SignedTx{Hash: signed.Hash().Hex(), Raw: raw})
	_, err = reader.CurrentDataset(ctx, deployment.ChainID, created.DatasetRef)
	requireError(t, err, ErrNotFound)

	// Storage shares this payer's nonce space, but has no retained client
	// authorization. Check the incoming signature before disclosing a collision.
	batch := pgtype.UUID{Bytes: [16]byte{1}, Valid: true}
	requireError(t, admissions.begin(ctx, func(tx pgx.Tx) error {
		return txmanager.ClaimFWSS(ctx, tx, "storage", batch, []txmanager.FWSSClaim{{
			ChainID: cfg.ChainID, Payer: cfg.Sender.Hex(), Nonce: uint256.FromUint64(4),
			Role: "add", AuthorizationDigest: bytes.Repeat([]byte{1}, 32),
		}})
	}), nil)
	collision := packAdd(4, 2, piece)
	for _, dataset := range []string{"42", ""} {
		payload := collision
		if dataset == "" {
			payload = must(contractevents.PDPCreateAndAdd.Pack(createData, collision))(t)
		}
		rejected(post(ctx, dataset, upload.ID, payload), http.StatusConflict, errNonceConflict)
		rejected(post(ctx, dataset, upload.ID, invalidSignature(payload)), http.StatusBadRequest, errAuthorization)
	}

	// An unavailable head must not reveal to an unauthenticated create
	// request whether its add nonce is owned by Storage or is unclaimed.
	wire.headUnavailable.Store(true)
	claimed := must(contractevents.PDPCreateAndAdd.Pack(createData, collision))(t)
	unclaimed := must(contractevents.PDPCreateAndAdd.Pack(createData, packAdd(5, 2, piece)))(t)
	rejected(post(ctx, "", upload.ID, claimed), http.StatusConflict, errNonceConflict)
	rejected(post(ctx, "", upload.ID, unclaimed), http.StatusServiceUnavailable, errUnavailable)
	for _, payload := range [][]byte{claimed, unclaimed} {
		rejected(post(ctx, "", upload.ID, invalidSignature(payload)), http.StatusBadRequest, errAuthorization)
	}
	wire.headUnavailable.Store(false)
	requireAcceptanceWrites(t, ctx, reader, 1, 1, 3)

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
	blockedResponse(postPair(requestCtx, "42", cid, upload.ID, other.ID, data), errSourceUnconfirmed.Error())
	if got := heads.Load(); got != 0 {
		t.Fatalf("%d source HEADs ran before the batch's bindings were validated", got)
	}
	witnessReady = false
	blocked(errSourceUnconfirmed.Error())
	witnessReady, retentionLimit = true, time.Now().Add(time.Minute)
	blocked(errSourceUnconfirmed.Error())
	// Enough time at refresh, but not if acceptance waits for its locks.
	retentionLimit = time.Now().Add(core.cfg.MinimumRetention + retentionClockMargin + commitWait/2)
	blocked(errSourceUnconfirmed.Error())
	retentionLimit, funding = time.Time{}, KnownShortfall
	blocked(errBackendFunds.Error())
	funding, capacity = Unknown, KnownShortfall
	blocked(errBackendSPs.Error())
	capacity = Unknown
	enoughDestinations = false
	blocked(errBackendSPs.Error())
	capacityErr = errors.New("eligibility read failed")
	blocked(errUnavailable.Error())
	enoughDestinations, capacityErr = true, nil
	requireAcceptanceWrites(t, ctx, reader, 1, 1, 3)

	// The second instance passes its initial replay lookup, then the first
	// commits while the second is still checking funding.
	var w *httptest.ResponseRecorder
	contender := &service{cfg: core.cfg, db: reader, obs: obs, chain: chain,
		deployment: core.deployment, client: core.client, payer: core.payer}
	contender.cfg.BackendEvidence = func() BackendEvidence {
		w = post(requestCtx, "42", upload.ID, data)
		return BackendEvidence{Funding: KnownShortfall}
	}
	appendRequest := evm.Request{Payer: cfg.Sender, DataSetID: new(datasetID), PieceCIDs: []string{cid, cid}, ExtraData: data}
	recovered := must(contender.admit(ctx, appendRequest, []string{upload.ID, upload.ID}))(t)
	if want := "operation saved; resend the original signed request to recover its transaction hash"; w.Code != http.StatusServiceUnavailable || strings.TrimSpace(w.Body.String()) != want {
		t.Fatalf("disconnected response = %d %q; want 503 %q", w.Code, w.Body, want)
	}
	saved, err := reader.FindByNonce(ctx, nonceKey)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.id != saved.ID {
		t.Fatalf("concurrent shortfall recovered %s, want winner %s", recovered.id, saved.ID)
	}
	var createdID pgtype.UUID
	requireError(t, createdID.Scan(created.ID), nil)
	anchor := evm.View{BlockHash: wire.head.Hash, BlockNumber: uint64(*wire.head.Number)}
	if saved.DatasetRef != created.DatasetRef || saved.AppendCreation == nil ||
		*saved.AppendCreation != (txmanager.AppendCreation{RequestID: createdID, Block: anchor}) {
		t.Fatalf("immediate SDK append did not pin the original local creation: %+v", saved)
	}
	if len(saved.Entries) != 2 {
		t.Fatalf("missing ordered entries: %+v", saved.Entries)
	}
	for _, entry := range saved.Entries {
		if !bytes.Equal(entry.PieceCID, piece.Bytes) || entry.UploadID != upload.ID {
			t.Fatalf("unexpected retained entry: %+v", entry)
		}
	}
	assertInterests := func() {
		t.Helper()
		var count int
		err := pools[1].QueryRow(ctx, `SELECT count(*) FROM client_protection_demand
			WHERE admission_id = $1::text::uuid`, saved.ID).Scan(&count)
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
	_, err = pools[0].Exec(ctx, `UPDATE storage_staged_sources
		SET observed_at = clock_timestamp() - interval '2 hours', retained_until = clock_timestamp() - interval '1 hour'`)
	requireError(t, err, nil)
	recoveryCfg := core.cfg
	recoveryCfg.LookupUpload = func(provider.ID) (UploadProvider, bool) {
		t.Fatal("accepted replay resolved an upload binding")
		return UploadProvider{}, false
	}
	recoveryCfg.HasEnoughEligibleDestinations = func(context.Context, string) (bool, error) {
		t.Fatal("accepted replay reran the capacity gate")
		return false, nil
	}
	funding, capacity = KnownShortfall, KnownShortfall
	h, err = deploymentHandler(&service{cfg: recoveryCfg, db: reader, obs: obs, chain: replayChain{chain}})
	if err != nil {
		t.Fatal(err)
	}
	// The Tx observer can settle the creation later; it was not needed for
	// admission. It must settle before the sender lane can issue the append.
	requireError(t, writerWork.RecordReceipt(ctx, creationClaim, txmanager.Receipt{TxHash: signed.Hash().Hex(),
		BlockHash: wire.head.Hash.Hex(), BlockNumber: uint64(*wire.head.Number),
		Success: true, DatasetID: new(datasetID), PieceIDs: []uint64{0}}, time.Hour), nil)
	// Published canonical evidence suffices even while receipt RPC is unavailable.
	wire.receipt = nil
	preflight := func(want evm.View) {
		t.Helper()
		intent, id, err := core.verifyAuthorizationAgainstChain(ctx, appendRequest)
		if err != nil || id != createdID || intent.Append == nil || intent.Append.Creation != want {
			t.Fatalf("append preflight did not resolve tracked creation at %+v: pin=%+v, request=%s, err=%v",
				want, intent.Append, id, err)
		}
	}
	preflight(anchor)
	issueAdmission(t, ctx, reader, saved, 7, txmanager.SignedTx{Hash: hash, Raw: []byte{1}})

	// The same signed creation re-includes before the worker notices the
	// fork. A new append can observe it; the accepted append cannot move.
	remine := evm.View{BlockHash: common.HexToHash("0x4321"), BlockNumber: anchor.BlockNumber}
	wire.setCreation(t, signed, datasetID, initial, remine.BlockHash)
	preflight(remine)
	published := must(worker.GetRequest(ctx, createdID))(t).Outcome.Receipt
	if published == nil || published.BlockHash != anchor.BlockHash.Hex() {
		t.Fatalf("read-only append preflight changed the worker's published creation: %+v", published)
	}
	stillSaved := must(reader.FindByNonce(ctx, nonceKey))(t)
	if stillSaved.AppendCreation == nil || *stillSaved.AppendCreation != *saved.AppendCreation {
		t.Fatalf("resolving a re-included creation retargeted the accepted append: %+v", stillSaved.AppendCreation)
	}
	w = post(ctx, "42", "replacement", data)
	if want := prefix + "/pdp/data-sets/42/pieces/added/" + hash; w.Code != http.StatusCreated || w.Header().Get("Location") != want {
		t.Fatalf("replay response = %d location %q body %q; want 201 location %q", w.Code, w.Header().Get("Location"), w.Body, want)
	}
	assertInterests()
	requireAcceptanceWrites(t, ctx, reader, 2, 3, 4)

	for _, status := range []struct {
		path string
		code int
	}{
		{w.Header().Get("Location"), http.StatusOK},
		{"/msp/deployments/" + chainID + "/0x0000000000000000000000000000000000009876/pdp/data-sets/42/pieces/added/" + hash, http.StatusNotFound},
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

	rejected(post(ctx, "43", "replacement", data), http.StatusConflict, errNonceConflict)
	changed := postPair(ctx, "42", testPieceB, "replacement", "replacement", packAdd(2, 2, initial))
	rejected(changed, http.StatusConflict, errNonceConflict)
	rejected(post(ctx, "42", "replacement", invalidSignature(data)), http.StatusBadRequest, errAuthorization)
	requireAcceptanceWrites(t, ctx, reader, 2, 3, 4)
}

type appendAdmissionRPC struct {
	cfg             evm.Config
	head            *chainevidence.Block
	headUnavailable atomic.Bool
	tx, receipt     map[string]any
}

func (s *appendAdmissionRPC) setCreation(t *testing.T, tx *types.Transaction, datasetID uint64, p piececid.Piece, hash common.Hash) {
	t.Helper()
	number := hexutil.Uint64(8)
	s.head = &chainevidence.Block{Hash: hash, Number: &number, Transactions: []common.Hash{tx.Hash()}}
	jsonFields := func(v any) map[string]any {
		raw := must(json.Marshal(v))(t)
		var m map[string]any
		requireError(t, json.Unmarshal(raw, &m), nil)
		return m
	}
	s.tx = jsonFields(tx)
	s.tx["from"], s.tx["blockHash"], s.tx["blockNumber"] = s.cfg.Sender, hash, number
	set, zero := common.BigToHash(new(big.Int).SetUint64(datasetID)), new(big.Int)
	logs := make([]*types.Log, 0, 4)
	log := func(address common.Address, data []byte, topics ...common.Hash) {
		logs = append(logs, &types.Log{Address: address, Data: data, Topics: topics,
			BlockHash: hash, BlockNumber: uint64(number), TxHash: tx.Hash(), Index: uint(len(logs))})
	}
	fwss := contractevents.FWSSDataSetCreated
	log(s.cfg.FWSS, must(fwss.Inputs.NonIndexed().Pack(big.NewInt(1), zero, zero, s.cfg.Sender, s.cfg.Sender, s.cfg.Payee, []string{}, []string{}))(t),
		fwss.ID, set, common.Hash{})
	log(s.cfg.Verifier, []byte{}, contractevents.PDPDataSetCreated.ID, set, common.BytesToHash(s.cfg.Sender[:]))
	packed := contractevents.CidsPackedCid{Header: common.BytesToHash(p.Bytes[:len(p.Bytes)-32]), Root: [32]byte(p.Bytes[len(p.Bytes)-32:])}
	pdp := contractevents.PDPPiecesAddedV2
	log(s.cfg.Verifier, must(pdp.Inputs.NonIndexed().Pack(zero, []contractevents.CidsPackedCid{packed}))(t), pdp.ID, set)
	added := contractevents.FWSSPieceAdded
	log(s.cfg.FWSS, must(added.Inputs.NonIndexed().Pack(contractevents.CidsCid{Data: p.Bytes}, []string{}, []string{}))(t), added.ID, set, common.Hash{})
	s.receipt = jsonFields(&types.Receipt{TxHash: tx.Hash(), BlockHash: hash, BlockNumber: new(big.Int).SetUint64(uint64(number)),
		Status: types.ReceiptStatusSuccessful, Logs: logs})
	s.receipt["from"], s.receipt["to"] = s.cfg.Sender, s.cfg.Verifier
}

func (s *appendAdmissionRPC) GetBlockByNumber(at string, full bool) (*chainevidence.Block, error) {
	if at == "latest" && s.headUnavailable.Load() {
		return nil, errors.New("chain head unavailable")
	}
	if !full && (at == "latest" || at == hexutil.EncodeUint64(uint64(*s.head.Number))) {
		return s.head, nil
	}
	return nil, errors.New("unexpected block query")
}

func (s *appendAdmissionRPC) GetBlockByHash(hash common.Hash, full bool) (*chainevidence.Block, error) {
	if !full && hash == s.head.Hash {
		return s.head, nil
	}
	return nil, errors.New("unexpected block query")
}

func (s *appendAdmissionRPC) GetTransactionByHash(id common.Hash) map[string]any {
	if id == s.head.Transactions[0] {
		return s.tx
	}
	return nil
}

func (s *appendAdmissionRPC) GetTransactionReceipt(id common.Hash) map[string]any {
	if id == s.head.Transactions[0] {
		return s.receipt
	}
	return nil
}

func (s *appendAdmissionRPC) Call(call chainevidence.ReadCall, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if at.BlockHash == nil || *at.BlockHash != s.head.Hash || !at.RequireCanonical || call.From != s.cfg.Sender {
		return nil, errors.New("append call is not pinned")
	}
	pdp, fwss := contractevents.PDPABI, contractevents.FWSSABI
	switch set := big.NewInt(42); {
	case call.To == s.cfg.Verifier && bytes.Equal(call.Data, contractevents.PDP.PackGetDataSetListener(set)):
		return pdp.Methods["getDataSetListener"].Outputs.Pack(s.cfg.FWSS)
	case call.To == s.cfg.Verifier && bytes.Equal(call.Data, contractevents.PDP.PackGetDataSetStorageProvider(set)):
		return pdp.Methods["getDataSetStorageProvider"].Outputs.Pack(s.cfg.Sender, common.Address{})
	case call.To == s.cfg.FWSS && bytes.Equal(call.Data, contractevents.FWSS.PackGetDataSet(set)):
		z := new(big.Int)
		return fwss.Methods["getDataSet"].Outputs.Pack(contractevents.DataSetInfoView{
			PdpRailId: big.NewInt(1), CacheMissRailId: z, CdnRailId: z, Payer: s.cfg.Sender, Payee: s.cfg.Payee,
			ServiceProvider: s.cfg.Sender, CommissionBps: z, ClientDataSetId: big.NewInt(12345),
			PdpEndEpoch: z, ProviderId: z, PendingOneTimePayments: z, LifecycleReserveBalance: z, DataSetId: set,
		})
	}
	return nil, errors.New("unexpected append call")
}

func (s *appendAdmissionRPC) EstimateGas(_ chainevidence.ReadCall, at rpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	if at.BlockHash == nil || *at.BlockHash != s.head.Hash || !at.RequireCanonical {
		return 0, errors.New("gas estimate not pinned")
	}
	return 100_000, nil
}

type replayChain struct{ *evm.Adapter }

func (replayChain) VerifyAuthorizationAgainstChain(context.Context, evm.Request, evm.CreationLookup) (evm.Authorization, error) {
	return evm.Authorization{}, errors.New("replay attempted chain preflight")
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
