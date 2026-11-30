package txmanager_test

import (
	"bytes"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/filecoin-project/rhizome/internal/db"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/testdb"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
)

func must[T any](value T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func requireError(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v; want %v", got, want)
	}
}

func acceptance(upload store.Upload, nonce string) store.Acceptance {
	return store.Acceptance{
		Client:               upload.Client,
		ClientDatasetID:      "54",
		DatasetID:            "21",
		PreflightBlockHash:   "0x" + strings.Repeat("c", 64),
		PreflightBlockNumber: 98,
		AddNonce: store.NonceKey{
			ChainID: "314159",
			FWSS:    "0x" + strings.Repeat("a", 40),
			Payer:   "0x" + strings.Repeat("b", 40),
			Nonce:   nonce,
		},
		Binding: []byte("authorized meaning for nonce " + nonce),
		Entries: []store.Entry{{UploadID: upload.ID, PieceCID: "piece-a"}, {UploadID: upload.ID, PieceCID: "piece-b"}, {UploadID: upload.ID, PieceCID: "piece-a"}},
		Call: store.Call{
			ChainID:  "314159",
			Sender:   "0x" + strings.Repeat("c", 40),
			Target:   "0x" + strings.Repeat("d", 40),
			Value:    "0",
			GasLimit: 100_000,
			Data:     []byte{1, 2, 3, 4},
		},
	}
}

func TestPostgresSignedTakeoverAndReceiptReorg(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	requireError(t, db.Migrate(ctx, pools[0]), nil)
	one, two := store.New(pools[0]), store.New(pools[1])
	workOne, workTwo := txmanager.NewStore(pools[0]), txmanager.NewStore(pools[1])
	upload := must(one.CreateUpload(ctx, "alice", "provider-A", store.ProviderRoute{ServiceURL: "http://curio/pdp", RetrievalURL: "http://curio/public"}, store.UploadConstraints{}))(t)
	input := acceptance(upload, "81")
	input.Call.GasLimit = math.MaxUint64
	input.PreflightBlockNumber = math.MaxUint64 - 1
	a := must(one.Accept(ctx, input))(t)
	if hash := must(two.FirstHash(ctx, a.ID))(t); hash != "" {
		t.Fatalf("unpublished admission returned hash %q", hash)
	}
	first := must(workOne.ClaimDue(ctx, time.Minute))(t)
	_, err := workOne.ReserveNonce(ctx, first, math.MaxUint64)
	requireError(t, err, txmanager.ErrInvalid)
	const chainNonce = uint64(math.MaxUint64 - 4)
	nonce := must(workOne.ReserveNonce(ctx, first, chainNonce))(t)
	if first.ID != a.ID || nonce != chainNonce {
		t.Fatalf("unexpected first reservation: claim %q nonce %d", first.ID, nonce)
	}
	if first.Call.GasLimit != input.Call.GasLimit || !bytes.Equal(first.Call.Data, input.Call.Data) {
		t.Fatalf("claim lost the executable call: %+v", first.Call)
	}
	if got := must(two.GetAdmission(ctx, a.ID))(t); got.PreflightBlockNumber != input.PreflightBlockNumber {
		t.Fatalf("admission lost its preflight block number: %+v", got)
	}
	signed := txmanager.SignedTx{Hash: "0x" + strings.Repeat("e", 64), Raw: []byte{0xfa, 0xce}}
	requireError(t, workOne.SaveSigned(ctx, first, signed), nil)
	if hash := must(two.FirstHash(ctx, a.ID))(t); hash != signed.Hash {
		t.Fatalf("retained first hash = %q, want %q", hash, signed.Hash)
	}
	status := must(two.StatusByHash(ctx, strings.ToUpper(signed.Hash)))(t)
	if status.Hash != signed.Hash || status.Client != a.Client || status.Create ||
		status.DatasetID != a.DatasetID || status.PieceCount != len(a.Entries) || status.Success != nil {
		t.Fatalf("unexpected pending append status: %+v", status)
	}
	byHash := must(two.GetAdmission(ctx, a.ID))(t)
	if byHash.State != store.StateSigned || !reflect.DeepEqual(byHash.Signed, &signed) {
		t.Fatalf("signed response alias not recoverable before broadcast: %+v", byHash)
	}
	_, err = pools[0].Exec(ctx, `UPDATE admissions SET lease_until = clock_timestamp() - interval '1 second' WHERE id = $1::text::uuid`, a.ID)
	requireError(t, err, nil)
	requireError(t, workOne.MarkSubmitted(ctx, first, 0), txmanager.ErrLostClaim)
	takeover := must(workTwo.ClaimDue(ctx, time.Minute))(t)
	if takeover.ID != a.ID || takeover.Generation <= first.Generation || !reflect.DeepEqual(takeover.Signed, &signed) ||
		takeover.SenderNonce == nil || *takeover.SenderNonce != nonce {
		t.Fatalf("takeover lost durable assignment or bytes: %+v", takeover)
	}
	requireError(t, workOne.SaveSigned(ctx, first, signed), txmanager.ErrLostClaim)
	requireError(t, workTwo.SaveSigned(ctx, takeover, txmanager.SignedTx{Hash: signed.Hash, Raw: []byte{0xff}}), txmanager.ErrConflict)

	b := must(one.Accept(ctx, acceptance(upload, "82")))(t)
	second := must(workOne.ClaimDue(ctx, time.Minute))(t)
	if second.ID != b.ID {
		t.Fatalf("claim = %q, want independent work %q", second.ID, b.ID)
	}
	_, err = workOne.ReserveNonce(ctx, second, chainNonce+1)
	requireError(t, err, senderlane.ErrBusy)
	requireError(t, workOne.Retry(ctx, second, 0), nil)

	receipt := txmanager.Receipt{BlockHash: "0x" + strings.Repeat("1", 64), BlockNumber: math.MaxUint64 - 1, Success: true,
		DatasetID: "21", PieceIDs: []string{"500", "501", "502"}, Raw: []byte("attributed receipt")}
	wrongRoute := receipt
	wrongRoute.DatasetID = "22"
	requireError(t, workTwo.RecordReceipt(ctx, takeover, wrongRoute, time.Hour), txmanager.ErrInvalid)
	requireError(t, workTwo.RecordReceipt(ctx, takeover, receipt, time.Hour), nil)
	status = must(one.StatusByHash(ctx, signed.Hash))(t)
	if status.Success == nil || !*status.Success || status.DatasetID != receipt.DatasetID ||
		!reflect.DeepEqual(status.PieceIDs, receipt.PieceIDs) {
		t.Fatalf("status lost the current receipt's dataset or ordered piece IDs: %+v", status)
	}
	confirmed := must(one.GetAdmission(ctx, a.ID))(t)
	if confirmed.State != store.StateConfirmed || !reflect.DeepEqual(confirmed.Receipt, &receipt) {
		t.Fatalf("status lost the receipt or ordered piece IDs: %+v", confirmed)
	}
	second = must(workOne.ClaimDue(ctx, time.Minute))(t)
	if next := must(workOne.ReserveNonce(ctx, second, chainNonce))(t); second.ID != b.ID || next != chainNonce+1 {
		t.Fatalf("stale chain read reused an earlier nonce: claim %q nonce %d", second.ID, next)
	}

	_, err = pools[0].Exec(ctx, `UPDATE admissions SET due_at = clock_timestamp() - interval '1 second' WHERE id = $1::text::uuid`, a.ID)
	requireError(t, err, nil)
	if age := must(workTwo.OldestDue(ctx))(t); age != 0 {
		t.Fatalf("oldest unresolved work includes settled receipt rechecks: age = %s", age)
	}
	old := must(workTwo.ClaimDue(ctx, time.Minute))(t)
	if old.ID != a.ID || old.Receipt == nil || old.Receipt.BlockHash != receipt.BlockHash || old.Receipt.BlockNumber != receipt.BlockNumber {
		t.Fatalf("recheck lost the current receipt block: %+v", old)
	}
	conflicting := receipt
	conflicting.PieceIDs = []string{"501", "502", "503"}
	requireError(t, workTwo.RecordReceipt(ctx, old, conflicting, time.Hour), txmanager.ErrConflict)
	requireError(t, workTwo.ClearReceipt(ctx, old, 0), nil)
	status = must(one.StatusByHash(ctx, signed.Hash))(t)
	if status.Success != nil || status.DatasetID != a.DatasetID || len(status.PieceIDs) != 0 {
		t.Fatalf("status lost the append target or still includes the orphaned outcome: %+v", status)
	}
	old = must(workTwo.ClaimDue(ctx, time.Minute))(t)
	if old.ID != a.ID || old.Receipt != nil || old.State != string(store.StateSubmitted) || !reflect.DeepEqual(old.Signed, &signed) {
		t.Fatalf("orphaned outcome lost original replay identity: %+v", old)
	}
	if replayNonce := must(workTwo.ReserveNonce(ctx, old, chainNonce+1))(t); replayNonce != nonce {
		t.Fatalf("orphaned transaction was assigned nonce %d, want original %d", replayNonce, nonce)
	}
	reincluded := receipt
	reincluded.BlockHash = "0x" + strings.Repeat("2", 64)
	reincluded.BlockNumber++
	requireError(t, workTwo.RecordReceipt(ctx, old, reincluded, time.Hour), nil)
	c := must(two.Accept(ctx, acceptance(upload, "83")))(t)
	third := must(workTwo.ClaimDue(ctx, time.Minute))(t)
	if third.ID != c.ID {
		t.Fatalf("claim = %q, want third admission %q", third.ID, c.ID)
	}
	_, err = workTwo.ReserveNonce(ctx, third, chainNonce+2)
	requireError(t, err, senderlane.ErrBusy)

	signedB := txmanager.SignedTx{Hash: "0x" + strings.Repeat("f", 64), Raw: []byte{0xfa, 0xcf}}
	requireError(t, workOne.SaveSigned(ctx, second, signedB), nil)
	requireError(t, workOne.MarkSubmitted(ctx, second, 0), nil)
	second = must(workTwo.ClaimDue(ctx, time.Minute))(t)
	if second.ID != b.ID || second.State != string(store.StateSubmitted) {
		t.Fatalf("submitted transaction did not remain due for reconciliation: %+v", second)
	}
	reverted := txmanager.Receipt{BlockHash: "0x" + strings.Repeat("3", 64), BlockNumber: 103}
	requireError(t, workTwo.RecordReceipt(ctx, second, reverted, time.Hour), nil)
	status = must(one.StatusByHash(ctx, signedB.Hash))(t)
	if status.Success == nil || *status.Success || status.DatasetID != b.DatasetID {
		t.Fatalf("status did not report the reverted receipt: %+v", status)
	}
	failed := must(one.GetAdmission(ctx, b.ID))(t)
	if failed.State != store.StateReverted || failed.Receipt == nil || failed.Receipt.Success || failed.Receipt.BlockHash != reverted.BlockHash {
		t.Fatalf("reverted receipt was not retained: %+v", failed)
	}
	if next := must(workTwo.ReserveNonce(ctx, third, chainNonce+1))(t); next != chainNonce+2 {
		t.Fatalf("reverted transaction did not consume sender nonce: got %d, want %d", next, chainNonce+2)
	}
}

func TestPostgresCreateStatusUsesCurrentReceiptDataset(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 1)
	requireError(t, db.Migrate(ctx, pools[0]), nil)
	admissions := store.New(pools[0])
	work := txmanager.NewStore(pools[0])
	upload := must(admissions.CreateUpload(ctx, "alice", "provider-A", store.ProviderRoute{
		ServiceURL: "http://curio/pdp", RetrievalURL: "http://curio/public",
	}, store.UploadConstraints{}))(t)
	input := acceptance(upload, "81")
	input.DatasetID = ""
	createNonce := input.AddNonce
	createNonce.Nonce = input.ClientDatasetID
	input.CreateNonce = &createNonce
	op := must(admissions.Accept(ctx, input))(t)

	claim := must(work.ClaimDue(ctx, time.Minute))(t)
	must(work.ReserveNonce(ctx, claim, 1))(t)
	signed := txmanager.SignedTx{Hash: "0x" + strings.Repeat("a", 64), Raw: []byte{0x01}}
	requireError(t, work.SaveSigned(ctx, claim, signed), nil)
	assertStatus := func(dataset string, confirmed bool) {
		t.Helper()
		status := must(admissions.StatusByHash(ctx, signed.Hash))(t)
		if !status.Create || status.DatasetID != dataset ||
			(confirmed && (status.Success == nil || !*status.Success)) ||
			(!confirmed && status.Success != nil) {
			t.Fatalf("create status = %+v; want dataset %q and confirmed=%t", status, dataset, confirmed)
		}
	}
	assertStatus("", false)

	receipt := txmanager.Receipt{BlockHash: "0x" + strings.Repeat("1", 64), BlockNumber: 100, Success: true,
		DatasetID: "21", PieceIDs: []string{"1", "2", "3"}}
	requireError(t, work.RecordReceipt(ctx, claim, receipt, 0), nil)
	assertStatus("21", true)
	current := must(admissions.GetAdmission(ctx, op.ID))(t)
	if current.DatasetID != "" || !reflect.DeepEqual(current.Receipt, &receipt) {
		t.Fatalf("inclusion changed the accepted target or lost receipt evidence: %+v", current)
	}

	claim = must(work.ClaimDue(ctx, time.Minute))(t)
	requireError(t, work.ClearReceipt(ctx, claim, 0), nil)
	assertStatus("", false)

	claim = must(work.ClaimDue(ctx, time.Minute))(t)
	reincluded := receipt
	reincluded.BlockHash = "0x" + strings.Repeat("2", 64)
	reincluded.DatasetID = "22"
	requireError(t, work.RecordReceipt(ctx, claim, reincluded, time.Hour), nil)
	assertStatus("22", true)

	var history int
	requireError(t, pools[0].QueryRow(ctx, `SELECT count(*) FROM receipts WHERE admission_id = $1::text::uuid`, op.ID).Scan(&history), nil)
	if history != 2 {
		t.Fatalf("receipt history contains %d observations; want both inclusions", history)
	}
}
