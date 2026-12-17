package clientservice

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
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
	"github.com/filecoin-project/rhizome/internal/platform/telemetry"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func newAdmissionStores(t *testing.T) (context.Context, *Store, *Store) {
	t.Helper()
	ctx, pools := testdb.Postgres(t, 2)
	if err := postgres.Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	testdb.Deployments(t, ctx, pools[0], chainevidence.Deployment{
		ChainID: testDeployment.ChainID, FWSS: common.HexToAddress(testDeployment.FWSS),
		Verifier: common.HexToAddress("0x" + strings.Repeat("d", 40)),
	})
	wakes := txmanager.Wakes{}
	writerWork, readerWork := txmanager.NewStore(pools[0], wakes), txmanager.NewStore(pools[1], wakes)
	return ctx, NewStore(pools[0], writerWork, storage.New(pools[0])), NewStore(pools[1], readerWork, storage.New(pools[1]))
}

type admissionIssueChain struct {
	*evm.Adapter
	t       *testing.T
	request *Admission
	nonce   uint64
	signed  evm.Signed
	sent    bool
}

func (c *admissionIssueChain) SenderNonce(context.Context) (uint64, error) { return c.nonce, nil }

func (c *admissionIssueChain) CheckAppend(_ context.Context, pin evm.AppendBinding) (bool, error) {
	return pin.Creation == c.request.AppendCreation.Block && pin.DatasetID == *c.request.DatasetID, nil
}

func (c *admissionIssueChain) Sign(_ context.Context, nonce uint64, data []byte, value uint256.Int, gas uint64) (evm.Signed, error) {
	call := c.request.Call
	if nonce != c.nonce || !bytes.Equal(data, call.Data) || value != call.Value || gas != call.GasLimit {
		c.t.Fatalf("wrong call for %s: nonce=%d data=%x value=%v gas=%d", c.request.ID, nonce, data, value, gas)
	}
	return c.signed, nil
}

func (c *admissionIssueChain) Broadcast(_ context.Context, attempt evm.Signed) error {
	if attempt.Hash != c.signed.Hash || !bytes.Equal(attempt.Raw, c.signed.Raw) {
		c.t.Fatalf("broadcast a different transaction for %s: %+v", c.request.ID, attempt)
	}
	c.sent = true
	return nil
}

// Issue through the worker and reclaim the attempt for the test's receipt observer.
func issueAdmission(t *testing.T, ctx context.Context, s *Store, a Admission, nonce uint64, signed txmanager.SignedTx) txmanager.Claim {
	t.Helper()
	cfg := evm.Config{ChainID: a.Call.ChainID, FWSS: common.HexToAddress(a.FWSS),
		Sender: common.HexToAddress(a.Call.Sender), Verifier: common.HexToAddress(a.Call.Target)}
	chain := &admissionIssueChain{t: t, request: &a, nonce: nonce, signed: evm.Signed{Hash: common.HexToHash(signed.Hash), Raw: signed.Raw}}
	obs, _, err := telemetry.New(ctx, slog.Default(), false)
	requireError(t, err, nil)
	worker := txmanager.New(s.transactions, chain, cfg, obs, slog.Default(), nil)
	requireError(t, worker.ReconcileOne(ctx, ctx), nil)
	if !chain.sent {
		t.Fatalf("admission %s was not broadcast", a.ID)
	}
	// ClaimDue is not deployment-scoped, so put this request ahead of other chains.
	_, err = s.pool.Exec(ctx, `UPDATE tx_requests SET due_at = '-infinity' WHERE id = $1::text::uuid`, a.ID)
	requireError(t, err, nil)
	claim := must(s.transactions.ClaimDue(ctx, time.Minute))(t)
	if claim.ID != a.ID || claim.SenderNonce == nil || *claim.SenderNonce != nonce || !reflect.DeepEqual(claim.Signed, &signed) {
		t.Fatalf("lost issued attempt for %s: %+v", a.ID, claim)
	}
	return claim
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
	entries := make([]Entry, len(pieces))
	evidence := SourceEvidence{ForEntry: make([]int, len(pieces))}
	seen := make(map[string]int)
	for i, text := range pieces {
		index, ok := seen[text]
		if !ok {
			piece, err := piececid.ParseText(text)
			if err != nil {
				panic(err)
			}
			index = len(evidence.Sources)
			seen[text] = index
			evidence.Sources = append(evidence.Sources, storage.StagedSource{
				PieceCID: piece.Bytes, ProviderID: string(upload.ProviderID), AccessMode: storage.PublicSource,
				RetrievalURL: testRetrievalPrefix + text, ObservedAt: now, RetainedUntil: now.Add(time.Hour),
			})
		}
		entries[i] = Entry{UploadID: upload.ID, PieceCID: evidence.Sources[index].PieceCID}
		evidence.ForEntry[i] = index
	}
	return acceptanceForEntries(upload.Client, nonce, entries, evidence)
}

func acceptanceForEntries(client, nonce string, entries []Entry, evidence SourceEvidence) Acceptance {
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
			Entries: entries,
			Call: txmanager.Call{
				ChainID:  testDeployment.ChainID,
				Sender:   "0x" + strings.Repeat("c", 40),
				Target:   "0x" + strings.Repeat("d", 40),
				GasLimit: 100_000,
				Data:     []byte{1, 2, 3, 4},
			},
		},
		Evidence:           evidence,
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

func requireSameAdmission(t *testing.T, got, want Admission) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("persisted admission = %+v; want %+v", got, want)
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

func requireProtectedInterests(t *testing.T, ctx context.Context, s *Store, a Admission) {
	t.Helper()
	rows, err := s.pool.Query(ctx, `SELECT e.entry_index, e.piece_cid,
		EXISTS (SELECT 1 FROM client_protection_demand d WHERE d.admission_id = e.admission_id AND d.piece_cid = e.piece_cid)
		FROM client_entries e
		WHERE e.admission_id = $1::text::uuid ORDER BY e.entry_index`, a.ID)
	requireError(t, err, nil)
	defer rows.Close()
	for i, entry := range a.Entries {
		if !rows.Next() {
			t.Fatalf("missing interest for entry %d: %v", i, rows.Err())
		}
		var index int
		var cid []byte
		var protect bool
		requireError(t, rows.Scan(&index, &cid, &protect), nil)
		if index != i || !bytes.Equal(cid, entry.PieceCID) || !protect {
			t.Fatalf("interest for entry %d = {%d %x %t}; want protection of %x", i, index, cid, protect, entry.PieceCID)
		}
	}
	if rows.Next() {
		t.Fatal("admission acquired extra protection interests")
	}
	requireError(t, rows.Err(), nil)
}

func requireStagedSource(t *testing.T, ctx context.Context, s *Store, want storage.StagedSource) {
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
		admission Admission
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
	created := must(two.FindByNonce(ctx, *accepted.CreateNonce))(t)
	added := must(two.FindByNonce(ctx, accepted.AddNonce))(t)
	if created.ID != accepted.ID || added.ID != accepted.ID {
		t.Fatalf("add and create claims have different owners: %q and %q", added.ID, created.ID)
	}

	// Equivalent authorization transport must never replace the first exact call
	// or reuse one entry for the repeated PieceCID.
	alternative := must(two.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-B", constraints))(t)
	retry := winner.input
	retry.Call.Data = []byte{9, 8, 7, 6}
	retry.Call.GasLimit++
	retry.Entries = slices.Clone(winner.input.Entries)
	for i := range retry.Entries {
		retry.Entries[i].UploadID = alternative.ID
	}
	retry.Evidence.Sources = slices.Clone(retry.Evidence.Sources)
	for i := range retry.Evidence.Sources {
		source := &retry.Evidence.Sources[i]
		source.ProviderID = string(alternative.ProviderID)
		source.RetainedUntil = source.RetainedUntil.Add(time.Hour)
	}
	replayed := must(two.Accept(ctx, retry))(t)
	requireSameAdmission(t, replayed, accepted)
	requireAcceptanceWrites(t, ctx, two, 1, len(winner.input.Entries), 2)
	requireProtectedInterests(t, ctx, two, replayed)
	for _, source := range winner.input.Evidence.Sources {
		requireStagedSource(t, ctx, two, source)
	}
	retry.Entries[0], retry.Entries[1] = retry.Entries[1], retry.Entries[0]
	retry.Evidence.ForEntry = []int{1, 0, 0}
	_, err := two.Accept(ctx, retry)
	requireError(t, err, ErrConflict)

	// The loser of a later create nonce collision must not consume its free add nonce.
	const losingPiece = "bafkzcibcaabn4iqku7pqecmgm3z5djypffroztafkcbdtqhnguzi2jxdcmboyfy"
	collision := withCreate(acceptance(alternative, "9", losingPiece), accepted.CreateNonce.Nonce)
	_, err = two.Accept(ctx, collision)
	requireError(t, err, ErrConflict)
	_, err = two.FindByNonce(ctx, collision.AddNonce)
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
	older := input.Evidence.Sources[0]
	older.ObservedAt = older.ObservedAt.Add(-time.Minute)
	older.RetainedUntil = older.RetainedUntil.Add(time.Hour)
	input.Evidence.Sources = append(input.Evidence.Sources, older)
	input.Evidence.ForEntry[1] = 1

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
	_, err = two.FindByNonce(ctx, input.AddNonce)
	requireError(t, err, ErrNotFound)
	_, err = two.FindByNonce(ctx, *input.CreateNonce)
	requireError(t, err, ErrNotFound)

	_, err = two.pool.Exec(ctx, `ALTER TABLE tx_requests DROP CONSTRAINT test_reject_enqueue`)
	requireError(t, err, nil)
	accepted := must(two.Accept(ctx, input))(t)
	replayed := must(one.Accept(ctx, input))(t)
	requireSameAdmission(t, replayed, accepted)
	requireAcceptanceWrites(t, ctx, two, 1, 2, 2)
	requireProtectedInterests(t, ctx, two, replayed)
	want := input.Evidence.Sources[0]
	want.RetainedUntil = older.RetainedUntil
	requireStagedSource(t, ctx, two, want)
}

func TestPostgresAcceptanceRequiresParkedEvidence(t *testing.T) {
	ctx, one, two := newAdmissionStores(t)
	upload := must(one.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-A", testUploadConstraints()))(t)
	for _, invalid := range []struct {
		name   string
		change func(*Acceptance)
		want   error
	}{
		{"missing observation", func(a *Acceptance) { a.Evidence.Sources[0].ObservedAt = time.Time{} }, ErrInvalid},
		{"missing retention", func(a *Acceptance) { a.Evidence.Sources[0].RetainedUntil = time.Time{} }, ErrInvalid},
		{"wrong provider", func(a *Acceptance) { a.Evidence.Sources[0].ProviderID = "provider-B" }, ErrNotFound},
		{"wrong piece", func(a *Acceptance) { a.Evidence.ForEntry[1] = 0 }, ErrInvalid},
		{"missing source", func(a *Acceptance) { a.Evidence.Sources = a.Evidence.Sources[:1] }, ErrInvalid},
		{"missing binding", func(a *Acceptance) { a.Evidence.ForEntry = a.Evidence.ForEntry[:1] }, ErrInvalid},
		{"not a direct upload", func(a *Acceptance) { a.Evidence.Sources[0].Reference = "pull" }, ErrInvalid},
		{"malformed piece CID", func(a *Acceptance) {
			a.Entries[0].PieceCID = make([]byte, len(a.Entries[0].PieceCID))
			a.Evidence.Sources[0].PieceCID = a.Entries[0].PieceCID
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
	var admissions [len(deployments)]Admission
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
		if replayed.Payee != input.Payee {
			t.Fatalf("retained payee = %q, want %q", replayed.Payee, input.Payee)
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
		admissions[i] = op
	}
	if admissions[0].ID == admissions[1].ID {
		t.Fatal("chains sharing the payer and nonces reused an admission")
	}
	hash := "0x" + strings.Repeat("f", 64)
	claim := issueAdmission(t, ctx, writer, admissions[0], 0, txmanager.SignedTx{Hash: hash, Raw: []byte{1}})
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
	reverted := txmanager.Receipt{BlockHash: hash, BlockNumber: 9}
	requireError(t, writer.transactions.RecordReceipt(ctx, claim, reverted, time.Hour), nil)
	assertDemand(0)
	requireError(t, pgx.BeginFunc(ctx, writer.pool, func(tx pgx.Tx) error {
		return chainevidence.AdvanceBasis(ctx, tx, testDeployment.ChainID)
	}), nil)
	assertDemand(2)
	if status := must(reader.DeploymentStatusByHash(ctx, testDeployment, hash))(t); status.Success != nil {
		t.Fatalf("stale revert was reported as definitive: %+v", status)
	}
	stale := must(writer.transactions.ClaimDue(ctx, time.Minute))(t)
	if stale.ID != claim.ID || stale.Receipt == nil {
		t.Fatalf("recheck did not retain the stale revert: %+v", stale)
	}
	requireError(t, writer.transactions.RecordReceipt(ctx, stale, reverted, time.Hour), nil)
	assertDemand(0)
	if status := must(reader.DeploymentStatusByHash(ctx, testDeployment, hash))(t); status.Success == nil || *status.Success {
		t.Fatalf("revalidated revert was not reported: %+v", status)
	}
	_, err := writer.pool.Exec(ctx, `UPDATE tx_requests SET due_at = '-infinity' WHERE id = $1::text::uuid`, claim.ID)
	requireError(t, err, nil)
	recheck := must(writer.transactions.ClaimDue(ctx, time.Minute))(t)
	if recheck.ID != claim.ID {
		t.Fatalf("recheck claimed %s, expected %s", recheck.ID, claim.ID)
	}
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
