package clientservice

import (
	"bytes"
	"context"
	"errors"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/txmanager/txfixture"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

func newAdmissionStores(t *testing.T) (context.Context, *Store, *Store) {
	t.Helper()
	ctx, pools := testdb.Postgres(t, 2)
	if err := postgres.Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	testdb.Deployments(t, ctx, pools[0], chainevidence.Deployment{
		ChainID: testDeployment.ChainID, FWSS: common.HexToAddress(testDeployment.FWSS),
		Verifier: testAdmissionConfig.Verifier,
	})
	wakes := txmanager.Wakes{}
	writerWork, readerWork := txmanager.NewStore(pools[0], wakes), txmanager.NewStore(pools[1], wakes)
	return ctx, NewStore(pools[0], writerWork, storage.New(pools[0])), NewStore(pools[1], readerWork, storage.New(pools[1]))
}

// Issue through the worker and reclaim the attempt for the test's receipt observer.
func issueAdmission(t *testing.T, ctx context.Context, s *Store, id string, a AdmissionData, nonce uint64, signed txmanager.SignedTx) txmanager.Claim {
	t.Helper()
	cfg := evm.Config{ChainID: a.Call.ChainID, FWSS: common.HexToAddress(a.FWSS),
		Sender: common.HexToAddress(a.Call.Sender), Verifier: common.HexToAddress(a.Call.Target)}
	chain := txfixture.Issuer{Nonce: nonce, Call: &a.Call, Attempt: evm.Signed{Hash: common.HexToHash(signed.Hash), Raw: signed.Raw},
		Append: func(pin evm.AppendBinding) bool {
			return pin.Creation == a.AppendCreation.Block && pin.DatasetID == *a.DatasetID
		}}
	chain.Reconcile(t, ctx, s.transactions, cfg, nil)
	chain.RequireBroadcast(t)
	// Broadcast schedules a later receipt check. Make this attempt due now.
	_, err := s.pool.Exec(ctx, `UPDATE tx_requests SET due_at = '-infinity' WHERE id = $1::text::uuid`, id)
	requireError(t, err, nil)
	return txfixture.ClaimIssued(t, ctx, s.transactions, cfg, id, nonce, signed)
}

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

const (
	testPieceA          = "bafkzcibcpybwiktap34inmaex4wbs6cghlq5i2j2yd2bb2zndn5ep7ralzphkdy"
	testPieceB          = "bafkzcibcaac542av3szurbbscwuu3zjssvfwbpsvbjf6y3tukvlgl2nf5rha6pa"
	testRetrievalPrefix = "http://curio/public/"
)

var testDeployment = Deployment{ChainID: 314159, FWSS: "0x" + strings.Repeat("a", 40)}
var testAdmissionConfig = evm.Config{
	ChainID: testDeployment.ChainID, FWSS: common.HexToAddress(testDeployment.FWSS),
	Sender: common.HexToAddress("0x" + strings.Repeat("c", 40)), Verifier: common.HexToAddress("0x" + strings.Repeat("d", 40)),
}

func testUploadConstraints() UploadConstraints {
	return UploadConstraints{MaxSize: 1024, CreationDeadline: time.Now().UTC().Truncate(time.Microsecond).Add(time.Hour)}
}

func TestPostgresRepeatedPreflightCreatesDistinctUploads(t *testing.T) {
	ctx, one, two := newAdmissionStores(t)
	size := uint64(128)
	constraints := testUploadConstraints()
	constraints.Size = &size
	constraints.MaxSize = math.MaxUint64
	first := must(one.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-A", constraints))(t)
	second := must(two.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-A", constraints))(t)
	if first.ID == second.ID {
		t.Fatal("identical preflights reused an upload ID")
	}

	got := must(two.GetDeploymentUpload(ctx, testDeployment, "alice", first.ID))(t)
	if got.Constraints.MaxSize != constraints.MaxSize {
		t.Fatalf("stored upload size limit = %d, want %d", got.Constraints.MaxSize, constraints.MaxSize)
	}
	if !reflect.DeepEqual(got, first) {
		t.Fatalf("second preflight changed the first upload: got %+v, want %+v", got, first)
	}
	for _, scope := range []struct {
		client     string
		deployment Deployment
	}{
		{"bob", testDeployment},
		{"alice", Deployment{ChainID: 1, FWSS: testDeployment.FWSS}},
		{"alice", Deployment{ChainID: testDeployment.ChainID, FWSS: "0x" + strings.Repeat("e", 40)}},
	} {
		if _, err := two.GetDeploymentUpload(ctx, scope.deployment, scope.client, first.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("upload visible outside its client and deployment scope %+v: %v", scope, err)
		}
	}
	unregistered := Deployment{ChainID: testDeployment.ChainID, FWSS: "0x" + strings.Repeat("e", 40)}
	_, err := one.CreateDeploymentUpload(ctx, unregistered, "alice", "provider-A", constraints)
	requireError(t, err, ErrNotFound)
}

func acceptance(upload Upload, nonce string, pieces ...string) Acceptance {
	if len(pieces) == 0 {
		pieces = []string{testPieceA, testPieceB, testPieceA}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	entries := make([]AcceptanceEntry, len(pieces))
	seen := make(map[string]*storage.StagedSource)
	for i, text := range pieces {
		source := seen[text]
		if source == nil {
			piece, err := piececid.ParseText(text)
			if err != nil {
				panic(err)
			}
			source = &storage.StagedSource{
				PieceCID: piece.Bytes, ProviderID: string(upload.ProviderID), AccessMode: storage.PublicSource,
				RetrievalURL: testRetrievalPrefix + text, ObservedAt: now, RetainedUntil: now.Add(time.Hour),
			}
			seen[text] = source
		}
		entries[i] = AcceptanceEntry{Entry: Entry{UploadID: upload.ID, PieceCID: source.PieceCID}, Source: source}
	}
	return acceptanceForEntries(upload.Client, nonce, entries)
}

func acceptanceForEntries(client, nonce string, entries []AcceptanceEntry) Acceptance {
	word, _ := new(big.Int).SetString(nonce, 10)
	n, ok := uint256.FromBig(word)
	if !ok {
		panic("invalid test nonce")
	}
	return Acceptance{
		AdmissionData: AdmissionData{
			Client:          client,
			FWSS:            testDeployment.FWSS,
			Payee:           "0x" + strings.Repeat("e", 40),
			ClientDatasetID: uint256.FromUint64(54),
			DatasetID:       new(uint64(21)),
			RequiredProfile: placementprofile.Standard,
			AddNonce: NonceKey{
				ChainID: testDeployment.ChainID,
				Payer:   "0x" + strings.Repeat("b", 40),
				Nonce:   n,
			},
			Binding: []byte("authorized meaning for nonce " + nonce),
			Call: txmanager.Call{
				ChainID:  testDeployment.ChainID,
				Sender:   "0x" + strings.Repeat("c", 40),
				Target:   "0x" + strings.Repeat("d", 40),
				GasLimit: 100_000,
				Data:     []byte{1, 2, 3, 4},
			},
		},
		Entries:            entries,
		MinimumSourceUntil: time.Now().Add(time.Minute),
	}
}

func withCreate(a Acceptance, nonce uint256.Int) Acceptance {
	key := a.AddNonce
	key.Nonce = nonce
	a.CreateNonce = &key
	a.ClientDatasetID = nonce
	a.DatasetID, a.AppendCreation = nil, nil
	return a
}

func savedRequest(t *testing.T, ctx context.Context, s *Store, id string) txmanager.Request {
	t.Helper()
	var uid pgtype.UUID
	requireError(t, uid.Scan(id), nil)
	return must(s.transactions.GetRequest(ctx, uid))(t)
}

func savedEntries(t *testing.T, ctx context.Context, s *Store, id string) []Entry {
	t.Helper()
	rows := must(s.pool.Query(ctx, `SELECT upload_id::text, piece_cid FROM client_entries
		WHERE admission_id = $1::text::uuid ORDER BY entry_index`, id))(t)
	return must(pgx.CollectRows(rows, pgx.RowToStructByPos[Entry]))(t)
}

func requireAcceptedAdmission(t *testing.T, ctx context.Context, s *Store, accepted AcceptedAdmission, input Acceptance) {
	t.Helper()
	req := savedRequest(t, ctx, s, accepted.ID)
	if req.Signed != nil || req.Outcome.Receipt != nil || !reflect.DeepEqual(req.Call, input.Call) ||
		!sameOptional(req.AppendCreation, input.AppendCreation) {
		t.Fatalf("persisted request = %+v; want unsigned original call and creation pin", req)
	}
	entries := savedEntries(t, ctx, s, accepted.ID)
	if len(entries) != len(input.Entries) {
		t.Fatalf("persisted %d entries, want %d", len(entries), len(input.Entries))
	}
	for i, entry := range entries {
		if want := input.Entries[i].Entry; entry.UploadID != want.UploadID || !bytes.Equal(entry.PieceCID, want.PieceCID) {
			t.Fatalf("persisted entry %d = %+v; want %+v", i, entry, want)
		}
	}
}

func requireAcceptanceWrites(t *testing.T, ctx context.Context, s *Store, admissions, entries, claims int) {
	t.Helper()
	var gotAdmissions, gotEntries, gotDemand, gotClaims, gotRequests int
	err := s.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM client_admissions),
		(SELECT count(*) FROM client_entries), (SELECT count(*) FROM client_protection_demand),
		(SELECT count(*) FROM tx_fwss_nonce_claims), (SELECT count(*) FROM tx_requests)`).Scan(
		&gotAdmissions, &gotEntries, &gotDemand, &gotClaims, &gotRequests)
	requireError(t, err, nil)
	if gotAdmissions != admissions || gotEntries != entries || gotDemand != entries ||
		gotClaims != claims || gotRequests != admissions {
		t.Fatalf("admission/entry/demand/claim/request rows = %d/%d/%d/%d/%d; want %d/%d/%d/%d/%d",
			gotAdmissions, gotEntries, gotDemand, gotClaims, gotRequests, admissions, entries, entries, claims, admissions)
	}
}

func requireStagedSource(t *testing.T, ctx context.Context, s *Store, want *storage.StagedSource) {
	t.Helper()
	var retrieval string
	var observed, retained time.Time
	requireError(t, s.pool.QueryRow(ctx, `SELECT retrieval_url, observed_at, retained_until FROM storage_staged_sources
		WHERE piece_cid = $1 AND provider_id = $2 AND reference = ''`, want.PieceCID, want.ProviderID).
		Scan(&retrieval, &observed, &retained), nil)
	if retrieval != want.RetrievalURL || !observed.Equal(want.ObservedAt) || !retained.Equal(want.RetainedUntil) {
		t.Fatalf("staged observation for %q = %s [%s, %s], want %s [%s, %s]",
			want.PieceCID, retrieval, observed, retained, want.RetrievalURL, want.ObservedAt, want.RetainedUntil)
	}
}

func TestPostgresAcceptanceClaimsAreAtomic(t *testing.T) {
	ctx, one, two := newAdmissionStores(t)
	constraints := testUploadConstraints()
	upload := must(one.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-A", constraints))(t)
	maxNonce := strings.Repeat("f", 64)
	word, _ := new(big.Int).SetString(maxNonce, 16)
	max, _ := uint256.FromBig(word)
	a := withCreate(acceptance(upload, max.String()), uint256.Int{})
	b := withCreate(acceptance(upload, "0"), max)
	start := make(chan struct{})
	type result struct {
		input     Acceptance
		admission AcceptedAdmission
		err       error
	}
	results := make(chan result, 2)
	for store, input := range map[*Store]Acceptance{one: a, two: b} {
		go func() {
			<-start
			accepted, err := store.Accept(ctx, input)
			results <- result{input, accepted, err}
		}()
	}
	close(start)
	winner, loser := <-results, <-results
	if winner.err != nil {
		winner, loser = loser, winner
	}
	requireError(t, winner.err, nil)
	requireError(t, loser.err, ErrConflict)
	accepted := winner.admission
	requireAcceptanceWrites(t, ctx, two, 1, len(winner.input.Entries), 2)
	added := must(two.findByNonce(ctx, winner.input.AddNonce))(t)
	created := must(two.findByNonce(ctx, *winner.input.CreateNonce))(t)
	if added.AcceptedAdmission != accepted || created.AcceptedAdmission != accepted ||
		added.Role != "add" || created.Role != "create" {
		t.Fatalf("nonce claims lost their shared admission or distinct roles: add=%+v create=%+v", added, created)
	}

	// Equivalent authorization transport must never replace the first exact call
	// or reuse one entry for the repeated PieceCID.
	alternative := must(two.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-B", constraints))(t)
	retry := winner.input
	retry.Call.Data = []byte{9, 8, 7, 6}
	retry.Call.GasLimit++
	retry.Entries = acceptance(alternative, winner.input.AddNonce.Nonce.String()).Entries
	for _, entry := range retry.Entries[:2] { // The third occurrence shares the first source.
		entry.Source.RetainedUntil = entry.Source.RetainedUntil.Add(time.Hour)
	}
	replayed := must(two.Accept(ctx, retry))(t)
	if replayed != accepted {
		t.Fatalf("replayed admission = %+v; want %+v", replayed, accepted)
	}
	requireAcceptedAdmission(t, ctx, two, replayed, winner.input)
	requireAcceptanceWrites(t, ctx, two, 1, len(winner.input.Entries), 2)
	for _, entry := range winner.input.Entries {
		requireStagedSource(t, ctx, two, entry.Source)
	}
	retry.Call.Value = uint256.FromUint64(1)
	_, err := two.Accept(ctx, retry)
	requireError(t, err, ErrConflict)
	retry.Call.Value = winner.input.Call.Value
	retry.Call.Target = "0x" + strings.Repeat("3", 40)
	_, err = two.Accept(ctx, retry)
	requireError(t, err, ErrConflict)
	retry.Call.Target = winner.input.Call.Target
	retry.Entries[0], retry.Entries[1] = retry.Entries[1], retry.Entries[0]
	_, err = two.Accept(ctx, retry)
	requireError(t, err, ErrConflict)

	// The loser of a later create nonce collision must not consume its free add nonce.
	const losingPiece = "bafkzcibcaabn4iqku7pqecmgm3z5djypffroztafkcbdtqhnguzi2jxdcmboyfy"
	collision := withCreate(acceptance(alternative, "9", losingPiece), winner.input.CreateNonce.Nonce)
	_, err = two.Accept(ctx, collision)
	requireError(t, err, ErrConflict)
	_, err = two.findByNonce(ctx, collision.AddNonce)
	requireError(t, err, ErrNotFound)
	requireAcceptanceWrites(t, ctx, one, 1, len(winner.input.Entries), 2)
	piece := must(piececid.ParseText(losingPiece))(t)
	var losingStorageWork bool
	err = one.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM piece_work WHERE piece_cid = $1)
		OR EXISTS (SELECT 1 FROM storage_staged_sources WHERE provider_id = $2)`,
		piece.Bytes, string(alternative.ProviderID)).Scan(&losingStorageWork)
	requireError(t, err, nil)
	if losingStorageWork {
		t.Fatal("nonce conflict or replay left Storage work for the alternative source")
	}

	bob := must(two.CreateDeploymentUpload(ctx, testDeployment, "bob", "provider-A", constraints))(t)
	retry = winner.input
	retry.Client = bob.Client
	retry.Entries = slices.Clone(retry.Entries)
	for i := range retry.Entries {
		retry.Entries[i].UploadID = bob.ID
	}
	_, err = two.Accept(ctx, retry)
	requireError(t, err, ErrConflict)
	requireAcceptanceWrites(t, ctx, one, 1, len(winner.input.Entries), 2)

	otherChain := Deployment{ChainID: 1, FWSS: testDeployment.FWSS}
	verifier := common.HexToAddress("0x" + strings.Repeat("d", 40))
	testdb.Deployments(t, ctx, one.pool,
		chainevidence.Deployment{ChainID: otherChain.ChainID, FWSS: common.HexToAddress(otherChain.FWSS), Verifier: verifier})
	foreignChain := must(two.CreateDeploymentUpload(ctx, otherChain, "alice", "provider-A", constraints))(t)
	wrongSource := withCreate(acceptance(upload, "13"), uint256.FromUint64(14))
	for _, source := range []Upload{bob, foreignChain} {
		_, err := one.pool.Exec(ctx, `UPDATE client_entries SET upload_id = $1::text::uuid WHERE admission_id = $2::text::uuid`,
			source.ID, accepted.ID)
		var violation *pgconn.PgError
		if !errors.As(err, &violation) || violation.ConstraintName != "entries_upload_fk" {
			t.Fatalf("out-of-scope upload %s did not violate the entry upload FK: %v", source.ID, err)
		}
		wrongSource.Entries[1].UploadID = source.ID
		if _, err := one.Accept(ctx, wrongSource); !errors.Is(err, ErrNotFound) {
			t.Fatalf("accepted out-of-scope upload %s: %v", source.ID, err)
		}
		requireAcceptanceWrites(t, ctx, two, 1, len(winner.input.Entries), 2)
	}
	wrongSource.Entries[1].UploadID = upload.ID
	must(two.Accept(ctx, wrongSource))(t)
	requireAcceptanceWrites(t, ctx, one, 2, len(winner.input.Entries)+len(wrongSource.Entries), 4)
}

func TestPostgresEnqueueFailureRollsBackAcceptance(t *testing.T) {
	ctx, one, two := newAdmissionStores(t)
	constraints := testUploadConstraints()
	olderUpload := must(one.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-A", constraints))(t)
	newerUpload := must(one.CreateDeploymentUpload(ctx, testDeployment, "alice", olderUpload.ProviderID, constraints))(t)
	input := withCreate(acceptance(newerUpload, "21", testPieceA, testPieceA), uint256.Int{})
	input.Call.Data = []byte{0xde, 0xad, 0xbe, 0xef}
	// The older observation arrives second in entry order but guarantees longer retention.
	input.Entries[1].UploadID = olderUpload.ID
	older := *input.Entries[0].Source
	older.ObservedAt = older.ObservedAt.Add(-time.Minute)
	older.RetainedUntil = older.RetainedUntil.Add(time.Hour)
	input.Entries[1].Source = &older

	// Force the enqueue itself to fail after admission has assembled its writes.
	_, err := one.pool.Exec(ctx, `ALTER TABLE tx_requests ADD CONSTRAINT test_reject_enqueue
		CHECK (calldata <> decode('deadbeef', 'hex'))`)
	requireError(t, err, nil)
	_, err = one.Accept(ctx, input)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "test_reject_enqueue" {
		t.Fatalf("acceptance did not reach the failing enqueue: %v", err)
	}
	requireAcceptanceWrites(t, ctx, two, 0, 0, 0)
	var storageWork bool
	err = two.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM piece_work)
		OR EXISTS (SELECT 1 FROM storage_staged_sources)`).Scan(&storageWork)
	requireError(t, err, nil)
	if storageWork {
		t.Fatal("failed enqueue left Storage pieces or staged sources")
	}
	_, err = two.findByNonce(ctx, input.AddNonce)
	requireError(t, err, ErrNotFound)
	_, err = two.findByNonce(ctx, *input.CreateNonce)
	requireError(t, err, ErrNotFound)

	_, err = two.pool.Exec(ctx, `ALTER TABLE tx_requests DROP CONSTRAINT test_reject_enqueue`)
	requireError(t, err, nil)
	accepted := must(two.Accept(ctx, input))(t)
	replayed := must(one.Accept(ctx, input))(t)
	if replayed != accepted {
		t.Fatalf("replayed admission = %+v; want %+v", replayed, accepted)
	}
	requireAcceptedAdmission(t, ctx, two, replayed, input)
	requireAcceptanceWrites(t, ctx, two, 1, 2, 2)
	want := *input.Entries[0].Source
	want.RetainedUntil = older.RetainedUntil
	requireStagedSource(t, ctx, two, &want)
}

func TestPostgresAcceptanceRequiresParkedEvidence(t *testing.T) {
	ctx, one, two := newAdmissionStores(t)
	upload := must(one.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-A", testUploadConstraints()))(t)
	for _, invalid := range []struct {
		name   string
		change func(*Acceptance)
		want   error
	}{
		{"missing observation", func(a *Acceptance) { a.Entries[0].Source.ObservedAt = time.Time{} }, ErrInvalid},
		{"missing retention", func(a *Acceptance) { a.Entries[0].Source.RetainedUntil = time.Time{} }, ErrInvalid},
		{"wrong provider", func(a *Acceptance) { a.Entries[0].Source.ProviderID = "provider-B" }, ErrNotFound},
		{"wrong piece", func(a *Acceptance) { a.Entries[1].Source = a.Entries[0].Source }, ErrInvalid},
		{"missing source", func(a *Acceptance) { a.Entries[1].Source = nil }, ErrInvalid},
		{"not a direct upload", func(a *Acceptance) { a.Entries[0].Source.Reference = "pull" }, ErrInvalid},
		{"malformed piece CID", func(a *Acceptance) {
			a.Entries[0].PieceCID = make([]byte, len(a.Entries[0].PieceCID))
			a.Entries[0].Source.PieceCID = a.Entries[0].PieceCID
		}, nil},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			input := withCreate(acceptance(upload, "22", testPieceA, testPieceB), uint256.FromUint64(54))
			invalid.change(&input)
			if _, err := one.Accept(ctx, input); err == nil || invalid.want != nil && !errors.Is(err, invalid.want) {
				t.Fatalf("invalid evidence produced error %v; want rejection of %s", err, invalid.name)
			}
			requireAcceptanceWrites(t, ctx, two, 0, 0, 0)
		})
	}
}

func TestDeploymentCollisionAndSharedDemand(t *testing.T) {
	ctx, writer, reader := newAdmissionStores(t)
	otherChain := Deployment{ChainID: 314160, FWSS: testDeployment.FWSS}
	unregisteredFWSS := "0x" + strings.Repeat("e", 40)
	verifier := common.HexToAddress("0x" + strings.Repeat("d", 40))
	testdb.Deployments(t, ctx, writer.pool,
		chainevidence.Deployment{ChainID: otherChain.ChainID, FWSS: common.HexToAddress(otherChain.FWSS), Verifier: verifier})

	deployments := [...]Deployment{testDeployment, otherChain}
	var admissions [len(deployments)]AcceptedAdmission
	var firstInput AdmissionData
	for i, d := range deployments {
		u := must(writer.CreateDeploymentUpload(ctx, d, "alice", "provider-A", testUploadConstraints()))(t)
		pieces := []string{testPieceA, testPieceA}
		input := acceptance(u, "100", pieces[:2-i]...)
		input.AddNonce.ChainID, input.FWSS, input.Call.ChainID = d.ChainID, d.FWSS, d.ChainID
		input = withCreate(input, uint256.FromUint64(54))
		op := must(writer.Accept(ctx, input))(t)
		replayed := must(reader.Accept(ctx, input))(t)
		if op.ID != replayed.ID {
			t.Fatalf("replay on %+v changed admission", d)
		}
		if i == 0 {
			firstInput = input.AdmissionData
		}
		changed := input
		changed.Payee = "0x" + strings.Repeat("f", 40)
		if _, err := reader.Accept(ctx, changed); !errors.Is(err, ErrConflict) {
			t.Fatalf("replay with changed payee: got %v, want conflict", err)
		}
		changed = input
		changed.FWSS = unregisteredFWSS
		if _, err := reader.Accept(ctx, changed); !errors.Is(err, ErrConflict) {
			t.Fatalf("replay with changed FWSS address: got %v, want conflict", err)
		}
		admissions[i] = replayed
	}
	if admissions[0].ID == admissions[1].ID {
		t.Fatal("chains sharing the payer and nonces reused an admission")
	}
	hash := "0x" + strings.Repeat("f", 64)
	claim := issueAdmission(t, ctx, writer, admissions[0].ID, firstInput, 0, txmanager.SignedTx{Hash: hash, Raw: []byte{1}})
	must(reader.DeploymentStatusByHash(ctx, testDeployment, hash))(t)
	if _, err := reader.DeploymentStatusByHash(ctx, otherChain, hash); !errors.Is(err, ErrNotFound) {
		t.Fatalf("status visible through another chain: %v", err)
	}
	if _, err := reader.DeploymentStatusByHash(ctx, Deployment{ChainID: testDeployment.ChainID, FWSS: unregisteredFWSS}, hash); !errors.Is(err, ErrNotFound) {
		t.Fatalf("status visible through another FWSS address: %v", err)
	}
	assertDemand := func(firstChainEntries int) {
		t.Helper()
		var first, second, pieces int
		requireError(t, writer.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE admission_id = $1::uuid),
			count(*) FILTER (WHERE admission_id = $2::uuid),
			(SELECT count(*) FROM piece_work WHERE required_profile = 'standard')
			FROM client_protection_demand`, admissions[0].ID, admissions[1].ID).Scan(&first, &second, &pieces), nil)
		if first != firstChainEntries || second != 1 || pieces != 1 {
			t.Fatalf("demand = (%d, %d), planning keys = %d, want (%d, 1) and 1 key", first, second, pieces, firstChainEntries)
		}
	}
	assertDemand(2)
	reverted := txmanager.Receipt{TxHash: hash, BlockHash: hash, BlockNumber: 9}
	requireError(t, writer.transactions.RecordReceipt(ctx, claim, reverted, time.Hour), nil)
	assertDemand(0)
	requireError(t, pgx.BeginFunc(ctx, writer.pool, func(tx pgx.Tx) error {
		return chainevidence.AdvanceBasis(ctx, tx, testDeployment.ChainID)
	}), nil)
	assertDemand(2)
	if status := must(reader.DeploymentStatusByHash(ctx, testDeployment, hash))(t); status.Success != nil {
		t.Fatalf("stale revert was reported as definitive: %+v", status)
	}
	stale := txfixture.Claim(t, ctx, writer.transactions, testAdmissionConfig, claim.ID)
	if stale.Receipt == nil {
		t.Fatalf("recheck did not retain the stale revert: %+v", stale)
	}
	requireError(t, writer.transactions.RecordReceipt(ctx, stale, reverted, time.Hour), nil)
	assertDemand(0)
	if status := must(reader.DeploymentStatusByHash(ctx, testDeployment, hash))(t); status.Success == nil || *status.Success {
		t.Fatalf("revalidated revert was not reported: %+v", status)
	}
	_, err := writer.pool.Exec(ctx, `UPDATE tx_requests SET due_at = '-infinity' WHERE id = $1::text::uuid`, claim.ID)
	requireError(t, err, nil)
	recheck := txfixture.Claim(t, ctx, writer.transactions, testAdmissionConfig, claim.ID)
	requireError(t, writer.transactions.ClearReceipt(ctx, recheck, 0), nil)
	assertDemand(2)
	required := must(reader.RequiredDeployments(ctx))(t)
	for _, d := range deployments {
		if !slices.Contains(required, RequiredDeployment{Deployment: d, Client: "alice", Payee: "0x" + strings.Repeat("e", 40)}) {
			t.Fatalf("retained admissions omitted deployment %+v", d)
		}
	}
}

func TestRetainedUploadRequiresDeploymentAfterCreationDeadline(t *testing.T) {
	ctx, writer, _ := newAdmissionStores(t)
	constraints := testUploadConstraints()
	constraints.CreationDeadline = time.Now().Add(-time.Hour)
	must(writer.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-A", constraints))(t)
	required := must(writer.RequiredDeployments(ctx))(t)
	if !slices.Contains(required, RequiredDeployment{Deployment: testDeployment, Client: "alice"}) {
		t.Fatal("retained upload omitted after its creation deadline")
	}
}

func TestChainIDRange(t *testing.T) {
	for _, invalid := range []int64{0, -1} {
		if _, err := (Deployment{ChainID: invalid, FWSS: testDeployment.FWSS}).normalize(); err == nil {
			t.Fatalf("accepted chain ID %d", invalid)
		}
	}
	if _, err := (Deployment{ChainID: 1<<63 - 1, FWSS: testDeployment.FWSS}).normalize(); err != nil {
		t.Fatal(err)
	}
}
