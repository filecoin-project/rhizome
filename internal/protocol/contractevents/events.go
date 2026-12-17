// Package contractevents provides pinned PDP and FWSS contract bindings.
package contractevents

import (
	"fmt"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind/v2"
	"github.com/ethereum/go-ethereum/core/types"
)

// contracts.json is refreshed by dev/gen-contract-abi.sh from the published
// filecoin-services ABIs at the deployment revision in dev/fwss.rev.
//
//go:generate go run github.com/ethereum/go-ethereum/cmd/abigen@v1.17.11 --v2 --combined-json contracts.json --pkg contractevents --out events_gen.go

var (
	PDP      = NewPDPVerifier()
	FWSS     = NewWarmStorage()
	FWSSView = NewStateView()
	PDPABI   = mustABI(&PDPVerifierMetaData)
	FWSSABI  = mustABI(&WarmStorageMetaData)

	PDPDataSetCreated    = newEvent(PDPABI.Events, PDPVerifierDataSetCreatedEventName, PDP.UnpackDataSetCreatedEvent)
	PDPPiecesAddedV2     = newEvent(PDPABI.Events, PDPVerifierPiecesAddedV2EventName, PDP.UnpackPiecesAddedV2Event)
	PDPNextProvingPeriod = newEvent(PDPABI.Events, PDPVerifierNextProvingPeriodEventName, PDP.UnpackNextProvingPeriodEvent)
	PDPPossessionProven  = newEvent(PDPABI.Events, PDPVerifierPossessionProvenEventName, PDP.UnpackPossessionProvenEvent)
	PDPProofFeePaid      = newEvent(PDPABI.Events, PDPVerifierProofFeePaidEventName, PDP.UnpackProofFeePaidEvent)
	FWSSDataSetCreated   = newEvent(FWSSABI.Events, WarmStorageDataSetCreatedEventName, FWSS.UnpackDataSetCreatedEvent)
	FWSSPieceAdded       = newEvent(FWSSABI.Events, WarmStoragePieceAddedEventName, FWSS.UnpackPieceAddedEvent)
	FWSSFaultRecord      = newEvent(FWSSABI.Events, WarmStorageFaultRecordEventName, FWSS.UnpackFaultRecordEvent)
)

type event[T any] struct {
	abi.Event
	hasData bool
	unpack  func(*types.Log) (*T, error)
}

func (e event[T]) Decode(log *types.Log) (*T, error) {
	// abigen skips non-indexed fields when data is empty. Reject missing
	// required data (and unexpected data on events with only indexed fields).
	if e.hasData != (len(log.Data) != 0) {
		return nil, fmt.Errorf("unexpected data length for %s event: %d", e.Name, len(log.Data))
	}
	return e.unpack(log)
}

func newEvent[T any](events map[string]abi.Event, name string, unpack func(*types.Log) (*T, error)) event[T] {
	schema := events[name]
	return event[T]{schema, len(schema.Inputs.NonIndexed()) != 0, unpack}
}

func mustABI(meta *bind.MetaData) *abi.ABI {
	parsed, err := meta.ParseABI()
	if err != nil {
		panic(err)
	}
	return parsed
}
