package signerrpc

import (
	"encoding/json"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"

	"github.com/filecoin-project/rhizome/internal/platform/signer"
	"github.com/filecoin-project/rhizome/internal/platform/signer/signerwire"
)

func TestSignBackendAuthorization(t *testing.T) {
	h, cfg := newTestSigner(t)
	signerClient := dialTestSigner(t, h, cfg)
	first := testPiece(0x11)
	second := testPiece(0x22)
	wideID := new(big.Int).SetBit(big.NewInt(91), 255, 1)
	create := signerwire.CreateDataSet{
		Payer: cfg.Sender, Payee: cfg.CurioPayees[0], ClientDataSetID: (*hexutil.Big)(wideID),
		Metadata: []signerwire.MetadataEntry{{Key: "withCDN", Value: "false"}, {Key: "name", Value: "rhizome"}},
	}
	add := signerwire.AddPieces{
		Payer: cfg.Sender, DataSetID: testID(7), ClientDataSetID: (*hexutil.Big)(wideID), Nonce: testID(92),
		PieceData: []hexutil.Bytes{first, second},
		PieceMetadata: []signerwire.PieceMetadata{
			{PieceIndex: 0, Metadata: []signerwire.MetadataEntry{{Key: "tag", Value: "first"}}},
			{PieceIndex: 1},
		},
	}
	createSig, err := signerClient.SignCreateDataSet(t.Context(), create)
	if err != nil {
		t.Fatal(err)
	}
	requireFWSSSignature(t, cfg, "CreateDataSet", apitypes.TypedDataMessage{
		"clientDataSetId": wideID, "payee": cfg.CurioPayees[0].Hex(),
		"metadata": []apitypes.TypedDataMessage{{"key": "withCDN", "value": "false"}, {"key": "name", "value": "rhizome"}},
	}, createSig)
	create.Payee = cfg.CurioPayees[1]
	create.ClientDataSetID = testID(0)
	secondClient := signerClient.Bind(signer.Scope{ChainID: big.NewInt(DevnetChainID), Sender: cfg.Sender, Verifier: cfg.Verifier, FWSS: cfg.FWSS, CurioPayee: &cfg.CurioPayees[1]})
	createSig, err = secondClient.SignCreateDataSet(t.Context(), create)
	if err != nil {
		t.Fatal(err)
	}
	requireFWSSSignature(t, cfg, "CreateDataSet", apitypes.TypedDataMessage{
		"clientDataSetId": big.NewInt(0), "payee": cfg.CurioPayees[1].Hex(),
		"metadata": []apitypes.TypedDataMessage{{"key": "withCDN", "value": "false"}, {"key": "name", "value": "rhizome"}},
	}, createSig)

	addMessage := apitypes.TypedDataMessage{
		"clientDataSetId": wideID, "nonce": big.NewInt(92),
		"pieceData": []apitypes.TypedDataMessage{{"data": []byte(first)}, {"data": []byte(second)}},
		"pieceMetadata": []apitypes.TypedDataMessage{
			{"pieceIndex": big.NewInt(0), "metadata": []apitypes.TypedDataMessage{{"key": "tag", "value": "first"}}},
			{"pieceIndex": big.NewInt(1), "metadata": []apitypes.TypedDataMessage{}},
		},
	}
	addSig, err := signerClient.SignAddPieces(t.Context(), add)
	if err != nil {
		t.Fatal(err)
	}
	requireFWSSSignature(t, cfg, "AddPieces", addMessage, addSig)
	add.DataSetID = testID(14)
	add.ClientDataSetID = testID(0)
	addMessage["clientDataSetId"] = big.NewInt(0)
	addSig, err = secondClient.SignAddPieces(t.Context(), add)
	if err != nil {
		t.Fatal(err)
	}
	requireFWSSSignature(t, cfg, "AddPieces", addMessage, addSig)
	add.PieceMetadata = nil
	addMessage["pieceMetadata"] = []apitypes.TypedDataMessage{}
	addSig, err = secondClient.SignAddPieces(t.Context(), add)
	if err != nil {
		t.Fatal(err)
	}
	requireFWSSSignature(t, cfg, "AddPieces", addMessage, addSig)
}

func TestAddHashUsesExplicitMetadataIndices(t *testing.T) {
	// Scope validation rejects non-positional indices, but the typed hash must
	// commit to the supplied indices, in array order, without imposing policy.
	const wideIndex = 1<<32 + 3
	clientID := new(big.Int).Lsh(big.NewInt(1), 255)
	piece := testPiece(0x11)
	req := signerwire.AddPieces{
		ClientDataSetID: (*hexutil.Big)(clientID), Nonce: testID(92),
		PieceData:     []hexutil.Bytes{piece},
		PieceMetadata: []signerwire.PieceMetadata{{PieceIndex: wideIndex}, {PieceIndex: 1}},
	}
	typed := fwssTypedData(Config{}, "AddPieces", apitypes.TypedDataMessage{
		"clientDataSetId": clientID, "nonce": big.NewInt(92),
		"pieceData": []apitypes.TypedDataMessage{{"data": []byte(piece)}},
		"pieceMetadata": []apitypes.TypedDataMessage{
			{"pieceIndex": big.NewInt(wideIndex), "metadata": []apitypes.TypedDataMessage{}},
			{"pieceIndex": big.NewInt(1), "metadata": []apitypes.TypedDataMessage{}},
		},
	})
	want, err := typed.HashStruct(typed.PrimaryType, typed.Message)
	if err != nil {
		t.Fatal(err)
	}
	if got := addHash(req); got != common.BytesToHash(want) {
		t.Fatalf("AddPieces struct hash = %s, want %x", got, want)
	}
}

func TestRejectOutOfScopeBackendAuthorization(t *testing.T) {
	h, cfg := newTestSigner(t)
	signerClient := dialTestSigner(t, h, cfg)
	other := common.HexToAddress("0xbad1")
	create := signerwire.CreateDataSet{Payer: cfg.Sender, Payee: cfg.CurioPayees[0], ClientDataSetID: testID(91)}
	wrongPayee, wrongPayer := create, create
	wrongPayee.Payee, wrongPayer.Payer = other, other
	for _, req := range []signerwire.CreateDataSet{wrongPayee, wrongPayer} {
		_, err := signerClient.SignCreateDataSet(t.Context(), req)
		requireRPCError(t, err, -32602)
	}
	// A different allowed payee must not be usable through this bound scope.
	create.Payee = cfg.CurioPayees[1]
	_, err := signerClient.SignCreateDataSet(t.Context(), create)
	requireRPCError(t, err, -32602)
	_, err = signerClient.SignAddPieces(t.Context(), signerwire.AddPieces{
		Payer: cfg.Sender, DataSetID: testID(14), ClientDataSetID: testID(0), Nonce: testID(92),
		PieceData: []hexutil.Bytes{testPiece(0x11)},
	})
	requireRPCError(t, err, -32602)
	create.Payee = cfg.CurioPayees[0]

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": signerwire.SignCreateDataSetMethod,
		"params": []any{testSigningScope(cfg, &cfg.CurioPayees[0]), map[string]any{"payer": cfg.Sender, "payee": cfg.CurioPayees[0], "clientDataSetId": "0x5b", "domain": other}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := invoke(t, h, string(body)); res.Error == nil || res.Error.Code != -32602 {
		t.Fatalf("caller could supply an EIP-712 domain: %+v", res)
	}

	add := signerwire.AddPieces{
		Payer: cfg.Sender, DataSetID: testID(7), ClientDataSetID: (*hexutil.Big)(new(big.Int).SetBit(big.NewInt(91), 255, 1)), Nonce: testID(92),
		PieceData: []hexutil.Bytes{testPiece(0x11)},
	}
	for _, tc := range []struct {
		name   string
		change func(*signerwire.AddPieces)
		code   int
	}{
		{"other requesting payer", func(req *signerwire.AddPieces) { req.Payer = other }, -32602},
		{"other dataset payee", func(req *signerwire.AddPieces) { req.DataSetID = testID(8) }, -32602},
		{"other dataset listener", func(req *signerwire.AddPieces) { req.DataSetID = testID(9) }, -32602},
		{"other dataset payer", func(req *signerwire.AddPieces) { req.DataSetID = testID(10) }, -32602},
		{"unavailable dataset", func(req *signerwire.AddPieces) { req.DataSetID = testID(12) }, -32603},
		{"truncated dataset response", func(req *signerwire.AddPieces) { req.DataSetID = testID(13) }, -32603},
		{"wrong signed client ID with matching low bits", func(req *signerwire.AddPieces) { req.ClientDataSetID = testID(91) }, -32602},
		{"creation nonce", func(req *signerwire.AddPieces) { req.Nonce = req.ClientDataSetID }, -32602},
		{"unset verifier dataset ID", func(req *signerwire.AddPieces) { req.DataSetID = nil }, -32602},
		{"zero verifier dataset ID", func(req *signerwire.AddPieces) { req.DataSetID = testID(0) }, -32602},
		{"zero add nonce", func(req *signerwire.AddPieces) { req.Nonce = testID(0) }, -32602},
		{"unbounded pieces", func(req *signerwire.AddPieces) {
			piece := req.PieceData[0]
			req.PieceData = make([]hexutil.Bytes, 65)
			for i := range req.PieceData {
				req.PieceData[i] = piece
			}
		}, -32602},
		{"out of range metadata index", func(req *signerwire.AddPieces) {
			req.PieceMetadata = []signerwire.PieceMetadata{{PieceIndex: 1}}
		}, -32602},
		{"metadata budget", func(req *signerwire.AddPieces) {
			piece := req.PieceData[0]
			req.PieceData = make([]hexutil.Bytes, 48)
			req.PieceMetadata = make([]signerwire.PieceMetadata, 48)
			value := strings.Repeat("v", 96)
			metadata := []signerwire.MetadataEntry{
				{Key: strings.Repeat("a", 32), Value: value},
				{Key: strings.Repeat("b", 32), Value: value},
				{Key: strings.Repeat("c", 32), Value: value},
			}
			for i := range req.PieceData {
				req.PieceData[i] = piece
				req.PieceMetadata[i] = signerwire.PieceMetadata{PieceIndex: hexutil.Uint64(i), Metadata: metadata}
			}
		}, -32602},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := add
			tc.change(&req)
			_, err := signerClient.SignAddPieces(t.Context(), req)
			requireRPCError(t, err, tc.code)
		})
	}
}

func testID(id int64) *hexutil.Big { return (*hexutil.Big)(big.NewInt(id)) }

func testPiece(root byte) hexutil.Bytes {
	piece := make(hexutil.Bytes, 39)
	copy(piece, []byte{0x01, 0x55, 0x91, 0x20, 34, 0, 2})
	piece[7] = root
	return piece
}

func fwssTypedData(cfg Config, primary string, message apitypes.TypedDataMessage) apitypes.TypedData {
	domain := apitypes.TypedDataDomain{
		Name: "FilecoinWarmStorageService", Version: "1", ChainId: math.NewHexOrDecimal256(31415926),
		VerifyingContract: cfg.FWSS.Hex(),
	}
	schema := apitypes.Types{
		"EIP712Domain":  {{Name: "name", Type: "string"}, {Name: "version", Type: "string"}, {Name: "chainId", Type: "uint256"}, {Name: "verifyingContract", Type: "address"}},
		"MetadataEntry": {{Name: "key", Type: "string"}, {Name: "value", Type: "string"}},
		"Cid":           {{Name: "data", Type: "bytes"}},
		"PieceMetadata": {{Name: "pieceIndex", Type: "uint256"}, {Name: "metadata", Type: "MetadataEntry[]"}},
		"CreateDataSet": {{Name: "clientDataSetId", Type: "uint256"}, {Name: "payee", Type: "address"}, {Name: "metadata", Type: "MetadataEntry[]"}},
		"AddPieces":     {{Name: "clientDataSetId", Type: "uint256"}, {Name: "nonce", Type: "uint256"}, {Name: "pieceData", Type: "Cid[]"}, {Name: "pieceMetadata", Type: "PieceMetadata[]"}},
	}
	return apitypes.TypedData{Types: schema, PrimaryType: primary, Domain: domain, Message: message}
}

func requireFWSSSignature(t *testing.T, cfg Config, primary string, message apitypes.TypedDataMessage, signature []byte) {
	t.Helper()
	digest, _, err := apitypes.TypedDataAndHash(fwssTypedData(cfg, primary, message))
	if err != nil {
		t.Fatal(err)
	}
	if len(signature) != 65 || (signature[64] != 27 && signature[64] != 28) {
		t.Fatalf("not a Solidity signature: %x", signature)
	}
	signature[64] -= 27
	key, err := crypto.SigToPub(digest, signature)
	if err != nil {
		t.Fatal(err)
	}
	if got := crypto.PubkeyToAddress(*key); got != cfg.Sender {
		t.Fatalf("%s authorization recovers %s, want %s", primary, got, cfg.Sender)
	}
}
