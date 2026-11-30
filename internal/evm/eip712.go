package evm

import (
	"encoding/binary"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/filecoin-project/rhizome/internal/contractevents"
)

const (
	metadataType      = "MetadataEntry(string key,string value)"
	cidType           = "Cid(bytes data)"
	pieceMetadataType = "PieceMetadata(uint256 pieceIndex,MetadataEntry[] metadata)"
)

var (
	domainTypeHash = hashText("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)")
	nameHash       = hashText("FilecoinWarmStorageService")
	versionHash    = hashText("1")
	createTypeHash = hashText("CreateDataSet(uint256 clientDataSetId,address payee,MetadataEntry[] metadata)" + metadataType)
	addTypeHash    = hashText("AddPieces(uint256 clientDataSetId,uint256 nonce,Cid[] pieceData,PieceMetadata[] pieceMetadata)" + cidType + metadataType + pieceMetadataType)
	metadataHash   = hashText(metadataType)
	pieceMetaHash  = hashText(pieceMetadataType + metadataType)
	cidHash        = hashText(cidType)
	emptyHash      = crypto.Keccak256Hash(nil)
)

func hashText(text string) common.Hash { return crypto.Keccak256Hash([]byte(text)) }

func uintWord(value *big.Int) (word [32]byte) {
	value.FillBytes(word[:])
	return word
}

func hashDomain(chainID *big.Int, fwss common.Address) common.Hash {
	chain := uintWord(chainID)
	address := common.BytesToHash(fwss[:])
	return crypto.Keccak256Hash(domainTypeHash[:], nameHash[:], versionHash[:], chain[:], address[:])
}

func hashCreate(clientID *big.Int, payee common.Address, create createPayload) common.Hash {
	id := uintWord(clientID)
	payeeWord := common.BytesToHash(payee[:])
	metadata := hashMetadata(create.keys, create.values)
	return crypto.Keccak256Hash(createTypeHash[:], id[:], payeeWord[:], metadata[:])
}

func hashAdd(clientID *big.Int, cids []contractevents.CidsCid, add addPayload) common.Hash {
	id, nonce := uintWord(clientID), uintWord(add.nonce)
	encoded := make([]byte, 32*len(cids))
	for i, cid := range cids {
		data := crypto.Keccak256Hash(cid.Data)
		digest := crypto.Keccak256Hash(cidHash[:], data[:])
		copy(encoded[32*i:], digest[:])
	}
	pieces := crypto.Keccak256Hash(encoded)
	metadata := emptyHash
	if len(add.keys) != 0 {
		var index [32]byte
		for i := range add.keys {
			binary.BigEndian.PutUint64(index[24:], uint64(i))
			entry := hashMetadata(add.keys[i], add.values[i])
			digest := crypto.Keccak256Hash(pieceMetaHash[:], index[:], entry[:])
			copy(encoded[32*i:], digest[:])
		}
		metadata = crypto.Keccak256Hash(encoded)
	}
	return crypto.Keccak256Hash(addTypeHash[:], id[:], nonce[:], pieces[:], metadata[:])
}

func hashMetadata(keys, values []string) common.Hash {
	if len(keys) == 0 {
		return emptyHash
	}
	encoded := make([]byte, 32*len(keys))
	for i, key := range keys {
		k, v := hashText(key), hashText(values[i])
		digest := crypto.Keccak256Hash(metadataHash[:], k[:], v[:])
		copy(encoded[32*i:], digest[:])
	}
	return crypto.Keccak256Hash(encoded)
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
	digest := crypto.Keccak256Hash([]byte{0x19, 0x01}, a.domain[:], structure[:])
	key, err := crypto.SigToPub(digest[:], normalized[:])
	return err == nil && crypto.PubkeyToAddress(*key) == payer
}
