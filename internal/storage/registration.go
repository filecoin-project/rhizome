package storage

import (
	"context"
	"errors"
	"strings"

	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/filecoin-project/rhizome/internal/storage/internal/storagesql"
	"github.com/jackc/pgx/v5"
)

// DatasetRegistration carries the verified exact incarnation on the pinned backend chain.
// Branch is the reconciliation basis observed before verifying the creation on-chain.
type DatasetRegistration struct {
	ProviderID, ProviderScope string
	RegistryID                uint64
	Profile, Payer, Payee     string
	Creation                  Inclusion
	Branch                    int64
}

// RegisterDataset publishes a verified creation once; replay preserves its eligibility.
func (s *Store) RegisterDataset(ctx context.Context, r DatasetRegistration) (string, error) {
	a := r.Creation
	if r.ProviderID == "" || r.ProviderScope == "" || r.RegistryID == 0 || r.Profile != placementprofile.Standard ||
		!a.Success || !a.Finalized || a.DataSetID == 0 || a.ClientDataSetID == 0 || len(a.PieceIDs) != 0 ||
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
			ProviderID: r.ProviderID, ProviderScope: r.ProviderScope, RegistryID: r.RegistryID,
			Profile: r.Profile, Payer: strings.ToLower(r.Payer), Payee: strings.ToLower(r.Payee),
			AssignedDatasetID: a.DataSetID, ClientDatasetID: a.ClientDataSetID,
			CreationTxHash: strings.ToLower(a.TxHash), CreationBlockHash: strings.ToLower(a.BlockHash), CreationBlockNumber: a.BlockNumber,
		}
		if err := q.InsertRegistration(ctx, params); err != nil {
			return err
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
			return err
		}
		if n == 0 {
			return errors.New("backend dataset is not registered or has been lost")
		}
		if eligible {
			return nil
		}
		return wakeRegistration(ctx, q, id, false)
	})
}

// MarkDatasetLost records positive loss of the exact registration, not a
// transient provider or RPC failure. It never rewrites issued identities.
func (s *Store) MarkDatasetLost(ctx context.Context, id string) error {
	return s.begin(ctx, func(tx pgx.Tx) error {
		q := storagesql.New(tx)
		n, err := q.MarkRegistrationLost(ctx, id)
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New("backend dataset is not registered")
		}
		return wakeRegistration(ctx, q, id, true)
	})
}

func wakeRegistration(ctx context.Context, q *storagesql.Queries, id string, loss bool) error {
	if err := q.WakeRegistrationEntries(ctx, storagesql.WakeRegistrationEntriesParams{ID: id, Loss: loss}); err != nil {
		return err
	}
	return q.WakeUnissuedRegistrationBatches(ctx, id)
}

func (s *Store) EligibleDestinations(ctx context.Context, profile string, providers, scopes []string) (int, error) {
	n, err := s.q.EligibleDestinations(ctx, storagesql.EligibleDestinationsParams{Profile: profile, Providers: providers, Scopes: scopes})
	return int(n), err
}
