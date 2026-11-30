package clientservice

import (
	"bytes"
	"context"
	"encoding/hex"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/filecoin-project/rhizome/internal/contractevents"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/pdphttp"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/telemetry"
	"github.com/filecoin-project/rhizome/internal/txmanager"
)

func TestAddRequestPreservesSignedPieceOrder(t *testing.T) {
	payer := common.HexToAddress("0x1234")
	piece := func(cid string) pdphttp.Piece {
		return pdphttp.Piece{PieceCID: cid, SubPieces: []pdphttp.SubPiece{{SubPieceCID: cid}}}
	}
	req, err := addRequest(payer, big.NewInt(17), pdphttp.AddRequest{
		Pieces:    []pdphttp.Piece{piece("second"), piece("first"), piece("second")},
		UploadIDs: []string{"one", "two", "three"}, ExtraData: "0x80a1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if req.Payer != payer || req.DataSetID.Int64() != 17 || !bytes.Equal(req.ExtraData, []byte{0x80, 0xa1}) ||
		!slices.Equal(req.PieceCIDs, []string{"second", "first", "second"}) {
		t.Fatalf("incorrect ordered authorization input: %+v", req)
	}
}

func TestCreateHTTPRejectsMalformedEnvelopeInOrder(t *testing.T) {
	const keeper = "0x1111111111111111111111111111111111111111"
	h, err := New(Config{Chain: evm.Config{FWSS: common.HexToAddress(keeper)},
		Route: store.ProviderRoute{RetrievalURL: "http://curio/public"}}, nil, nil, nil)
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
			r := httptest.NewRequest(http.MethodPost, "/pdp/data-sets/create-and-add", strings.NewReader(body))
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

func TestAddHTTPReplayAfterDisconnect(t *testing.T) {
	const (
		cid    = "bafkzcibcpybwiktap34inmaex4wbs6cghlq5i2j2yd2bb2zndn5ep7ralzphkdy"
		upload = "11111111-1111-1111-1111-111111111111"
		hash   = "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
		// Pinned Synapse SDK append signature for this CID, nonce 2 and client dataset 12345.
		sig = "10e260b3442b3e7bf3b478eb5755c065af286dbabbf80cf4341de58f3b6eca1a3191d59240af90a879d58e1de983b7a282f878f45c77e82c41c2d8440dcd00441b"
	)
	cfg := evm.Config{
		ChainID: big.NewInt(31415926), Verifier: common.HexToAddress("0x9d9"), FWSS: common.HexToAddress("0xf055"),
		Sender: common.HexToAddress("0x2e988A386a799F506693793c6A5AF6B54dfAaBfB"),
		Payee:  common.HexToAddress("0x70997970C51812dc3A010C7d01b50e0d17dc79C8"),
	}
	chain, err := evm.New(cfg, new(ethclient.Client), new(evm.LocalSigner))
	if err != nil {
		t.Fatal(err)
	}
	data, err := contractevents.FWSSAdd.Pack(big.NewInt(2), [][]string{}, [][]string{}, common.FromHex(sig))
	if err != nil {
		t.Fatal(err)
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "128")
	}))
	defer provider.Close()
	source, err := newPieceSource(provider.URL)
	if err != nil {
		t.Fatal(err)
	}
	obs, _, err := telemetry.New(context.Background(), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, disconnect := context.WithCancel(context.Background())
	defer disconnect()
	route := store.ProviderRoute{RetrievalURL: provider.URL}
	db := &disconnectStore{disconnect: disconnect, upload: store.Upload{ID: upload, Route: route}}
	h := pdphttp.NewHandler(&httpAdapter{
		core: &service{chainConfig: cfg, client: cfg.Sender.Hex(), payer: cfg.Sender, route: route,
			pieceSource: source, db: db, chain: appendAdmissionChain{chain}, obs: obs},
	})
	post := func(ctx context.Context, dataset, uploadID string, payload []byte) *httptest.ResponseRecorder {
		body := `{"uploadIds":["` + uploadID + `"],"extraData":"0x` + hex.EncodeToString(payload) +
			`","pieces":[{"pieceCid":"` + cid + `","subPieces":[{"subPieceCid":"` + cid + `"}]}]}`
		r := httptest.NewRequest(http.MethodPost, "/pdp/data-sets/"+dataset+"/pieces", strings.NewReader(body)).WithContext(ctx)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	w := post(ctx, "42", upload, data)
	if want := "operation saved; resend the original signed request to recover its transaction hash"; w.Code != http.StatusServiceUnavailable || strings.TrimSpace(w.Body.String()) != want {
		t.Fatalf("disconnected response = %d %q; want 503 %q", w.Code, w.Body, want)
	}

	// The worker can sign after the HTTP request is gone. Neither the old
	// staging endpoint nor the original upload ID is needed for a replay.
	provider.Close()
	db.saved.Signed = &txmanager.SignedTx{Hash: hash}
	w = post(context.Background(), "42", "replacement", data)
	if want := "/pdp/data-sets/42/pieces/added/" + hash; w.Code != http.StatusCreated || w.Header().Get("Location") != want {
		t.Fatalf("replay response = %d location %q body %q; want 201 location %q", w.Code, w.Header().Get("Location"), w.Body, want)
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
	return a.VerifySignedRequest(req, big.NewInt(12345))
}

func (appendAdmissionChain) EstimateGasLimit(context.Context, []byte, *big.Int, evm.View) (uint64, error) {
	return 100_000, nil
}

type disconnectStore struct {
	clientStore
	disconnect context.CancelFunc
	upload     store.Upload
	saved      store.Admission
}

func (s *disconnectStore) GetUpload(_ context.Context, _, id string) (store.Upload, error) {
	if id != s.upload.ID {
		return store.Upload{}, store.ErrNotFound
	}
	return s.upload, nil
}

func (s *disconnectStore) FindByNonce(_ context.Context, key store.NonceKey) (store.Admission, error) {
	if s.saved.ID == "" || s.saved.AddNonce != key {
		return store.Admission{}, store.ErrNotFound
	}
	return s.saved, nil
}

func (s *disconnectStore) Accept(_ context.Context, intent store.Acceptance) (store.Admission, error) {
	s.saved = store.Admission{ID: "accepted-operation", Acceptance: intent}
	s.disconnect()
	return s.saved, nil
}
