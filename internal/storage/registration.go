package storage

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/filecoin-project/rhizome/internal/storage/internal/storagesql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// DatasetRegistration carries the verified exact incarnation on the pinned backend chain.
// Branch is the reconciliation basis observed before verifying the creation on-chain.
type DatasetRegistration struct {
	ProviderID            string
	Profile, Payer, Payee string
	Creation              Inclusion
	Branch                int64
}

// ErrWritableDatasetConflict means another dataset already accepts additions for the SP and profile.
var ErrWritableDatasetConflict = errors.New("the provider already has a writable backend dataset for this placement profile; disable it with set-backend-dataset-eligible LOCAL_UUID false before retrying")

func registrationWriteError(err error) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok &&
		pgErr.Code == "23505" && pgErr.ConstraintName == "storage_writable_dataset" {
		return ErrWritableDatasetConflict
	}
	return err
}

// RegisterDataset publishes a verified creation once; replay preserves its eligibility.
func (s *Store) RegisterDataset(ctx context.Context, r DatasetRegistration) (string, error) {
	a := r.Creation
	if r.ProviderID == "" || r.Profile != placementprofile.Standard ||
		!a.Success || !a.Finalized || a.DataSetID == 0 ||
		!validHash(a.TxHash) || !validHash(a.BlockHash) {
		return "", errors.New("registration requires a verified standard backend dataset creation")
	}
	var id string
	err := s.begin(ctx, func(tx pgx.Tx) error {
		q := storagesql.New(tx)
		pin, err := q.VerifyBinding(ctx)
		if err != nil {
			return err
		}
		if !strings.EqualFold(pin.Payer, r.Payer) {
			return errors.New("registration does not match the pinned backend payer")
		}
		branch, err := chainevidence.ShareBasis(ctx, tx, pin.ChainID)
		if err != nil {
			return err
		}
		if branch != r.Branch {
			return errors.New("backend branch changed; verify registration again")
		}
		params := storagesql.InsertRegistrationParams{
			ProviderID: r.ProviderID,
			Profile:    r.Profile, Payee: strings.ToLower(r.Payee),
			AssignedDatasetID: a.DataSetID, ClientDatasetID: a.ClientDataSetID,
			CreationTxHash: strings.ToLower(a.TxHash), CreationBlockHash: strings.ToLower(a.BlockHash), CreationBlockNumber: a.BlockNumber,
		}
		if err := q.InsertRegistration(ctx, params); err != nil {
			return registrationWriteError(err)
		}
		id, err = q.RegistrationID(ctx, storagesql.RegistrationIDParams(params))
		if errors.Is(err, pgx.ErrNoRows) {
			return errors.New("dataset already registered with a different provider binding")
		}
		return err
	})
	return id, err
}

func (s *Store) SetDatasetEligible(ctx context.Context, id string, eligible bool) error {
	return s.begin(ctx, func(tx pgx.Tx) error {
		q := storagesql.New(tx)
		n, err := q.SetRegistrationEligibility(ctx, storagesql.SetRegistrationEligibilityParams{ID: id, Eligible: eligible})
		if err != nil {
			return registrationWriteError(err)
		}
		if n == 0 {
			return errors.New("backend dataset is not registered or has been lost")
		}
		if eligible {
			return nil
		}
		return q.AbandonUnissuedRegistrationBatches(ctx, id)
	})
}

// MarkDatasetLost records positive loss of the exact registration, not a
// transient provider or RPC failure. It never rewrites issued identities.
func (s *Store) MarkDatasetLost(ctx context.Context, id string) error {
	return s.beginDatasetLoss(ctx, func(tx pgx.Tx) error {
		q := storagesql.New(tx)
		batches, err := lockLossBatches(ctx, q, id, "")
		if err != nil {
			return err
		}
		return markDatasetLost(ctx, q, id, batches)
	})
}

var errLossBatchAdded = errors.New("another batch froze during dataset loss publication")

// A concurrent freeze can add planning keys before we lock the registration.
// Retry only the local publication, including its audit and ownership checks.
func (s *Store) beginDatasetLoss(ctx context.Context, publish func(pgx.Tx) error) error {
	for ctx.Err() == nil {
		err := s.begin(ctx, publish)
		if !errors.Is(err, errLossBatchAdded) {
			return err
		}
	}
	return ctx.Err()
}

func lockLossBatches(ctx context.Context, q *storagesql.Queries, id, reporter string) ([]string, error) {
	params := storagesql.LockLossProtectionParams{DatasetID: id, Reporter: reporter}
	protected, err := q.LockLossProtection(ctx, params)
	if err != nil {
		return nil, err
	}
	if _, err := q.LockRegistration(ctx, id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errors.New("backend dataset is not registered")
		}
		return nil, err
	}
	batches, err := q.LockLossBatches(ctx, storagesql.LockLossBatchesParams(params))
	if err != nil {
		return nil, err
	}
	if reporter != "" && !slices.Contains(batches, reporter) {
		return nil, errLostClaim
	}
	// Both queries order by batch UUID. Issue or retirement can remove a
	// batch while we wait; only an addition requires new planning locks.
	for _, batch := range batches {
		i := slices.Index(protected, batch)
		if i < 0 {
			return nil, errLossBatchAdded
		}
		protected = protected[i+1:]
	}
	return batches, nil
}

func markDatasetLost(ctx context.Context, q *storagesql.Queries, id string, batches []string) error {
	if err := q.MarkRegistrationLost(ctx, id); err != nil {
		return err
	}
	if err := q.LockLossIO(ctx, batches); err != nil {
		return err
	}
	return q.AbandonUnissuedRegistrationBatches(ctx, id)
}

// HasEnoughEligibleDestinations reports whether distinct configured providers
// have enough compatible registrations for the protection target. It does not
// assess health, funding, or possession.
func (w *Worker) HasEnoughEligibleDestinations(ctx context.Context, profile string) (bool, error) {
	eligible := w.bindings.eligible
	if len(eligible.providers) < protectionTarget {
		return false, nil
	}
	n, err := w.store.q.EligibleDestinations(ctx, storagesql.EligibleDestinationsParams{
		Profile: profile, Providers: eligible.providers, Payees: eligible.payees,
	})
	if err != nil {
		return false, err
	}
	return n >= protectionTarget, nil
}
