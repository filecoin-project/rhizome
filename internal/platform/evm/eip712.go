package evm

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/protocol/fwsshash"
)

func hashCreate(clientID *big.Int, payee common.Address, create createPayload) common.Hash {
	return fwsshash.CreateDataSet(clientID, payee, hashMetadata(create.keys, create.values))
}

func hashAdd(clientID *big.Int, cids []contractevents.CidsCid, add addPayload) common.Hash {
	return fwsshash.AddPieces(clientID, add.nonce,
		len(cids), func(i int) []byte { return cids[i].Data },
		len(add.keys), func(i int) (uint64, common.Hash) {
			return uint64(i), hashMetadata(add.keys[i], add.values[i])
		},
	)
}

func hashMetadata(keys, values []string) common.Hash {
	return fwsshash.Metadata(len(keys), func(i int) (string, string) { return keys[i], values[i] })
}

func (a *Adapter) verify(payer common.Address, structure common.Hash, signature []byte) bool {
	const vIndex = crypto.RecoveryIDOffset
	if len(signature) != crypto.SignatureLength {
		return false
	}
	var normalized [crypto.SignatureLength]byte
	copy(normalized[:], signature)
	if normalized[vIndex] == 27 || normalized[vIndex] == 28 {
		normalized[vIndex] -= 27
	}
	if normalized[vIndex] > 1 {
		return false
	}
	digest := fwsshash.Digest(a.domain, structure)
	key, err := crypto.SigToPub(digest[:], normalized[:])
	return err == nil && crypto.PubkeyToAddress(*key) == payer
}
