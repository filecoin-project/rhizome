// Package fwsshash computes the fixed FWSS EIP-712 authorization hashes.
package fwsshash

import (
	"encoding/binary"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	metadataType      = "MetadataEntry(string key,string value)"
	cidType           = "Cid(bytes data)"
	pieceMetadataType = "PieceMetadata(uint256 pieceIndex,MetadataEntry[] metadata)"
)

var (
	domainTypeHash        = hashText("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)")
	nameHash              = hashText("FilecoinWarmStorageService")
	versionHash           = hashText("1")
	createTypeHash        = hashText("CreateDataSet(uint256 clientDataSetId,address payee,MetadataEntry[] metadata)" + metadataType)
	createTermsTypeHash   = hashText("CreateDataSetWithStorageTerms(uint256 clientDataSetId,address payee,MetadataEntry[] metadata,bytes32 storageTermsId)" + metadataType)
	addTypeHash           = hashText("AddPieces(uint256 clientDataSetId,uint256 nonce,Cid[] pieceData,PieceMetadata[] pieceMetadata)" + cidType + metadataType + pieceMetadataType)
	metadataTypeHash      = hashText(metadataType)
	pieceMetadataTypeHash = hashText(pieceMetadataType + metadataType)
	cidTypeHash           = hashText(cidType)
	emptyHash             = crypto.Keccak256Hash(nil)
)

func hashText(text string) common.Hash { return crypto.Keccak256Hash([]byte(text)) }

func uintWord(value *big.Int) (word common.Hash) {
	value.FillBytes(word[:])
	return word
}

// Domain returns the FWSS domain separator for the supplied chain and contract.
func Domain(chainID *big.Int, fwss common.Address) common.Hash {
	chain, address := uintWord(chainID), common.BytesToHash(fwss[:])
	return crypto.Keccak256Hash(domainTypeHash[:], nameHash[:], versionHash[:], chain[:], address[:])
}

// CreateDataSet hashes the authorization struct with a Metadata array hash.
func CreateDataSet(clientID *big.Int, payee common.Address, metadata common.Hash) common.Hash {
	id, payeeWord := uintWord(clientID), common.BytesToHash(payee[:])
	return crypto.Keccak256Hash(createTypeHash[:], id[:], payeeWord[:], metadata[:])
}

// CreateDataSetWithStorageTerms hashes the terms-aware authorization struct.
// An all-zero storageTermsID is still signed as part of this distinct type.
func CreateDataSetWithStorageTerms(clientID *big.Int, payee common.Address, metadata, storageTermsID common.Hash) common.Hash {
	id, payeeWord := uintWord(clientID), common.BytesToHash(payee[:])
	return crypto.Keccak256Hash(createTermsTypeHash[:], id[:], payeeWord[:], metadata[:], storageTermsID[:])
}

// AddPieces hashes the ordered CID and piece metadata arrays. The accessors let
// callers hash their own representations directly. Each metadata entry supplies
// its signed piece index independently of its position in that array.
func AddPieces(clientID, nonce *big.Int, pieceCount int, pieceData func(int) []byte, metadataCount int, pieceMetadata func(int) (uint64, common.Hash)) common.Hash {
	id, nonceWord := uintWord(clientID), uintWord(nonce)
	// Reuse scratch between the arrays. Its size is a fast path, not a limit.
	size := common.HashLength * max(pieceCount, metadataCount)
	var encoded []byte
	if size <= 64*common.HashLength {
		var scratch [64 * common.HashLength]byte
		encoded = scratch[:size]
	} else {
		encoded = make([]byte, size)
	}
	for i := range pieceCount {
		data := crypto.Keccak256Hash(pieceData(i))
		digest := crypto.Keccak256Hash(cidTypeHash[:], data[:])
		copy(encoded[common.HashLength*i:], digest[:])
	}
	pieces := crypto.Keccak256Hash(encoded[:common.HashLength*pieceCount])
	metadata := emptyHash
	if metadataCount != 0 {
		var indexWord common.Hash
		for i := range metadataCount {
			index, entries := pieceMetadata(i)
			binary.BigEndian.PutUint64(indexWord[24:], index)
			digest := crypto.Keccak256Hash(pieceMetadataTypeHash[:], indexWord[:], entries[:])
			copy(encoded[common.HashLength*i:], digest[:])
		}
		metadata = crypto.Keccak256Hash(encoded[:common.HashLength*metadataCount])
	}
	return crypto.Keccak256Hash(addTypeHash[:], id[:], nonceWord[:], pieces[:], metadata[:])
}

// Metadata hashes the ordered entries of a MetadataEntry array.
func Metadata(count int, entry func(int) (key, value string)) common.Hash {
	if count == 0 {
		return emptyHash
	}
	size := common.HashLength * count
	var encoded []byte
	if size <= 10*common.HashLength {
		var scratch [10 * common.HashLength]byte
		encoded = scratch[:size]
	} else {
		encoded = make([]byte, size)
	}
	for i := range count {
		key, value := entry(i)
		keyHash, valueHash := hashText(key), hashText(value)
		digest := crypto.Keccak256Hash(metadataTypeHash[:], keyHash[:], valueHash[:])
		copy(encoded[common.HashLength*i:], digest[:])
	}
	return crypto.Keccak256Hash(encoded)
}

// Digest combines the domain separator and struct hash into the signing digest.
func Digest(domain, structure common.Hash) common.Hash {
	return crypto.Keccak256Hash([]byte{0x19, 0x01}, domain[:], structure[:])
}
