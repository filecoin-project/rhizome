package txmanager_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/proving"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/txmanager/txfixture"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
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

func savedRequest(t *testing.T, ctx context.Context, store *txmanager.Store, id string) txmanager.Request {
	t.Helper()
	var uid pgtype.UUID
	requireError(t, uid.Scan(id), nil)
	return must(store.GetRequest(ctx, uid))(t)
}

func admissionsForTest(pool *pgxpool.Pool, work *txmanager.Store) *clientservice.Store {
	return clientservice.NewStore(pool, work, storage.New(pool))
}

var deployment = clientservice.Deployment{ChainID: 314159, FWSS: "0x" + strings.Repeat("a", 40)}

func installDeployment(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fwss string) {
	t.Helper()
	requireError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return chainevidence.InstallDeployment(ctx, tx, chainevidence.Deployment{
			ChainID: deployment.ChainID, FWSS: common.HexToAddress(fwss),
			Verifier:    common.HexToAddress("0x" + strings.Repeat("d", 40)),
			FilecoinPay: common.HexToAddress("0x0000000000000000000000000000000000000003"),
		})
	}), nil)
}

func scopedUploads(t *testing.T, ctx context.Context, admissions *clientservice.Store) [2]clientservice.Upload {
	t.Helper()
	deadline := time.Now().Add(time.Hour)
	var uploads [2]clientservice.Upload
	for i, piece := range [...]struct {
		cid  string
		size uint64
	}{
		{"bafkzcibcaac542av3szurbbscwuu3zjssvfwbpsvbjf6y3tukvlgl2nf5rha6pa", 127},
		{"bafkzcibcpybwiktap34inmaex4wbs6cghlq5i2j2yd2bb2zndn5ep7ralzphkdy", 128},
	} {
		uploads[i] = must(admissions.CreateDeploymentUpload(ctx, deployment, "alice", "provider-A",
			clientservice.UploadConstraints{PieceCID: piece.cid, Size: &piece.size, MaxSize: 1024, CreationDeadline: deadline}))(t)
	}
	return uploads
}

func acceptance(uploads [2]clientservice.Upload, nonce uint64) clientservice.Acceptance {
	observed := time.Now()
	entries := make([]clientservice.AcceptanceEntry, 3)
	for i, upload := range uploads {
		piece, err := piececid.ParseText(upload.Constraints.PieceCID)
		if err != nil {
			panic(err)
		}
		entries[i] = clientservice.AcceptanceEntry{
			Entry: clientservice.Entry{UploadID: upload.ID, PieceCID: piece.Bytes},
			Source: &storage.StagedSource{
				PieceCID: piece.Bytes, ProviderID: string(upload.ProviderID), AccessMode: storage.PublicSource,
				RetrievalURL: "http://curio/public/" + upload.Constraints.PieceCID,
				ObservedAt:   observed, RetainedUntil: observed.Add(time.Hour),
			},
		}
	}
	entries[2] = entries[0]
	addNonce := uint256.FromUint64(nonce)
	clientID := uint256.FromUint64(nonce + 1000)
	createNonce := clientservice.NonceKey{ChainID: deployment.ChainID, Payer: "0x" + strings.Repeat("b", 40), Nonce: clientID}
	return clientservice.Acceptance{
		AdmissionData: clientservice.AdmissionData{
			Client:          uploads[0].Client,
			FWSS:            deployment.FWSS,
			Payee:           "0x" + strings.Repeat("e", 40),
			ClientDatasetID: clientID,
			CreateNonce:     &createNonce,
			RequiredProfile: "standard",
			AddNonce: clientservice.NonceKey{
				ChainID: deployment.ChainID,
				Payer:   "0x" + strings.Repeat("b", 40),
				Nonce:   addNonce,
			},
			Binding: []byte("authorized meaning for nonce " + addNonce.String()),
			Call: txmanager.Call{
				ChainID:  deployment.ChainID,
				Sender:   "0x" + strings.Repeat("c", 40),
				Target:   "0x" + strings.Repeat("d", 40),
				GasLimit: 100_000,
				Data:     []byte{1, 2, 3, 4},
			},
		},
		Entries:            entries,
		MinimumSourceUntil: observed.Add(30 * time.Minute),
	}
}

// Hand the reservation to the worker, then reclaim its saved attempt for receipt publication.
func issueReserved(t *testing.T, ctx context.Context, pool *pgxpool.Pool, work *txmanager.Store,
	claim txmanager.Claim, nonce uint64, signed txmanager.SignedTx) txmanager.Claim {
	t.Helper()
	requireError(t, work.Retry(ctx, claim, 0), nil)
	chain := txfixture.Issuer{Nonce: nonce, Call: &claim.Call, Reserved: true,
		Attempt: evm.Signed{Hash: common.HexToHash(signed.Hash), Raw: signed.Raw}}
	cfg := proofConfig(claim.Call)
	chain.Reconcile(t, ctx, work, cfg, nil)
	chain.RequireBroadcast(t)
	_, err := pool.Exec(ctx, `UPDATE tx_requests SET due_at = clock_timestamp() WHERE id = $1::text::uuid`, claim.ID)
	requireError(t, err, nil)
	return txfixture.ClaimIssued(t, ctx, work, cfg, claim.ID, nonce, signed)
}

type appendTarget struct {
	clientID uint256.Int
	pin      txmanager.AppendCreation
	receipt  txmanager.Receipt
}

func seedAppendTarget(t *testing.T, ctx context.Context, pool *pgxpool.Pool, admissions *clientservice.Store, work *txmanager.Store,
	uploads [2]clientservice.Upload, dataset, nonce uint64) appendTarget {
	t.Helper()
	input := acceptance(uploads, 800)
	input.Entries = input.Entries[:1]
	created := must(admissions.Accept(ctx, input))(t)
	claim := txfixture.Claim(t, ctx, work, proofConfig(input.Call), created.ID)
	must(work.AssignNonce(ctx, claim, nonce))(t)
	var requestID pgtype.UUID
	requireError(t, requestID.Scan(created.ID), nil)
	pin := txmanager.AppendCreation{RequestID: requestID,
		Block: evm.View{BlockNumber: 1, BlockHash: common.HexToHash("0x" + strings.Repeat("7", 64))}}
	hash := "0x" + strings.Repeat("8", 64)
	claim = issueReserved(t, ctx, pool, work, claim, nonce, txmanager.SignedTx{Hash: hash, Raw: []byte{1}})
	receipt := txmanager.Receipt{TxHash: hash, BlockHash: pin.Block.BlockHash.Hex(), BlockNumber: pin.Block.BlockNumber,
		Success: true, DatasetID: &dataset, PieceIDs: []uint64{0}}
	requireError(t, work.RecordReceipt(ctx, claim, receipt, time.Hour), nil)
	return appendTarget{clientID: input.ClientDatasetID, pin: pin, receipt: receipt}
}

func (target appendTarget) acceptance(uploads [2]clientservice.Upload, nonce uint64) clientservice.Acceptance {
	input := acceptance(uploads, nonce)
	input.CreateNonce, input.ClientDatasetID = nil, target.clientID
	input.DatasetID, input.AppendCreation = target.receipt.DatasetID, &target.pin
	return input
}

func TestPostgresEnqueueRetainsExactDeploymentRoute(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 1)
	pool := pools[0]
	requireError(t, postgres.Migrate(ctx, pool), nil)
	otherFWSS := "0x" + strings.Repeat("b", 40)
	installDeployment(t, ctx, pool, deployment.FWSS)
	work := txmanager.NewStore(pool)
	admissions := admissionsForTest(pool, work)
	input := acceptance(scopedUploads(t, ctx, admissions), 81)
	var orphan pgtype.UUID
	requireError(t, pool.QueryRow(ctx, `SELECT gen_random_uuid()`).Scan(&orphan), nil)
	enqueue := func(tx pgx.Tx, id, wake pgtype.UUID, call txmanager.Call, fwss string) error {
		return work.EnqueueClient(ctx, tx, id, wake, call, fwss, int32(len(input.Entries)), input.DatasetID, nil)
	}
	requireError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return enqueue(tx, orphan, orphan, input.Call, deployment.FWSS)
	}), txmanager.ErrInvalid)

	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return work.EnqueueProof(ctx, tx, orphan, orphan, input.Call, "0x"+strings.Repeat("c", 40))
	})
	requireError(t, err, txmanager.ErrInvalid)

	expiring := input
	expiring.MinimumSourceUntil = input.Entries[0].Source.RetainedUntil.Add(time.Second)
	_, err = admissions.Accept(ctx, expiring)
	requireError(t, err, storage.ErrStagedSourceUnavailable)
	accepted := must(admissions.Accept(ctx, input))(t)
	var requestID pgtype.UUID
	requireError(t, requestID.Scan(accepted.ID), nil)
	for _, invalid := range []struct {
		name            string
		requestID, wake pgtype.UUID
		chainID         int64
		fwss            string
	}{
		{"request", orphan, accepted.DatasetRef, deployment.ChainID, deployment.FWSS},
		{"wake", requestID, orphan, deployment.ChainID, deployment.FWSS},
		{"chain", requestID, accepted.DatasetRef, deployment.ChainID + 1, deployment.FWSS},
		{"deployment", requestID, accepted.DatasetRef, deployment.ChainID, otherFWSS},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			call := input.Call
			call.ChainID = invalid.chainID
			requireError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				return enqueue(tx, invalid.requestID, invalid.wake, call, invalid.fwss)
			}), txmanager.ErrInvalid)
		})
	}

	requireError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return enqueue(tx, requestID, accepted.DatasetRef, input.Call, deployment.FWSS)
	}), txmanager.ErrConflict)

	scopes := must(work.RequiredScopes(ctx))(t)
	want := []txmanager.ExecutionScope{{ChainID: deployment.ChainID, FWSS: deployment.FWSS,
		Sender: input.Call.Sender, Target: input.Call.Target}}
	if !reflect.DeepEqual(scopes, want) {
		t.Fatalf("required execution scopes = %+v; want %+v", scopes, want)
	}
}

func TestPostgresClaimFWSSSharesPayerNonceByChain(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	otherChain := deployment.ChainID + 1
	testdb.Deployments(t, ctx, pools[0], chainevidence.Deployment{
		ChainID: otherChain, FWSS: common.HexToAddress(deployment.FWSS),
		Verifier: common.HexToAddress("0x" + strings.Repeat("d", 40)),
	})
	batch := pgtype.UUID{Bytes: [16]byte{1}, Valid: true}
	admission := pgtype.UUID{Bytes: [16]byte{2}, Valid: true}
	binding := txmanager.FWSSClaim{
		ChainID: deployment.ChainID, Payer: "0x" + strings.Repeat("b", 40), Nonce: uint256.FromUint64(81),
		Role: "add",
	}
	claim := func(pool *pgxpool.Pool, owner string, id pgtype.UUID, binding txmanager.FWSSClaim) error {
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			return txmanager.ClaimFWSS(ctx, tx, owner, id, []txmanager.FWSSClaim{binding})
		})
	}
	requireError(t, claim(pools[0], "storage", batch, binding), nil)
	requireError(t, claim(pools[1], "storage", batch, binding), txmanager.ErrConflict)
	changed := binding
	changed.Nonce = uint256.FromUint64(82)
	requireError(t, claim(pools[1], "storage", batch, changed), txmanager.ErrConflict)

	changed = binding
	changed.Role = "create"
	requireError(t, claim(pools[1], txmanager.CallerClient, admission, changed), txmanager.ErrConflict)
	changed.ChainID = otherChain
	requireError(t, claim(pools[1], txmanager.CallerClient, admission, changed), nil)

	reader := txmanager.NewStore(pools[0])
	for _, want := range []struct {
		chainID int64
		owner   string
		id      pgtype.UUID
		claim   txmanager.FWSSClaim
	}{
		{deployment.ChainID, "storage", batch, binding},
		{otherChain, txmanager.CallerClient, admission, changed},
	} {
		got := must(reader.FWSSOwner(ctx, want.chainID, binding.Payer, binding.Nonce))(t)
		if got.Module != want.owner || got.ID != want.id || got.Role != want.claim.Role {
			t.Fatalf("chain %d nonce owner = %+v, want %+v", want.chainID, got, want)
		}
	}
}

func TestPostgresSignedTakeoverAndReceiptReorg(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	workOne, workTwo := txmanager.NewStore(pools[0]), txmanager.NewStore(pools[1])
	one, two := admissionsForTest(pools[0], workOne), admissionsForTest(pools[1], workTwo)
	uploads := scopedUploads(t, ctx, one)
	target := seedAppendTarget(t, ctx, pools[0], one, workOne, uploads, math.MaxUint64, 0)
	input := target.acceptance(uploads, 81)
	input.Call.GasLimit = math.MaxUint64
	a := must(one.Accept(ctx, input))(t)
	if hash := must(two.FirstHash(ctx, a.ID))(t); hash != "" {
		t.Fatalf("unpublished admission returned hash %q", hash)
	}
	cfg := proofConfig(input.Call)
	first := txfixture.Claim(t, ctx, workOne, cfg, a.ID)
	_, err := workOne.AssignNonce(ctx, first, math.MaxUint64)
	requireError(t, err, txmanager.ErrInvalid)
	const chainNonce = uint64(math.MaxUint64 - 4)
	nonce := must(workOne.AssignNonce(ctx, first, chainNonce))(t)
	if nonce != chainNonce {
		t.Fatalf("first nonce = %d, want %d", nonce, chainNonce)
	}
	if first.Call.GasLimit != input.Call.GasLimit || !bytes.Equal(first.Call.Data, input.Call.Data) {
		t.Fatalf("claim lost the executable call: %+v", first.Call)
	}
	signed := txmanager.SignedTx{Hash: "0x" + strings.Repeat("e", 64), Raw: []byte{0xfa, 0xce}}
	first = issueReserved(t, ctx, pools[0], workOne, first, nonce, signed)
	if hash := must(two.FirstHash(ctx, a.ID))(t); hash != signed.Hash {
		t.Fatalf("retained first hash = %q, want %q", hash, signed.Hash)
	}
	if replayed := must(two.Accept(ctx, input))(t); replayed.ID != a.ID || replayed.DatasetRef != a.DatasetRef || replayed.FirstHash != signed.Hash {
		t.Fatalf("signed acceptance replay lost the original identity: %+v", replayed)
	}
	status := must(two.DeploymentStatusByHash(ctx, deployment, strings.ToUpper(signed.Hash)))(t)
	if status.Hash != signed.Hash || status.Client != input.Client || status.Create ||
		!reflect.DeepEqual(status.DatasetID, input.DatasetID) || status.PieceCount != len(input.Entries) || status.Success != nil {
		t.Fatalf("unexpected pending append status: %+v", status)
	}
	byHash := must(workTwo.RequestByHash(ctx, deployment.ChainID, signed.Hash))(t)
	if byHash.ID.String() != a.ID || byHash.Outcome.Receipt != nil || !reflect.DeepEqual(byHash.Signed, &signed) {
		t.Fatalf("signed response alias not recoverable before inclusion: %+v", byHash)
	}
	_, err = pools[0].Exec(ctx, `UPDATE tx_requests SET lease_until = clock_timestamp() - interval '1 second' WHERE id = $1::text::uuid`, a.ID)
	requireError(t, err, nil)
	requireError(t, workOne.Retry(ctx, first, 0), txmanager.ErrLostClaim)
	takeover := txfixture.ClaimIssued(t, ctx, workTwo, cfg, a.ID, nonce, signed)
	if takeover.Generation <= first.Generation {
		t.Fatalf("takeover did not advance the claim generation: %+v", takeover)
	}
	requireError(t, workOne.Renew(ctx, first, time.Minute), txmanager.ErrLostClaim)

	inputB := target.acceptance(uploads, 82)
	b := must(one.Accept(ctx, inputB))(t)
	second := txfixture.Claim(t, ctx, workOne, cfg, b.ID)
	_, err = workOne.AssignNonce(ctx, second, chainNonce+1)
	requireError(t, err, txmanager.ErrSenderBusy)
	requireError(t, workOne.Retry(ctx, second, 0), nil)

	receipt := txmanager.Receipt{TxHash: signed.Hash, BlockHash: "0x" + strings.Repeat("1", 64), BlockNumber: math.MaxUint64 - 1, Success: true,
		DatasetID: new(uint64(math.MaxUint64)), PieceIDs: []uint64{math.MaxUint64 - 2, math.MaxUint64 - 1, math.MaxUint64}}
	wrongHash := receipt
	for _, hash := range []string{"", "0x" + strings.Repeat("9", 64)} {
		wrongHash.TxHash = hash
		requireError(t, workTwo.RecordReceipt(ctx, takeover, wrongHash, time.Hour), txmanager.ErrInvalid)
	}
	wrongRoute := receipt
	wrongRoute.DatasetID = new(uint64(0))
	requireError(t, workTwo.RecordReceipt(ctx, takeover, wrongRoute, time.Hour), txmanager.ErrInvalid)
	for _, invalid := range [][]uint64{{1, 2}, {1, 2, 4}, {1, 1, 2}, {math.MaxUint64 - 1, math.MaxUint64, 0}} {
		malformed := receipt
		malformed.PieceIDs = invalid
		requireError(t, workTwo.RecordReceipt(ctx, takeover, malformed, time.Hour), txmanager.ErrInvalid)
	}
	requireError(t, workTwo.RecordReceipt(ctx, takeover, receipt, time.Hour), nil)
	status = must(one.DeploymentStatusByHash(ctx, deployment, signed.Hash))(t)
	if status.Success == nil || !*status.Success || !reflect.DeepEqual(status.DatasetID, receipt.DatasetID) ||
		!reflect.DeepEqual(status.PieceIDs, receipt.PieceIDs) {
		t.Fatalf("status lost the current receipt's dataset or ordered piece IDs: %+v", status)
	}
	confirmed := savedRequest(t, ctx, workOne, a.ID)
	if !reflect.DeepEqual(confirmed.Outcome.Receipt, &receipt) {
		t.Fatalf("status lost the receipt or ordered piece IDs: %+v", confirmed)
	}
	second = txfixture.Claim(t, ctx, workOne, cfg, b.ID)
	if next := must(workOne.AssignNonce(ctx, second, chainNonce))(t); next != chainNonce+1 {
		t.Fatalf("stale chain read assigned nonce %d, want %d", next, chainNonce+1)
	}
	signedB := txmanager.SignedTx{Hash: "0x" + strings.Repeat("f", 64), Raw: []byte{0xfa, 0xcf}}
	second = issueReserved(t, ctx, pools[0], workOne, second, chainNonce+1, signedB)

	due := func(id string) {
		t.Helper()
		_, err := pools[0].Exec(ctx, `UPDATE tx_requests SET due_at = clock_timestamp() WHERE id = $1::text::uuid`, id)
		requireError(t, err, nil)
	}
	due(a.ID)
	if age := must(workTwo.OldestDue(ctx))(t); age != 0 {
		t.Fatalf("oldest unresolved work includes settled receipt rechecks: age = %s", age)
	}
	old := txfixture.Claim(t, ctx, workTwo, cfg, a.ID)
	if old.Receipt == nil || old.Receipt.BlockHash != receipt.BlockHash || old.Receipt.BlockNumber != receipt.BlockNumber {
		t.Fatalf("recheck lost the current receipt block: %+v", old)
	}
	conflicting := receipt
	conflicting.PieceIDs = []uint64{500, 501, 502}
	requireError(t, workTwo.RecordReceipt(ctx, old, conflicting, time.Hour), txmanager.ErrConflict)
	requireError(t, workTwo.ClearReceipt(ctx, old, 0), nil)
	status = must(one.DeploymentStatusByHash(ctx, deployment, signed.Hash))(t)
	if status.Success != nil || !reflect.DeepEqual(status.DatasetID, input.DatasetID) || len(status.PieceIDs) != 0 {
		t.Fatalf("status lost the append target or still includes the orphaned outcome: %+v", status)
	}
	creationID := target.pin.RequestID.String()
	creation := txfixture.Claim(t, ctx, workTwo, cfg, creationID)
	requireError(t, workTwo.RecordReceipt(ctx, creation, target.receipt, time.Hour), nil)
	old = txfixture.ClaimIssued(t, ctx, workTwo, cfg, a.ID, nonce, signed)
	if old.Receipt != nil {
		t.Fatalf("orphaned outcome lost original replay identity: %+v", old)
	}
	if replayNonce := must(workTwo.AssignNonce(ctx, old, chainNonce+1))(t); replayNonce != nonce {
		t.Fatalf("orphaned transaction was assigned nonce %d, want original %d", replayNonce, nonce)
	}
	reincluded := receipt
	reincluded.BlockHash = "0x" + strings.Repeat("2", 64)
	reincluded.BlockNumber++
	requireError(t, workTwo.RecordReceipt(ctx, old, reincluded, time.Hour), nil)
	inputC := target.acceptance(uploads, 83)
	c := must(two.Accept(ctx, inputC))(t)
	third := txfixture.Claim(t, ctx, workTwo, cfg, c.ID)
	_, err = workTwo.AssignNonce(ctx, third, chainNonce+2)
	requireError(t, err, txmanager.ErrSenderBusy)

	requireError(t, workOne.Retry(ctx, second, 0), nil)
	second = txfixture.ClaimIssued(t, ctx, workTwo, cfg, b.ID, chainNonce+1, signedB)
	reverted := txmanager.Receipt{TxHash: signedB.Hash, BlockHash: "0x" + strings.Repeat("3", 64), BlockNumber: 103}
	requireError(t, workTwo.RecordReceipt(ctx, second, reverted, time.Hour), nil)
	status = must(one.DeploymentStatusByHash(ctx, deployment, signedB.Hash))(t)
	if status.Success == nil || *status.Success || !reflect.DeepEqual(status.DatasetID, inputB.DatasetID) {
		t.Fatalf("status did not report the reverted receipt: %+v", status)
	}
	failed := savedRequest(t, ctx, workOne, b.ID).Outcome.Receipt
	if failed == nil || failed.Success || failed.BlockHash != reverted.BlockHash {
		t.Fatalf("reverted receipt was not retained: %+v", failed)
	}
	// A fork invalidates the whole provisional prefix. Revalidate the higher
	// receipt first while another owner is still reconciling the old one.
	requireError(t, workTwo.Retry(ctx, third, 0), nil)
	requireError(t, pgx.BeginFunc(ctx, pools[0], func(tx pgx.Tx) error {
		return chainevidence.AdvanceBasis(ctx, tx, cfg.ChainID)
	}), nil)
	due(creationID)
	requireError(t, workTwo.RecordReceipt(ctx, txfixture.Claim(t, ctx, workTwo, cfg, creationID), target.receipt, time.Hour), nil)
	due(a.ID)
	old = txfixture.Claim(t, ctx, workOne, cfg, a.ID)
	requireError(t, workTwo.RecordReceipt(ctx, txfixture.Claim(t, ctx, workTwo, cfg, b.ID), reverted, time.Hour), nil)
	third = txfixture.Claim(t, ctx, workTwo, cfg, c.ID)
	_, err = workTwo.AssignNonce(ctx, third, chainNonce+1)
	requireError(t, err, txmanager.ErrSenderBusy) // Lower receipt is still stale.
	requireError(t, workOne.ClearReceipt(ctx, old, 0), nil)
	_, err = workTwo.AssignNonce(ctx, third, chainNonce+1)
	requireError(t, err, txmanager.ErrSenderBusy) // Lower cleared assignment is still unresolved.
	reincluded.BlockNumber = reverted.BlockNumber - 1
	reincluded.BlockHash = common.HexToHash("0x84").Hex()
	requireError(t, workOne.RecordReceipt(ctx, txfixture.Claim(t, ctx, workOne, cfg, a.ID), reincluded, time.Hour), nil)
	if next := must(workTwo.AssignNonce(ctx, third, chainNonce+1))(t); next != chainNonce+2 {
		t.Fatalf("reverted transaction did not consume sender nonce: got %d, want %d", next, chainNonce+2)
	}
}

func TestPostgresCreateStatusUsesCurrentReceiptDataset(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	work := txmanager.NewStore(pools[0])
	admissions := admissionsForTest(pools[0], work)
	input := acceptance(scopedUploads(t, ctx, admissions), 81)
	op := must(admissions.Accept(ctx, input))(t)

	cfg := proofConfig(input.Call)
	queue := proving.NewStore(pools[1])
	_, err := queue.Claim(ctx, cfg.ChainID, time.Minute)
	requireError(t, err, proving.ErrNotFound)
	claim := txfixture.Claim(t, ctx, work, cfg, op.ID)
	must(work.AssignNonce(ctx, claim, 1))(t)
	signed := txmanager.SignedTx{Hash: "0x" + strings.Repeat("a", 64), Raw: []byte{0x01}}
	claim = issueReserved(t, ctx, pools[0], work, claim, 1, signed)
	assertStatus := func(dataset *uint64, confirmed bool) {
		t.Helper()
		status := must(admissions.DeploymentStatusByHash(ctx, deployment, signed.Hash))(t)
		if !status.Create || !reflect.DeepEqual(status.DatasetID, dataset) ||
			(confirmed && (status.Success == nil || !*status.Success)) ||
			(!confirmed && status.Success != nil) {
			t.Fatalf("create status = %+v; want dataset %v and confirmed=%t", status, dataset, confirmed)
		}
	}
	assertStatus(nil, false)

	receipt := txmanager.Receipt{TxHash: signed.Hash, BlockHash: "0x" + strings.Repeat("1", 64), BlockNumber: 100, Success: true,
		DatasetID: new(uint64(0)), PieceIDs: []uint64{1, 2, 3}}
	// A failed first wake must roll back the receipt and leave the claim usable.
	_, err = pools[0].Exec(ctx, `ALTER TABLE proof_dataset_work ADD CONSTRAINT reject_wake CHECK (due_at IS NULL)`)
	requireError(t, err, nil)
	var pgErr *pgconn.PgError
	if err := work.RecordReceipt(ctx, claim, receipt, 0); !errors.As(err, &pgErr) || pgErr.ConstraintName != "reject_wake" {
		t.Fatalf("first wake did not hit the injected constraint: %v", err)
	}
	assertStatus(nil, false)
	_, err = queue.Claim(ctx, cfg.ChainID, time.Minute)
	requireError(t, err, proving.ErrNotFound)
	_, err = pools[0].Exec(ctx, `ALTER TABLE proof_dataset_work DROP CONSTRAINT reject_wake`)
	requireError(t, err, nil)

	// The first wake's FK check must coexist with the Client dataset write lock.
	requireError(t, pgx.BeginFunc(ctx, pools[1], func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT id FROM client_datasets WHERE id = $1 FOR NO KEY UPDATE`, op.DatasetRef); err != nil {
			return err
		}
		deadline, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		return work.RecordReceipt(deadline, claim, receipt, 0)
	}), nil)
	assertStatus(receipt.DatasetID, true)
	must(queue.Claim(ctx, cfg.ChainID, time.Minute))(t)
	current := savedRequest(t, ctx, work, op.ID)
	var target *uint64
	requireError(t, pools[0].QueryRow(ctx, `SELECT expected_dataset_id FROM tx_requests WHERE id = $1`, current.ID).Scan(&target), nil)
	if target != nil || !reflect.DeepEqual(current.Outcome.Receipt, &receipt) {
		t.Fatalf("inclusion changed the accepted target or lost receipt evidence: %+v", current)
	}

	claim = txfixture.Claim(t, ctx, work, cfg, op.ID)
	requireError(t, work.ClearReceipt(ctx, claim, 0), nil)
	assertStatus(nil, false)

	claim = txfixture.Claim(t, ctx, work, cfg, op.ID)
	reincluded := receipt
	reincluded.BlockHash = "0x" + strings.Repeat("2", 64)
	reincluded.DatasetID = new(uint64(22))
	requireError(t, work.RecordReceipt(ctx, claim, reincluded, time.Hour), nil)
	assertStatus(reincluded.DatasetID, true)
}
