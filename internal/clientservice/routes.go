package clientservice

import (
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/pdphttp"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/telemetry"
)

func New(cfg Config, db *store.Store, chain *evm.Adapter, obs *telemetry.Instruments) (http.Handler, error) {
	return NewDeployments([]Deployment{{Config: cfg, Chain: chain}}, db, obs)
}

// Deployment pairs one enabled client selector with its own chain adapter.
// Upload selection and backend admission evidence can be shared across them.
type Deployment struct {
	Config Config
	Chain  *evm.Adapter
}

func NewDeployments(enabled []Deployment, db *store.Store, obs *telemetry.Instruments) (http.Handler, error) {
	if db == nil {
		return nil, errors.New("client admission requires a store")
	}
	cores := make([]*service, len(enabled))
	for i, deployment := range enabled {
		cores[i] = &service{cfg: deployment.Config, db: db, chain: deployment.Chain, obs: obs}
	}
	return deploymentHandler(cores...)
}

type selector struct {
	chain string
	fwss  common.Address
}

func deploymentHandler(cores ...*service) (http.Handler, error) {
	if len(cores) == 0 {
		return nil, errors.New("at least one client deployment is required")
	}
	mux := http.NewServeMux()
	byBase := make(map[string]map[selector]http.Handler)
	for _, core := range cores {
		cfg := core.cfg
		if cfg.Chain.ChainID == nil || cfg.Chain.ChainID.Sign() <= 0 || cfg.Chain.ChainID.BitLen() > 256 || cfg.Chain.FWSS == (common.Address{}) {
			return nil, errors.New("invalid client deployment selector")
		}
		base := strings.TrimSuffix(cfg.BasePath, "/")
		if !validBasePath(base) {
			return nil, errors.New("invalid client service base path")
		}
		chainID := cfg.Chain.ChainID.String()
		fwss := strings.ToLower(cfg.Chain.FWSS.Hex())
		root := base + "/deployments/"
		canonical := root + chainID + "/" + fwss
		key := selector{chainID, cfg.Chain.FWSS}
		if _, ok := byBase[base]; !ok {
			routes := make(map[selector]http.Handler)
			byBase[base] = routes
			mux.HandleFunc(root+"{chainID}/{fwss}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
				chain, address := r.PathValue("chainID"), r.PathValue("fwss")
				if !validChainSelector(chain) || len(address) != 42 || !strings.HasPrefix(address, "0x") || !common.IsHexAddress(address) {
					http.Error(w, "malformed deployment selector", http.StatusBadRequest)
					return
				}
				handler := routes[selector{chain, common.HexToAddress(address)}]
				if handler == nil {
					http.NotFound(w, r)
					return
				}
				http.StripPrefix(root+chain+"/"+address, handler).ServeHTTP(w, r)
			})
		}
		if _, exists := byBase[base][key]; exists {
			return nil, fmt.Errorf("duplicate client deployment %s", canonical)
		}
		core.deployment = store.Deployment{ChainID: chainID, FWSS: fwss}
		core.client, core.payer = cfg.Client.Hex(), cfg.Client
		byBase[base][key] = pdphttp.NewHandler(canonical, &httpAdapter{core: core})
	}
	return mux, nil
}

const maxChainID = "115792089237316195423570985008687907853269984665640564039457584007913129639935"

func validChainSelector(s string) bool {
	if len(s) == 0 || s[0] == '0' || len(s) > len(maxChainID) || (len(s) == len(maxChainID) && s > maxChainID) {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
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
