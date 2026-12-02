package main

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strconv"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/curio/commitment"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

func runDatasetOperator(ctx context.Context, pool *pgxpool.Pool, store *storage.Store, cfg config, command string, args []string) error {
	switch command {
	case "set-backend-dataset-eligible", "mark-backend-dataset-lost":
		var id pgtype.UUID
		if len(args) == 0 || id.Scan(args[0]) != nil || !id.Valid {
			return errors.New("operator command requires the local dataset UUID returned by registration")
		}
		if command == "mark-backend-dataset-lost" {
			if len(args) != 1 {
				return errors.New("usage: rhizome mark-backend-dataset-lost LOCAL_UUID")
			}
			return store.MarkDatasetLost(ctx, id.String())
		}
		if len(args) != 2 || (args[1] != "true" && args[1] != "false") {
			return errors.New("usage: rhizome set-backend-dataset-eligible LOCAL_UUID true|false")
		}
		return store.SetDatasetEligible(ctx, id.String(), args[1] == "true")
	}
	if len(args) != 3 {
		return errors.New("usage: rhizome register-backend-dataset PROVIDER_ID VERIFIER_DATASET_ID CREATION_TX_HASH")
	}
	var selected *providerConfig
	for i := range cfg.providers {
		if cfg.providers[i].ID == args[0] {
			selected = &cfg.providers[i]
			break
		}
	}
	if selected == nil {
		return fmt.Errorf("unknown backend provider %q", args[0])
	}
	dataset, err := strconv.ParseUint(args[1], 10, 64)
	if err != nil || dataset == 0 {
		return errors.New("verifier dataset ID must be a positive uint64")
	}
	var hash common.Hash
	if err := hash.UnmarshalText([]byte(args[2])); err != nil || hash == (common.Hash{}) {
		return errors.New("creation transaction hash must be a nonzero 0x-prefixed hash")
	}
	b := cfg.backend
	var branch int64
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var err error
		branch, err = chainevidence.ShareBasis(ctx, tx, b.ChainID)
		return err
	}); err != nil {
		return err
	}
	r, err := commitment.VerifyRegistration(ctx, commitment.Config{
		RPCURL: b.RPCURL, ChainID: big.NewInt(b.ChainID), Verifier: common.HexToAddress(b.Verifier),
		FWSS: common.HexToAddress(b.FWSS), Payer: common.HexToAddress(b.Payer), Payee: common.HexToAddress(selected.Payee), Depth: b.CreationDepth,
	}, hash, dataset, selected.RegistryID)
	if err != nil {
		return diagnostic("backend dataset registration could not verify creation", err)
	}
	id, err := store.RegisterDataset(ctx, storage.DatasetRegistration{
		ProviderID: selected.ID, ProviderScope: selected.scope(cfg.grantIssuer), RegistryID: r.ProviderID,
		Profile: r.Profile, Payer: r.Payer.Hex(), Payee: r.Payee.Hex(), Branch: branch,
		Creation: storage.Inclusion{TxHash: r.TxHash.Hex(), BlockHash: r.BlockHash.Hex(), BlockNumber: r.BlockNumber,
			DataSetID: r.DataSetID, ClientDataSetID: r.ClientDataSetID, Success: r.Success, Finalized: r.Finalized},
	})
	if err != nil {
		return diagnostic("could not register backend dataset", err)
	}
	_, err = fmt.Fprintln(os.Stdout, id)
	return err
}
