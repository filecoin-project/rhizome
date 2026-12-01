package main

import (
	"context"
	"errors"
	"math/big"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/backend"
	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/providerio"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/store"
)

func configureProviders(ctx context.Context, cfg config) (storage.Config, clientservice.Config, func(), error) {
	binding := cfg.backend.binding()
	back := storage.Config{Binding: binding, ClaimFWSS: claimBackendNonce(binding)}
	eligible := 0
	client := clientservice.Config{Chain: cfg.chain, Client: cfg.client, GrantTTL: 15 * time.Minute, MinimumRetention: 30 * time.Minute}
	var closers []func()
	closeAll := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}
	grant, err := loadGrantSigner()
	if err != nil {
		return back, client, closeAll, err
	}
	client.GrantSigner = grant
	type uploadTarget struct {
		wire           *providerio.Client
		pdp, retrieval string
	}
	targets := make(map[store.ProviderID]uploadTarget, len(cfg.providers))
	var endorsed, exceptions []clientservice.UploadProvider
	chainID, _ := new(big.Int).SetString(binding.ChainID, 10)
	for _, p := range cfg.providers {
		wire, err := providerio.NewClient(providerio.Config{Audience: p.Audience, RefreshURL: p.RefreshURL,
			PullURL: p.PullURL, PullStatusURL: p.PullStatusURL, Timeout: 5 * time.Second, GrantTTL: time.Minute}, grant)
		if err != nil {
			return back, client, closeAll, err
		}
		targets[store.ProviderID(p.ID)] = uploadTarget{wire, p.PDPURL, p.RetrievalURL}
		signer, err := evm.DialSigner(ctx, p.SignerURL)
		if err != nil {
			return back, client, closeAll, diagnostic("could not dial backend signer", err)
		}
		closers = append(closers, signer.Close)
		adapterConfig := backend.Config{RPCURL: cfg.backend.RPCURL, ServiceURL: p.PDPURL, ChainID: chainID,
			FWSS: common.HexToAddress(binding.FWSS), Verifier: common.HexToAddress(binding.Verifier),
			Payer: common.HexToAddress(binding.Payer), Payee: common.HexToAddress(p.Payee), Depth: cfg.backend.CreationDepth}
		if err := signer.CheckScope(ctx, evm.Config{ChainID: adapterConfig.ChainID, FWSS: adapterConfig.FWSS,
			Verifier: adapterConfig.Verifier, Sender: adapterConfig.Payer}, adapterConfig.Payee); err != nil {
			return back, client, closeAll, diagnostic("backend signer scope check failed", err)
		}
		adapter, err := backend.Open(ctx, adapterConfig, signer)
		if err != nil {
			return back, client, closeAll, diagnostic("could not open backend adapter", err)
		}
		closers = append(closers, adapter.Close)
		back.Providers = append(back.Providers, storage.Provider{ID: p.ID, Scope: p.scope(),
			Ineligible: !p.eligible(), RetrievalURL: p.RetrievalURL,
			Operations: providerOperations{commit: adapter, staging: wire, retrieval: p.RetrievalURL}})
		if p.eligible() {
			eligible++
		}
		if p.uploadEligible() {
			upload := clientservice.UploadProvider{ID: store.ProviderID(p.ID), CreationURL: p.CreationURL, Audience: p.Audience, MaxSize: p.MaxSize,
				Route: store.ProviderRoute{ServiceURL: p.PDPURL, RetrievalURL: p.RetrievalURL}}
			if p.Endorsed {
				endorsed = append(endorsed, upload)
			} else {
				exceptions = append(exceptions, upload)
			}
		}
	}
	var sequence atomic.Uint64
	client.SelectUpload = func(context.Context) (clientservice.UploadProvider, error) {
		candidates := endorsed
		if len(candidates) == 0 {
			candidates = exceptions
		}
		if len(candidates) == 0 {
			return clientservice.UploadProvider{}, errors.New("no configured Upload SP")
		}
		return candidates[(sequence.Add(1)-1)%uint64(len(candidates))], nil
	}
	client.Refresh = func(ctx context.Context, provider store.ProviderID, route store.ProviderRoute, request providerio.RefreshRequest) (providerio.RefreshResult, error) {
		target, ok := targets[provider]
		if !ok || target.pdp != route.ServiceURL || target.retrieval != route.RetrievalURL {
			return providerio.RefreshResult{}, errors.New("retained upload does not match the configured parking provider")
		}
		return target.wire.Refresh(ctx, request)
	}
	client.BackendEvidence = func() clientservice.BackendEvidence {
		if eligible < 3 {
			return clientservice.BackendEvidence{Capacity: clientservice.KnownShortfall}
		}
		// The configured set is an upper bound; it does not establish health,
		// funding, or currently usable capacity.
		return clientservice.BackendEvidence{}
	}
	return back, client, closeAll, nil
}
