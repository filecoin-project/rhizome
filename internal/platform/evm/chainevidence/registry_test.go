package chainevidence_test

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/jackc/pgx/v5"
)

func TestPostgresNetworkBindingCannotBeRetargeted(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	first := chainevidence.Deployment{ChainID: "42", Genesis: common.HexToHash("0x1234"),
		Verifier: common.HexToAddress("0x12"), FilecoinPay: common.HexToAddress("0x34"), FWSS: common.HexToAddress("0x56")}
	second := first
	second.FWSS = common.HexToAddress("0x78")
	if err := postgres.Install(ctx, pools[0], func(ctx context.Context, tx pgx.Tx) error {
		if err := chainevidence.InstallDeployment(ctx, tx, first); err != nil {
			return err
		}
		return chainevidence.InstallDeployment(ctx, tx, second)
	}); err != nil {
		t.Fatal(err)
	}
	for _, d := range []chainevidence.Deployment{first, second} {
		if err := chainevidence.VerifyDeployment(ctx, pools[1], d); err != nil {
			t.Fatal(err)
		}
	}
	rebound := first
	rebound.Genesis = common.HexToHash("0xabcd")
	if err := pgx.BeginFunc(ctx, pools[1], func(tx pgx.Tx) error {
		return chainevidence.InstallDeployment(ctx, tx, rebound)
	}); err == nil {
		t.Fatal("allowed a different network to reuse the registered chain ID")
	}
	if err := chainevidence.VerifyDeployment(ctx, pools[1], first); err != nil {
		t.Fatal(err)
	}
}
