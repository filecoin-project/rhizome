package clientservice

import (
	"errors"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/protocol/pdphttp"

	"github.com/filecoin-project/rhizome/internal/platform/telemetry"
)

func New(cfg Config, db *Store, chain *evm.Adapter, obs *telemetry.Instruments) (http.Handler, error) {
	return NewDeployments([]RouteDeployment{{Config: cfg, Chain: chain}}, db, obs)
}

// RouteDeployment pairs one enabled client selector with its own chain adapter.
// Upload selection and backend admission evidence can be shared across them.
type RouteDeployment struct {
	Config Config
	Chain  *evm.Adapter
}

func NewDeployments(enabled []RouteDeployment, db *Store, obs *telemetry.Instruments) (http.Handler, error) {
	if db == nil {
		return nil, errors.New("client admission requires a store")
	}
	cores := make([]*service, len(enabled))
	for i, deployment := range enabled {
		cores[i] = &service{cfg: deployment.Config, db: db, chain: deployment.Chain, obs: obs}
	}
	return deploymentHandler(cores...)
}

type pinnedRoute struct {
	fwss    common.Address
	handler http.Handler
}

func deploymentHandler(cores ...*service) (http.Handler, error) {
	if len(cores) == 0 {
		return nil, errors.New("at least one client deployment is required")
	}
	mux := http.NewServeMux()
	byBase := make(map[string]map[int64]pinnedRoute)
	chains := make(map[int64]struct{}, len(cores))
	for _, core := range cores {
		cfg := core.cfg
		if cfg.Chain.ChainID <= 0 || cfg.Chain.FWSS == (common.Address{}) {
			return nil, errors.New("invalid client deployment selector")
		}
		base := strings.TrimSuffix(cfg.BasePath, "/")
		if !validBasePath(base) {
			return nil, errors.New("invalid client service base path")
		}
		chainID := cfg.Chain.ChainID
		fwss := strings.ToLower(cfg.Chain.FWSS.Hex())
		root := base + "/deployments/"
		canonical := root + strconv.FormatInt(chainID, 10) + "/" + fwss
		if _, exists := chains[chainID]; exists {
			return nil, fmt.Errorf("duplicate client chain %d", chainID)
		}
		chains[chainID] = struct{}{}
		if _, ok := byBase[base]; !ok {
			routes := make(map[int64]pinnedRoute)
			byBase[base] = routes
			mux.HandleFunc(root+"{chainID}/{fwss}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
				chain, address := r.PathValue("chainID"), r.PathValue("fwss")
				chainID, ok := parseChainSelector(chain)
				if !ok || len(address) != 42 || !strings.HasPrefix(address, "0x") || !common.IsHexAddress(address) {
					http.Error(w, "malformed deployment selector", http.StatusBadRequest)
					return
				}
				route, exists := routes[chainID]
				if !exists || common.HexToAddress(address) != route.fwss {
					http.NotFound(w, r)
					return
				}
				http.StripPrefix(root+chain+"/"+address, route.handler).ServeHTTP(w, r)
			})
		}
		core.deployment = Deployment{ChainID: chainID, FWSS: fwss}
		core.client, core.payer = cfg.Client.Hex(), cfg.Client
		byBase[base][chainID] = pinnedRoute{cfg.Chain.FWSS, pdphttp.NewHandler(canonical, &httpAdapter{core: core})}
	}
	return mux, nil
}

func parseChainSelector(s string) (int64, bool) {
	if len(s) == 0 || s[0] < '1' || s[0] > '9' {
		return 0, false
	}
	id, err := strconv.ParseInt(s, 10, 64)
	return id, err == nil
}

func validBasePath(base string) bool {
	if base == "" {
		return true
	}
	if base[0] != '/' || path.Clean(base) != base {
		return false
	}
	for i := range len(base) {
		c := base[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("/-._~", rune(c))) {
			return false
		}
	}
	return true
}
