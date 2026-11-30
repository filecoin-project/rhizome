package clientservice

import (
	"bytes"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/pdphttp"
	"github.com/filecoin-project/rhizome/internal/store"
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
	h, err := New(Config{Token: "client-token", Chain: evm.Config{FWSS: common.HexToAddress(keeper)},
		Route: store.ProviderRoute{RetrievalURL: "http://curio/public"}}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, token, keeper, ids, data, message string
		status                                  int
	}{
		{"credentials", "wrong-token", "wrong-keeper", `[]`, "bad-hex", "invalid client credentials", 401},
		{"record keeper", "client-token", "wrong-keeper", `[]`, "bad-hex", "unexpected record keeper", 400},
		{"cardinality", "client-token", keeper, `[]`, "bad-hex", "expected one upload ID per ordered piece", 400},
		{"hex", "client-token", keeper, `["upload"]`, "bad-hex", "invalid signed payload", 400},
		{"packed piece", "client-token", keeper, `["upload"]`, "0xaa", "expected unpacked pieces and their upload IDs", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"recordKeeper":"` + tc.keeper + `","uploadIds":` + tc.ids + `,"extraData":"` + tc.data + `","pieces":[{"pieceCid":"outer","subPieces":[{"subPieceCid":"inner"}]}]}`
			r := httptest.NewRequest(http.MethodPost, "/pdp/data-sets/create-and-add", strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer "+tc.token)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status || strings.TrimSpace(w.Body.String()) != tc.message {
				t.Fatalf("response = %d %q; want %d %q", w.Code, w.Body, tc.status, tc.message)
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
