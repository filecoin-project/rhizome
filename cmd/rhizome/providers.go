package main

import (
	"context"
	"errors"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/platform/curio/commitment"
	"github.com/filecoin-project/rhizome/internal/platform/curio/staging"
	"github.com/filecoin-project/rhizome/internal/platform/evm/backendaudit"
	"github.com/filecoin-project/rhizome/internal/platform/signer"
	"github.com/filecoin-project/rhizome/internal/platform/signer/signerrpc"
	"github.com/filecoin-project/rhizome/internal/provider"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/storage/curio"
)

func configureProviders(ctx context.Context, cfg config, signerClient *signer.Client) (storage.Config, clientservice.Config, func(), error) {
	binding := cfg.backend.binding()
	back := storage.Config{Binding: binding}
	client := clientservice.Config{GrantTTL: 15 * time.Minute, MinimumRetention: 30 * time.Minute}
	var closers []func()
	closeAll := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}
	audit, err := backendaudit.Open(ctx, cfg.backend.RPCURL, binding.ChainID,
		common.HexToAddress(binding.FWSS), common.HexToAddress(binding.Payer), common.HexToAddress(binding.Verifier), cfg.backend.CreationDepth)
	if err != nil {
		return back, client, closeAll, diagnostic("could not open backend nonce auditor", err)
	}
	closers = append(closers, audit.Close)
	back.AuditBatch = audit.Read
	grant, err := loadGrantSigner(cfg)
	if err != nil {
		return back, client, closeAll, err
	}
	client.GrantSigner = grant
	targets := make(map[provider.ID]clientservice.UploadProvider, len(cfg.providers))
	var policy provider.Policy
	back.Assessment = &policy
	client.Assessment = &policy
	chainID := big.NewInt(binding.ChainID)
	for _, p := range cfg.providers {
		adapterConfig := commitment.Config{RPCURL: cfg.backend.RPCURL, ServiceURL: p.PDPURL, ChainID: chainID,
			FWSS: common.HexToAddress(binding.FWSS), Verifier: common.HexToAddress(binding.Verifier),
			Payer: common.HexToAddress(binding.Payer), Payee: common.HexToAddress(p.Payee), Depth: cfg.backend.CreationDepth}
		scope := signer.Scope{ChainID: adapterConfig.ChainID, FWSS: adapterConfig.FWSS,
			Verifier: adapterConfig.Verifier, Sender: adapterConfig.Payer, CurioPayee: &adapterConfig.Payee}
		if err := signerClient.CheckScope(ctx, scope); err != nil {
			return back, client, closeAll, diagnostic("backend signer scope check failed", err)
		}
		bound := signerClient.Bind(scope)
		adapter, err := commitment.Open(ctx, adapterConfig, bound)
		if err != nil {
			return back, client, closeAll, diagnostic("could not open backend adapter", err)
		}
		closers = append(closers, adapter.Close)
		id := p.storageID()
		target := clientservice.UploadProvider{
			ID: clientservice.ProviderID(id), Audience: p.Audience, MaxSize: p.MaxSize,
			ServiceURL: p.PDPURL, RetrievalURL: p.RetrievalURL, CreationURL: p.CreationURL, NativeDevnet: p.NativeDevnet,
		}
		entry := storage.Provider{ID: id, Payee: p.Payee, RetrievalURL: p.RetrievalURL}
		if target.NativeDevnet {
			if binding.ChainID != signerrpc.DevnetChainID {
				return back, client, closeAll, errors.New("native Curio requires the disposable backend chain")
			}
			native, err := curio.NewDevnetOperations(curio.NewOperations(adapter, nil, p.RetrievalURL), bound,
				p.PullURL, adapterConfig.Payer, adapterConfig.Payee, adapterConfig.FWSS)
			if err != nil {
				return back, client, closeAll, err
			}
			closers = append(closers, native.Close)
			entry.Operations, target.Refresh = native, native.Staged
		} else {
			wire, err := staging.NewClient(staging.Config{Audience: p.Audience, RefreshURL: p.RefreshURL,
				PullURL: p.PullURL, PullStatusURL: p.PullStatusURL, Timeout: 5 * time.Second, GrantTTL: time.Minute}, grant)
			if err != nil {
				return back, client, closeAll, err
			}
			entry.Operations, target.Refresh = curio.NewOperations(adapter, wire, p.RetrievalURL), wire.Refresh
		}
		targets[provider.ID(id)] = target
		policy.AddConfigured(provider.Configured{
			ID: provider.ID(id), Approved: p.Approved, Endorsed: p.Endorsed,
			AllowApprovedUpload: p.AllowApprovedUpload, HasCreationEndpoint: p.CreationURL != "",
		})
		back.Providers = append(back.Providers, entry)
	}
	client.LookupUpload = func(id provider.ID) (clientservice.UploadProvider, bool) {
		target, ok := targets[id]
		return target, ok
	}
	return back, client, closeAll, nil
}
