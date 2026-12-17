// Code generated via abigen V2 - DO NOT EDIT.
// This file is a generated binding and any manual changes will be lost.

package contractevents

import (
	"bytes"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// Reference imports to suppress errors if they are not otherwise used.
var (
	_ = bytes.Equal
	_ = errors.New
	_ = big.NewInt
	_ = common.Big1
	_ = types.BloomLookup
	_ = abi.ConvertType
)

// CidsCid is an auto generated low-level Go binding around an user-defined struct.
type CidsCid struct {
	Data []byte
}

// CidsPackedCid is an auto generated low-level Go binding around an user-defined struct.
type CidsPackedCid struct {
	Header [32]byte
	Root   [32]byte
}

// DataSetInfoView is an auto generated low-level Go binding around an user-defined struct.
type DataSetInfoView struct {
	PdpRailId               *big.Int
	CacheMissRailId         *big.Int
	CdnRailId               *big.Int
	Payer                   common.Address
	Payee                   common.Address
	ServiceProvider         common.Address
	CommissionBps           *big.Int
	ClientDataSetId         *big.Int
	PdpEndEpoch             *big.Int
	ProviderId              *big.Int
	PendingOneTimePayments  *big.Int
	LifecycleReserveBalance *big.Int
	DataSetId               *big.Int
}

// IPDPTypesPieceIdAndOffset is an auto generated low-level Go binding around an user-defined struct.
type IPDPTypesPieceIdAndOffset struct {
	PieceId *big.Int
	Offset  *big.Int
}

// IPDPTypesProof is an auto generated low-level Go binding around an user-defined struct.
type IPDPTypesProof struct {
	Leaf  [32]byte
	Proof [][32]byte
}

// PDPVerifierMetaData contains all meta data concerning the PDPVerifier contract.
var PDPVerifierMetaData = bind.MetaData{
	ABI: "[{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"},{\"indexed\":true,\"internalType\":\"address\",\"name\":\"storageProvider\",\"type\":\"address\"}],\"name\":\"DataSetCreated\",\"type\":\"event\"},{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"},{\"indexed\":false,\"internalType\":\"uint256\",\"name\":\"challengeEpoch\",\"type\":\"uint256\"},{\"indexed\":false,\"internalType\":\"uint256\",\"name\":\"leafCount\",\"type\":\"uint256\"}],\"name\":\"NextProvingPeriod\",\"type\":\"event\"},{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"},{\"indexed\":false,\"internalType\":\"uint256\",\"name\":\"firstPieceId\",\"type\":\"uint256\"},{\"components\":[{\"internalType\":\"bytes32\",\"name\":\"header\",\"type\":\"bytes32\"},{\"internalType\":\"bytes32\",\"name\":\"root\",\"type\":\"bytes32\"}],\"indexed\":false,\"internalType\":\"structCids.PackedCid[]\",\"name\":\"pieceCids\",\"type\":\"tuple[]\"}],\"name\":\"PiecesAddedV2\",\"type\":\"event\"},{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"},{\"components\":[{\"internalType\":\"uint256\",\"name\":\"pieceId\",\"type\":\"uint256\"},{\"internalType\":\"uint256\",\"name\":\"offset\",\"type\":\"uint256\"}],\"indexed\":false,\"internalType\":\"structIPDPTypes.PieceIdAndOffset[]\",\"name\":\"challenges\",\"type\":\"tuple[]\"}],\"name\":\"PossessionProven\",\"type\":\"event\"},{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"},{\"indexed\":false,\"internalType\":\"uint256\",\"name\":\"fee\",\"type\":\"uint256\"}],\"name\":\"ProofFeePaid\",\"type\":\"event\"},{\"inputs\":[],\"name\":\"FIL_CLEANUP_DEPOSIT\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"pure\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"},{\"internalType\":\"address\",\"name\":\"listenerAddr\",\"type\":\"address\"},{\"components\":[{\"internalType\":\"bytes\",\"name\":\"data\",\"type\":\"bytes\"}],\"internalType\":\"structCids.Cid[]\",\"name\":\"pieceData\",\"type\":\"tuple[]\"},{\"internalType\":\"bytes\",\"name\":\"extraData\",\"type\":\"bytes\"}],\"name\":\"addPieces\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"payable\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"}],\"name\":\"calculateProofFee\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"address\",\"name\":\"listenerAddr\",\"type\":\"address\"},{\"internalType\":\"bytes\",\"name\":\"extraData\",\"type\":\"bytes\"}],\"name\":\"createDataSet\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"payable\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"}],\"name\":\"dataSetLive\",\"outputs\":[{\"internalType\":\"bool\",\"name\":\"\",\"type\":\"bool\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"},{\"internalType\":\"uint256[]\",\"name\":\"leafIndexs\",\"type\":\"uint256[]\"}],\"name\":\"findPieceIds\",\"outputs\":[{\"components\":[{\"internalType\":\"uint256\",\"name\":\"pieceId\",\"type\":\"uint256\"},{\"internalType\":\"uint256\",\"name\":\"offset\",\"type\":\"uint256\"}],\"internalType\":\"structIPDPTypes.PieceIdAndOffset[]\",\"name\":\"\",\"type\":\"tuple[]\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[],\"name\":\"getChallengeFinality\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"}],\"name\":\"getChallengeRange\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"}],\"name\":\"getDataSetLeafCount\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"}],\"name\":\"getDataSetListener\",\"outputs\":[{\"internalType\":\"address\",\"name\":\"\",\"type\":\"address\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"}],\"name\":\"getDataSetStorageProvider\",\"outputs\":[{\"internalType\":\"address\",\"name\":\"\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"\",\"type\":\"address\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"}],\"name\":\"getNextChallengeEpoch\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"},{\"internalType\":\"uint256\",\"name\":\"pieceId\",\"type\":\"uint256\"}],\"name\":\"getPieceCid\",\"outputs\":[{\"components\":[{\"internalType\":\"bytes\",\"name\":\"data\",\"type\":\"bytes\"}],\"internalType\":\"structCids.Cid\",\"name\":\"\",\"type\":\"tuple\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"epoch\",\"type\":\"uint256\"}],\"name\":\"getRandomness\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"}],\"name\":\"getScheduledRemovals\",\"outputs\":[{\"internalType\":\"uint256[]\",\"name\":\"\",\"type\":\"uint256[]\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"},{\"internalType\":\"uint256\",\"name\":\"challengeEpoch\",\"type\":\"uint256\"},{\"internalType\":\"bytes\",\"name\":\"extraData\",\"type\":\"bytes\"}],\"name\":\"nextProvingPeriod\",\"outputs\":[],\"stateMutability\":\"nonpayable\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"},{\"components\":[{\"internalType\":\"bytes32\",\"name\":\"leaf\",\"type\":\"bytes32\"},{\"internalType\":\"bytes32[]\",\"name\":\"proof\",\"type\":\"bytes32[]\"}],\"internalType\":\"structIPDPTypes.Proof[]\",\"name\":\"proofs\",\"type\":\"tuple[]\"}],\"name\":\"provePossession\",\"outputs\":[],\"stateMutability\":\"payable\",\"type\":\"function\"},{\"inputs\":[],\"name\":\"DataSetNotLive\",\"type\":\"error\"}]",
	ID:  "980621e5ad57a96a3de5db55d4d274b512",
}

// PDPVerifier is an auto generated Go binding around an Ethereum contract.
type PDPVerifier struct {
	abi abi.ABI
}

// GetABI returns the ABI associated with this contract binding.
func (c *PDPVerifier) GetABI() abi.ABI {
	return c.abi
}

// NewPDPVerifier creates a new instance of PDPVerifier.
func NewPDPVerifier() *PDPVerifier {
	parsed, err := PDPVerifierMetaData.ParseABI()
	if err != nil {
		panic(errors.New("invalid ABI: " + err.Error()))
	}
	return &PDPVerifier{abi: *parsed}
}

// Instance creates a wrapper for a deployed contract instance at the given address.
// Use this to create the instance object passed to abigen v2 library functions Call, Transact, etc.
func (c *PDPVerifier) Instance(backend bind.ContractBackend, addr common.Address) *bind.BoundContract {
	return bind.NewBoundContract(addr, c.abi, backend, backend, backend)
}

// PackFILCLEANUPDEPOSIT is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x56cba7ea.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function FIL_CLEANUP_DEPOSIT() pure returns(uint256)
func (pDPVerifier *PDPVerifier) PackFILCLEANUPDEPOSIT() []byte {
	enc, err := pDPVerifier.abi.Pack("FIL_CLEANUP_DEPOSIT")
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackFILCLEANUPDEPOSIT is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x56cba7ea.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function FIL_CLEANUP_DEPOSIT() pure returns(uint256)
func (pDPVerifier *PDPVerifier) TryPackFILCLEANUPDEPOSIT() ([]byte, error) {
	return pDPVerifier.abi.Pack("FIL_CLEANUP_DEPOSIT")
}

// UnpackFILCLEANUPDEPOSIT is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x56cba7ea.
//
// Solidity: function FIL_CLEANUP_DEPOSIT() pure returns(uint256)
func (pDPVerifier *PDPVerifier) UnpackFILCLEANUPDEPOSIT(data []byte) (*big.Int, error) {
	out, err := pDPVerifier.abi.Unpack("FIL_CLEANUP_DEPOSIT", data)
	if err != nil {
		return new(big.Int), err
	}
	out0 := abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	return out0, nil
}

// PackAddPieces is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x9afd37f2.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function addPieces(uint256 setId, address listenerAddr, (bytes)[] pieceData, bytes extraData) payable returns(uint256)
func (pDPVerifier *PDPVerifier) PackAddPieces(setId *big.Int, listenerAddr common.Address, pieceData []CidsCid, extraData []byte) []byte {
	enc, err := pDPVerifier.abi.Pack("addPieces", setId, listenerAddr, pieceData, extraData)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackAddPieces is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x9afd37f2.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function addPieces(uint256 setId, address listenerAddr, (bytes)[] pieceData, bytes extraData) payable returns(uint256)
func (pDPVerifier *PDPVerifier) TryPackAddPieces(setId *big.Int, listenerAddr common.Address, pieceData []CidsCid, extraData []byte) ([]byte, error) {
	return pDPVerifier.abi.Pack("addPieces", setId, listenerAddr, pieceData, extraData)
}

// UnpackAddPieces is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x9afd37f2.
//
// Solidity: function addPieces(uint256 setId, address listenerAddr, (bytes)[] pieceData, bytes extraData) payable returns(uint256)
func (pDPVerifier *PDPVerifier) UnpackAddPieces(data []byte) (*big.Int, error) {
	out, err := pDPVerifier.abi.Unpack("addPieces", data)
	if err != nil {
		return new(big.Int), err
	}
	out0 := abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	return out0, nil
}

// PackCalculateProofFee is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x86981308.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function calculateProofFee(uint256 setId) view returns(uint256)
func (pDPVerifier *PDPVerifier) PackCalculateProofFee(setId *big.Int) []byte {
	enc, err := pDPVerifier.abi.Pack("calculateProofFee", setId)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackCalculateProofFee is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x86981308.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function calculateProofFee(uint256 setId) view returns(uint256)
func (pDPVerifier *PDPVerifier) TryPackCalculateProofFee(setId *big.Int) ([]byte, error) {
	return pDPVerifier.abi.Pack("calculateProofFee", setId)
}

// UnpackCalculateProofFee is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x86981308.
//
// Solidity: function calculateProofFee(uint256 setId) view returns(uint256)
func (pDPVerifier *PDPVerifier) UnpackCalculateProofFee(data []byte) (*big.Int, error) {
	out, err := pDPVerifier.abi.Unpack("calculateProofFee", data)
	if err != nil {
		return new(big.Int), err
	}
	out0 := abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	return out0, nil
}

// PackCreateDataSet is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xbbae41cb.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function createDataSet(address listenerAddr, bytes extraData) payable returns(uint256)
func (pDPVerifier *PDPVerifier) PackCreateDataSet(listenerAddr common.Address, extraData []byte) []byte {
	enc, err := pDPVerifier.abi.Pack("createDataSet", listenerAddr, extraData)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackCreateDataSet is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xbbae41cb.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function createDataSet(address listenerAddr, bytes extraData) payable returns(uint256)
func (pDPVerifier *PDPVerifier) TryPackCreateDataSet(listenerAddr common.Address, extraData []byte) ([]byte, error) {
	return pDPVerifier.abi.Pack("createDataSet", listenerAddr, extraData)
}

// UnpackCreateDataSet is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0xbbae41cb.
//
// Solidity: function createDataSet(address listenerAddr, bytes extraData) payable returns(uint256)
func (pDPVerifier *PDPVerifier) UnpackCreateDataSet(data []byte) (*big.Int, error) {
	out, err := pDPVerifier.abi.Unpack("createDataSet", data)
	if err != nil {
		return new(big.Int), err
	}
	out0 := abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	return out0, nil
}

// PackDataSetLive is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xca759f27.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function dataSetLive(uint256 setId) view returns(bool)
func (pDPVerifier *PDPVerifier) PackDataSetLive(setId *big.Int) []byte {
	enc, err := pDPVerifier.abi.Pack("dataSetLive", setId)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackDataSetLive is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xca759f27.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function dataSetLive(uint256 setId) view returns(bool)
func (pDPVerifier *PDPVerifier) TryPackDataSetLive(setId *big.Int) ([]byte, error) {
	return pDPVerifier.abi.Pack("dataSetLive", setId)
}

// UnpackDataSetLive is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0xca759f27.
//
// Solidity: function dataSetLive(uint256 setId) view returns(bool)
func (pDPVerifier *PDPVerifier) UnpackDataSetLive(data []byte) (bool, error) {
	out, err := pDPVerifier.abi.Unpack("dataSetLive", data)
	if err != nil {
		return *new(bool), err
	}
	out0 := *abi.ConvertType(out[0], new(bool)).(*bool)
	return out0, nil
}

// PackFindPieceIds is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x349c9179.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function findPieceIds(uint256 setId, uint256[] leafIndexs) view returns((uint256,uint256)[])
func (pDPVerifier *PDPVerifier) PackFindPieceIds(setId *big.Int, leafIndexs []*big.Int) []byte {
	enc, err := pDPVerifier.abi.Pack("findPieceIds", setId, leafIndexs)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackFindPieceIds is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x349c9179.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function findPieceIds(uint256 setId, uint256[] leafIndexs) view returns((uint256,uint256)[])
func (pDPVerifier *PDPVerifier) TryPackFindPieceIds(setId *big.Int, leafIndexs []*big.Int) ([]byte, error) {
	return pDPVerifier.abi.Pack("findPieceIds", setId, leafIndexs)
}

// UnpackFindPieceIds is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x349c9179.
//
// Solidity: function findPieceIds(uint256 setId, uint256[] leafIndexs) view returns((uint256,uint256)[])
func (pDPVerifier *PDPVerifier) UnpackFindPieceIds(data []byte) ([]IPDPTypesPieceIdAndOffset, error) {
	out, err := pDPVerifier.abi.Unpack("findPieceIds", data)
	if err != nil {
		return *new([]IPDPTypesPieceIdAndOffset), err
	}
	out0 := *abi.ConvertType(out[0], new([]IPDPTypesPieceIdAndOffset)).(*[]IPDPTypesPieceIdAndOffset)
	return out0, nil
}

// PackGetChallengeFinality is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xf83758fe.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function getChallengeFinality() view returns(uint256)
func (pDPVerifier *PDPVerifier) PackGetChallengeFinality() []byte {
	enc, err := pDPVerifier.abi.Pack("getChallengeFinality")
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackGetChallengeFinality is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xf83758fe.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function getChallengeFinality() view returns(uint256)
func (pDPVerifier *PDPVerifier) TryPackGetChallengeFinality() ([]byte, error) {
	return pDPVerifier.abi.Pack("getChallengeFinality")
}

// UnpackGetChallengeFinality is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0xf83758fe.
//
// Solidity: function getChallengeFinality() view returns(uint256)
func (pDPVerifier *PDPVerifier) UnpackGetChallengeFinality(data []byte) (*big.Int, error) {
	out, err := pDPVerifier.abi.Unpack("getChallengeFinality", data)
	if err != nil {
		return new(big.Int), err
	}
	out0 := abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	return out0, nil
}

// PackGetChallengeRange is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x89208ba9.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function getChallengeRange(uint256 setId) view returns(uint256)
func (pDPVerifier *PDPVerifier) PackGetChallengeRange(setId *big.Int) []byte {
	enc, err := pDPVerifier.abi.Pack("getChallengeRange", setId)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackGetChallengeRange is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x89208ba9.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function getChallengeRange(uint256 setId) view returns(uint256)
func (pDPVerifier *PDPVerifier) TryPackGetChallengeRange(setId *big.Int) ([]byte, error) {
	return pDPVerifier.abi.Pack("getChallengeRange", setId)
}

// UnpackGetChallengeRange is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x89208ba9.
//
// Solidity: function getChallengeRange(uint256 setId) view returns(uint256)
func (pDPVerifier *PDPVerifier) UnpackGetChallengeRange(data []byte) (*big.Int, error) {
	out, err := pDPVerifier.abi.Unpack("getChallengeRange", data)
	if err != nil {
		return new(big.Int), err
	}
	out0 := abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	return out0, nil
}

// PackGetDataSetLeafCount is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xa531998c.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function getDataSetLeafCount(uint256 setId) view returns(uint256)
func (pDPVerifier *PDPVerifier) PackGetDataSetLeafCount(setId *big.Int) []byte {
	enc, err := pDPVerifier.abi.Pack("getDataSetLeafCount", setId)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackGetDataSetLeafCount is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xa531998c.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function getDataSetLeafCount(uint256 setId) view returns(uint256)
func (pDPVerifier *PDPVerifier) TryPackGetDataSetLeafCount(setId *big.Int) ([]byte, error) {
	return pDPVerifier.abi.Pack("getDataSetLeafCount", setId)
}

// UnpackGetDataSetLeafCount is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0xa531998c.
//
// Solidity: function getDataSetLeafCount(uint256 setId) view returns(uint256)
func (pDPVerifier *PDPVerifier) UnpackGetDataSetLeafCount(data []byte) (*big.Int, error) {
	out, err := pDPVerifier.abi.Unpack("getDataSetLeafCount", data)
	if err != nil {
		return new(big.Int), err
	}
	out0 := abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	return out0, nil
}

// PackGetDataSetListener is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x2b3129bb.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function getDataSetListener(uint256 setId) view returns(address)
func (pDPVerifier *PDPVerifier) PackGetDataSetListener(setId *big.Int) []byte {
	enc, err := pDPVerifier.abi.Pack("getDataSetListener", setId)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackGetDataSetListener is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x2b3129bb.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function getDataSetListener(uint256 setId) view returns(address)
func (pDPVerifier *PDPVerifier) TryPackGetDataSetListener(setId *big.Int) ([]byte, error) {
	return pDPVerifier.abi.Pack("getDataSetListener", setId)
}

// UnpackGetDataSetListener is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x2b3129bb.
//
// Solidity: function getDataSetListener(uint256 setId) view returns(address)
func (pDPVerifier *PDPVerifier) UnpackGetDataSetListener(data []byte) (common.Address, error) {
	out, err := pDPVerifier.abi.Unpack("getDataSetListener", data)
	if err != nil {
		return *new(common.Address), err
	}
	out0 := *abi.ConvertType(out[0], new(common.Address)).(*common.Address)
	return out0, nil
}

// PackGetDataSetStorageProvider is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x21b7cd1c.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function getDataSetStorageProvider(uint256 setId) view returns(address, address)
func (pDPVerifier *PDPVerifier) PackGetDataSetStorageProvider(setId *big.Int) []byte {
	enc, err := pDPVerifier.abi.Pack("getDataSetStorageProvider", setId)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackGetDataSetStorageProvider is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x21b7cd1c.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function getDataSetStorageProvider(uint256 setId) view returns(address, address)
func (pDPVerifier *PDPVerifier) TryPackGetDataSetStorageProvider(setId *big.Int) ([]byte, error) {
	return pDPVerifier.abi.Pack("getDataSetStorageProvider", setId)
}

// GetDataSetStorageProviderOutput serves as a container for the return parameters of contract
// method GetDataSetStorageProvider.
type GetDataSetStorageProviderOutput struct {
	Arg0 common.Address
	Arg1 common.Address
}

// UnpackGetDataSetStorageProvider is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x21b7cd1c.
//
// Solidity: function getDataSetStorageProvider(uint256 setId) view returns(address, address)
func (pDPVerifier *PDPVerifier) UnpackGetDataSetStorageProvider(data []byte) (GetDataSetStorageProviderOutput, error) {
	out, err := pDPVerifier.abi.Unpack("getDataSetStorageProvider", data)
	outstruct := new(GetDataSetStorageProviderOutput)
	if err != nil {
		return *outstruct, err
	}
	outstruct.Arg0 = *abi.ConvertType(out[0], new(common.Address)).(*common.Address)
	outstruct.Arg1 = *abi.ConvertType(out[1], new(common.Address)).(*common.Address)
	return *outstruct, nil
}

// PackGetNextChallengeEpoch is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x6ba4608f.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function getNextChallengeEpoch(uint256 setId) view returns(uint256)
func (pDPVerifier *PDPVerifier) PackGetNextChallengeEpoch(setId *big.Int) []byte {
	enc, err := pDPVerifier.abi.Pack("getNextChallengeEpoch", setId)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackGetNextChallengeEpoch is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x6ba4608f.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function getNextChallengeEpoch(uint256 setId) view returns(uint256)
func (pDPVerifier *PDPVerifier) TryPackGetNextChallengeEpoch(setId *big.Int) ([]byte, error) {
	return pDPVerifier.abi.Pack("getNextChallengeEpoch", setId)
}

// UnpackGetNextChallengeEpoch is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x6ba4608f.
//
// Solidity: function getNextChallengeEpoch(uint256 setId) view returns(uint256)
func (pDPVerifier *PDPVerifier) UnpackGetNextChallengeEpoch(data []byte) (*big.Int, error) {
	out, err := pDPVerifier.abi.Unpack("getNextChallengeEpoch", data)
	if err != nil {
		return new(big.Int), err
	}
	out0 := abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	return out0, nil
}

// PackGetPieceCid is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x25bbbedf.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function getPieceCid(uint256 setId, uint256 pieceId) view returns((bytes))
func (pDPVerifier *PDPVerifier) PackGetPieceCid(setId *big.Int, pieceId *big.Int) []byte {
	enc, err := pDPVerifier.abi.Pack("getPieceCid", setId, pieceId)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackGetPieceCid is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x25bbbedf.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function getPieceCid(uint256 setId, uint256 pieceId) view returns((bytes))
func (pDPVerifier *PDPVerifier) TryPackGetPieceCid(setId *big.Int, pieceId *big.Int) ([]byte, error) {
	return pDPVerifier.abi.Pack("getPieceCid", setId, pieceId)
}

// UnpackGetPieceCid is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x25bbbedf.
//
// Solidity: function getPieceCid(uint256 setId, uint256 pieceId) view returns((bytes))
func (pDPVerifier *PDPVerifier) UnpackGetPieceCid(data []byte) (CidsCid, error) {
	out, err := pDPVerifier.abi.Unpack("getPieceCid", data)
	if err != nil {
		return *new(CidsCid), err
	}
	out0 := *abi.ConvertType(out[0], new(CidsCid)).(*CidsCid)
	return out0, nil
}

// PackGetRandomness is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x453f4f62.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function getRandomness(uint256 epoch) view returns(uint256)
func (pDPVerifier *PDPVerifier) PackGetRandomness(epoch *big.Int) []byte {
	enc, err := pDPVerifier.abi.Pack("getRandomness", epoch)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackGetRandomness is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x453f4f62.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function getRandomness(uint256 epoch) view returns(uint256)
func (pDPVerifier *PDPVerifier) TryPackGetRandomness(epoch *big.Int) ([]byte, error) {
	return pDPVerifier.abi.Pack("getRandomness", epoch)
}

// UnpackGetRandomness is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x453f4f62.
//
// Solidity: function getRandomness(uint256 epoch) view returns(uint256)
func (pDPVerifier *PDPVerifier) UnpackGetRandomness(data []byte) (*big.Int, error) {
	out, err := pDPVerifier.abi.Unpack("getRandomness", data)
	if err != nil {
		return new(big.Int), err
	}
	out0 := abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	return out0, nil
}

// PackGetScheduledRemovals is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x6fa44692.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function getScheduledRemovals(uint256 setId) view returns(uint256[])
func (pDPVerifier *PDPVerifier) PackGetScheduledRemovals(setId *big.Int) []byte {
	enc, err := pDPVerifier.abi.Pack("getScheduledRemovals", setId)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackGetScheduledRemovals is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x6fa44692.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function getScheduledRemovals(uint256 setId) view returns(uint256[])
func (pDPVerifier *PDPVerifier) TryPackGetScheduledRemovals(setId *big.Int) ([]byte, error) {
	return pDPVerifier.abi.Pack("getScheduledRemovals", setId)
}

// UnpackGetScheduledRemovals is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x6fa44692.
//
// Solidity: function getScheduledRemovals(uint256 setId) view returns(uint256[])
func (pDPVerifier *PDPVerifier) UnpackGetScheduledRemovals(data []byte) ([]*big.Int, error) {
	out, err := pDPVerifier.abi.Unpack("getScheduledRemovals", data)
	if err != nil {
		return *new([]*big.Int), err
	}
	out0 := *abi.ConvertType(out[0], new([]*big.Int)).(*[]*big.Int)
	return out0, nil
}

// PackNextProvingPeriod is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x45c0b92d.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function nextProvingPeriod(uint256 setId, uint256 challengeEpoch, bytes extraData) returns()
func (pDPVerifier *PDPVerifier) PackNextProvingPeriod(setId *big.Int, challengeEpoch *big.Int, extraData []byte) []byte {
	enc, err := pDPVerifier.abi.Pack("nextProvingPeriod", setId, challengeEpoch, extraData)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackNextProvingPeriod is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x45c0b92d.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function nextProvingPeriod(uint256 setId, uint256 challengeEpoch, bytes extraData) returns()
func (pDPVerifier *PDPVerifier) TryPackNextProvingPeriod(setId *big.Int, challengeEpoch *big.Int, extraData []byte) ([]byte, error) {
	return pDPVerifier.abi.Pack("nextProvingPeriod", setId, challengeEpoch, extraData)
}

// PackProvePossession is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xf58f952b.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function provePossession(uint256 setId, (bytes32,bytes32[])[] proofs) payable returns()
func (pDPVerifier *PDPVerifier) PackProvePossession(setId *big.Int, proofs []IPDPTypesProof) []byte {
	enc, err := pDPVerifier.abi.Pack("provePossession", setId, proofs)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackProvePossession is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xf58f952b.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function provePossession(uint256 setId, (bytes32,bytes32[])[] proofs) payable returns()
func (pDPVerifier *PDPVerifier) TryPackProvePossession(setId *big.Int, proofs []IPDPTypesProof) ([]byte, error) {
	return pDPVerifier.abi.Pack("provePossession", setId, proofs)
}

// PDPVerifierDataSetCreated represents a DataSetCreated event raised by the PDPVerifier contract.
type PDPVerifierDataSetCreated struct {
	SetId           *big.Int
	StorageProvider common.Address
	Raw             *types.Log // Blockchain specific contextual infos
}

const PDPVerifierDataSetCreatedEventName = "DataSetCreated"

// ContractEventName returns the user-defined event name.
func (PDPVerifierDataSetCreated) ContractEventName() string {
	return PDPVerifierDataSetCreatedEventName
}

// UnpackDataSetCreatedEvent is the Go binding that unpacks the event data emitted
// by contract.
//
// Solidity: event DataSetCreated(uint256 indexed setId, address indexed storageProvider)
func (pDPVerifier *PDPVerifier) UnpackDataSetCreatedEvent(log *types.Log) (*PDPVerifierDataSetCreated, error) {
	event := "DataSetCreated"
	if len(log.Topics) == 0 {
		return nil, bind.ErrNoEventSignature
	}
	if log.Topics[0] != pDPVerifier.abi.Events[event].ID {
		return nil, bind.ErrEventSignatureMismatch
	}
	out := new(PDPVerifierDataSetCreated)
	if len(log.Data) > 0 {
		if err := pDPVerifier.abi.UnpackIntoInterface(out, event, log.Data); err != nil {
			return nil, err
		}
	}
	var indexed abi.Arguments
	for _, arg := range pDPVerifier.abi.Events[event].Inputs {
		if arg.Indexed {
			indexed = append(indexed, arg)
		}
	}
	if err := abi.ParseTopics(out, indexed, log.Topics[1:]); err != nil {
		return nil, err
	}
	out.Raw = log
	return out, nil
}

// PDPVerifierNextProvingPeriod represents a NextProvingPeriod event raised by the PDPVerifier contract.
type PDPVerifierNextProvingPeriod struct {
	SetId          *big.Int
	ChallengeEpoch *big.Int
	LeafCount      *big.Int
	Raw            *types.Log // Blockchain specific contextual infos
}

const PDPVerifierNextProvingPeriodEventName = "NextProvingPeriod"

// ContractEventName returns the user-defined event name.
func (PDPVerifierNextProvingPeriod) ContractEventName() string {
	return PDPVerifierNextProvingPeriodEventName
}

// UnpackNextProvingPeriodEvent is the Go binding that unpacks the event data emitted
// by contract.
//
// Solidity: event NextProvingPeriod(uint256 indexed setId, uint256 challengeEpoch, uint256 leafCount)
func (pDPVerifier *PDPVerifier) UnpackNextProvingPeriodEvent(log *types.Log) (*PDPVerifierNextProvingPeriod, error) {
	event := "NextProvingPeriod"
	if len(log.Topics) == 0 {
		return nil, bind.ErrNoEventSignature
	}
	if log.Topics[0] != pDPVerifier.abi.Events[event].ID {
		return nil, bind.ErrEventSignatureMismatch
	}
	out := new(PDPVerifierNextProvingPeriod)
	if len(log.Data) > 0 {
		if err := pDPVerifier.abi.UnpackIntoInterface(out, event, log.Data); err != nil {
			return nil, err
		}
	}
	var indexed abi.Arguments
	for _, arg := range pDPVerifier.abi.Events[event].Inputs {
		if arg.Indexed {
			indexed = append(indexed, arg)
		}
	}
	if err := abi.ParseTopics(out, indexed, log.Topics[1:]); err != nil {
		return nil, err
	}
	out.Raw = log
	return out, nil
}

// PDPVerifierPiecesAddedV2 represents a PiecesAddedV2 event raised by the PDPVerifier contract.
type PDPVerifierPiecesAddedV2 struct {
	SetId        *big.Int
	FirstPieceId *big.Int
	PieceCids    []CidsPackedCid
	Raw          *types.Log // Blockchain specific contextual infos
}

const PDPVerifierPiecesAddedV2EventName = "PiecesAddedV2"

// ContractEventName returns the user-defined event name.
func (PDPVerifierPiecesAddedV2) ContractEventName() string {
	return PDPVerifierPiecesAddedV2EventName
}

// UnpackPiecesAddedV2Event is the Go binding that unpacks the event data emitted
// by contract.
//
// Solidity: event PiecesAddedV2(uint256 indexed setId, uint256 firstPieceId, (bytes32,bytes32)[] pieceCids)
func (pDPVerifier *PDPVerifier) UnpackPiecesAddedV2Event(log *types.Log) (*PDPVerifierPiecesAddedV2, error) {
	event := "PiecesAddedV2"
	if len(log.Topics) == 0 {
		return nil, bind.ErrNoEventSignature
	}
	if log.Topics[0] != pDPVerifier.abi.Events[event].ID {
		return nil, bind.ErrEventSignatureMismatch
	}
	out := new(PDPVerifierPiecesAddedV2)
	if len(log.Data) > 0 {
		if err := pDPVerifier.abi.UnpackIntoInterface(out, event, log.Data); err != nil {
			return nil, err
		}
	}
	var indexed abi.Arguments
	for _, arg := range pDPVerifier.abi.Events[event].Inputs {
		if arg.Indexed {
			indexed = append(indexed, arg)
		}
	}
	if err := abi.ParseTopics(out, indexed, log.Topics[1:]); err != nil {
		return nil, err
	}
	out.Raw = log
	return out, nil
}

// PDPVerifierPossessionProven represents a PossessionProven event raised by the PDPVerifier contract.
type PDPVerifierPossessionProven struct {
	SetId      *big.Int
	Challenges []IPDPTypesPieceIdAndOffset
	Raw        *types.Log // Blockchain specific contextual infos
}

const PDPVerifierPossessionProvenEventName = "PossessionProven"

// ContractEventName returns the user-defined event name.
func (PDPVerifierPossessionProven) ContractEventName() string {
	return PDPVerifierPossessionProvenEventName
}

// UnpackPossessionProvenEvent is the Go binding that unpacks the event data emitted
// by contract.
//
// Solidity: event PossessionProven(uint256 indexed setId, (uint256,uint256)[] challenges)
func (pDPVerifier *PDPVerifier) UnpackPossessionProvenEvent(log *types.Log) (*PDPVerifierPossessionProven, error) {
	event := "PossessionProven"
	if len(log.Topics) == 0 {
		return nil, bind.ErrNoEventSignature
	}
	if log.Topics[0] != pDPVerifier.abi.Events[event].ID {
		return nil, bind.ErrEventSignatureMismatch
	}
	out := new(PDPVerifierPossessionProven)
	if len(log.Data) > 0 {
		if err := pDPVerifier.abi.UnpackIntoInterface(out, event, log.Data); err != nil {
			return nil, err
		}
	}
	var indexed abi.Arguments
	for _, arg := range pDPVerifier.abi.Events[event].Inputs {
		if arg.Indexed {
			indexed = append(indexed, arg)
		}
	}
	if err := abi.ParseTopics(out, indexed, log.Topics[1:]); err != nil {
		return nil, err
	}
	out.Raw = log
	return out, nil
}

// PDPVerifierProofFeePaid represents a ProofFeePaid event raised by the PDPVerifier contract.
type PDPVerifierProofFeePaid struct {
	SetId *big.Int
	Fee   *big.Int
	Raw   *types.Log // Blockchain specific contextual infos
}

const PDPVerifierProofFeePaidEventName = "ProofFeePaid"

// ContractEventName returns the user-defined event name.
func (PDPVerifierProofFeePaid) ContractEventName() string {
	return PDPVerifierProofFeePaidEventName
}

// UnpackProofFeePaidEvent is the Go binding that unpacks the event data emitted
// by contract.
//
// Solidity: event ProofFeePaid(uint256 indexed setId, uint256 fee)
func (pDPVerifier *PDPVerifier) UnpackProofFeePaidEvent(log *types.Log) (*PDPVerifierProofFeePaid, error) {
	event := "ProofFeePaid"
	if len(log.Topics) == 0 {
		return nil, bind.ErrNoEventSignature
	}
	if log.Topics[0] != pDPVerifier.abi.Events[event].ID {
		return nil, bind.ErrEventSignatureMismatch
	}
	out := new(PDPVerifierProofFeePaid)
	if len(log.Data) > 0 {
		if err := pDPVerifier.abi.UnpackIntoInterface(out, event, log.Data); err != nil {
			return nil, err
		}
	}
	var indexed abi.Arguments
	for _, arg := range pDPVerifier.abi.Events[event].Inputs {
		if arg.Indexed {
			indexed = append(indexed, arg)
		}
	}
	if err := abi.ParseTopics(out, indexed, log.Topics[1:]); err != nil {
		return nil, err
	}
	out.Raw = log
	return out, nil
}

// UnpackError attempts to decode the provided error data using user-defined
// error definitions.
func (pDPVerifier *PDPVerifier) UnpackError(raw []byte) (any, error) {
	if bytes.Equal(raw[:4], pDPVerifier.abi.Errors["DataSetNotLive"].ID.Bytes()[:4]) {
		return pDPVerifier.UnpackDataSetNotLiveError(raw[4:])
	}
	return nil, errors.New("Unknown error")
}

// PDPVerifierDataSetNotLive represents a DataSetNotLive error raised by the PDPVerifier contract.
type PDPVerifierDataSetNotLive struct {
}

// ErrorID returns the hash of canonical representation of the error's signature.
//
// Solidity: error DataSetNotLive()
func PDPVerifierDataSetNotLiveErrorID() common.Hash {
	return common.HexToHash("0x5d9469444aaccfa8d874f91071e4509d30bdbc2b04ff5c5ea65346d9f7c83d23")
}

// UnpackDataSetNotLiveError is the Go binding used to decode the provided
// error data into the corresponding Go error struct.
//
// Solidity: error DataSetNotLive()
func (pDPVerifier *PDPVerifier) UnpackDataSetNotLiveError(raw []byte) (*PDPVerifierDataSetNotLive, error) {
	out := new(PDPVerifierDataSetNotLive)
	if err := pDPVerifier.abi.UnpackIntoInterface(out, "DataSetNotLive", raw); err != nil {
		return nil, err
	}
	return out, nil
}

// StateViewMetaData contains all meta data concerning the StateView contract.
var StateViewMetaData = bind.MetaData{
	ABI: "[{\"inputs\":[],\"name\":\"getPDPConfig\",\"outputs\":[{\"internalType\":\"uint64\",\"name\":\"maxProvingPeriod\",\"type\":\"uint64\"},{\"internalType\":\"uint256\",\"name\":\"challengeWindowSize\",\"type\":\"uint256\"},{\"internalType\":\"uint256\",\"name\":\"challengesPerProof\",\"type\":\"uint256\"},{\"internalType\":\"uint256\",\"name\":\"initChallengeWindowStart\",\"type\":\"uint256\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"dataSetId\",\"type\":\"uint256\"},{\"internalType\":\"uint256\",\"name\":\"periodId\",\"type\":\"uint256\"}],\"name\":\"provenPeriods\",\"outputs\":[{\"internalType\":\"bool\",\"name\":\"\",\"type\":\"bool\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"dataSetId\",\"type\":\"uint256\"}],\"name\":\"provenThisPeriod\",\"outputs\":[{\"internalType\":\"bool\",\"name\":\"\",\"type\":\"bool\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"dataSetId\",\"type\":\"uint256\"}],\"name\":\"provingActivationEpoch\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"setId\",\"type\":\"uint256\"}],\"name\":\"provingDeadline\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"view\",\"type\":\"function\"}]",
	ID:  "01c3632eab722d244225c87f9f4a2d19a5",
}

// StateView is an auto generated Go binding around an Ethereum contract.
type StateView struct {
	abi abi.ABI
}

// GetABI returns the ABI associated with this contract binding.
func (c *StateView) GetABI() abi.ABI {
	return c.abi
}

// NewStateView creates a new instance of StateView.
func NewStateView() *StateView {
	parsed, err := StateViewMetaData.ParseABI()
	if err != nil {
		panic(errors.New("invalid ABI: " + err.Error()))
	}
	return &StateView{abi: *parsed}
}

// Instance creates a wrapper for a deployed contract instance at the given address.
// Use this to create the instance object passed to abigen v2 library functions Call, Transact, etc.
func (c *StateView) Instance(backend bind.ContractBackend, addr common.Address) *bind.BoundContract {
	return bind.NewBoundContract(addr, c.abi, backend, backend, backend)
}

// PackGetPDPConfig is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xea0f9354.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function getPDPConfig() view returns(uint64 maxProvingPeriod, uint256 challengeWindowSize, uint256 challengesPerProof, uint256 initChallengeWindowStart)
func (stateView *StateView) PackGetPDPConfig() []byte {
	enc, err := stateView.abi.Pack("getPDPConfig")
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackGetPDPConfig is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xea0f9354.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function getPDPConfig() view returns(uint64 maxProvingPeriod, uint256 challengeWindowSize, uint256 challengesPerProof, uint256 initChallengeWindowStart)
func (stateView *StateView) TryPackGetPDPConfig() ([]byte, error) {
	return stateView.abi.Pack("getPDPConfig")
}

// GetPDPConfigOutput serves as a container for the return parameters of contract
// method GetPDPConfig.
type GetPDPConfigOutput struct {
	MaxProvingPeriod         uint64
	ChallengeWindowSize      *big.Int
	ChallengesPerProof       *big.Int
	InitChallengeWindowStart *big.Int
}

// UnpackGetPDPConfig is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0xea0f9354.
//
// Solidity: function getPDPConfig() view returns(uint64 maxProvingPeriod, uint256 challengeWindowSize, uint256 challengesPerProof, uint256 initChallengeWindowStart)
func (stateView *StateView) UnpackGetPDPConfig(data []byte) (GetPDPConfigOutput, error) {
	out, err := stateView.abi.Unpack("getPDPConfig", data)
	outstruct := new(GetPDPConfigOutput)
	if err != nil {
		return *outstruct, err
	}
	outstruct.MaxProvingPeriod = *abi.ConvertType(out[0], new(uint64)).(*uint64)
	outstruct.ChallengeWindowSize = abi.ConvertType(out[1], new(big.Int)).(*big.Int)
	outstruct.ChallengesPerProof = abi.ConvertType(out[2], new(big.Int)).(*big.Int)
	outstruct.InitChallengeWindowStart = abi.ConvertType(out[3], new(big.Int)).(*big.Int)
	return *outstruct, nil
}

// PackProvenPeriods is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x698762cb.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function provenPeriods(uint256 dataSetId, uint256 periodId) view returns(bool)
func (stateView *StateView) PackProvenPeriods(dataSetId *big.Int, periodId *big.Int) []byte {
	enc, err := stateView.abi.Pack("provenPeriods", dataSetId, periodId)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackProvenPeriods is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x698762cb.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function provenPeriods(uint256 dataSetId, uint256 periodId) view returns(bool)
func (stateView *StateView) TryPackProvenPeriods(dataSetId *big.Int, periodId *big.Int) ([]byte, error) {
	return stateView.abi.Pack("provenPeriods", dataSetId, periodId)
}

// UnpackProvenPeriods is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x698762cb.
//
// Solidity: function provenPeriods(uint256 dataSetId, uint256 periodId) view returns(bool)
func (stateView *StateView) UnpackProvenPeriods(data []byte) (bool, error) {
	out, err := stateView.abi.Unpack("provenPeriods", data)
	if err != nil {
		return *new(bool), err
	}
	out0 := *abi.ConvertType(out[0], new(bool)).(*bool)
	return out0, nil
}

// PackProvenThisPeriod is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x7598a1cd.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function provenThisPeriod(uint256 dataSetId) view returns(bool)
func (stateView *StateView) PackProvenThisPeriod(dataSetId *big.Int) []byte {
	enc, err := stateView.abi.Pack("provenThisPeriod", dataSetId)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackProvenThisPeriod is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x7598a1cd.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function provenThisPeriod(uint256 dataSetId) view returns(bool)
func (stateView *StateView) TryPackProvenThisPeriod(dataSetId *big.Int) ([]byte, error) {
	return stateView.abi.Pack("provenThisPeriod", dataSetId)
}

// UnpackProvenThisPeriod is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x7598a1cd.
//
// Solidity: function provenThisPeriod(uint256 dataSetId) view returns(bool)
func (stateView *StateView) UnpackProvenThisPeriod(data []byte) (bool, error) {
	out, err := stateView.abi.Unpack("provenThisPeriod", data)
	if err != nil {
		return *new(bool), err
	}
	out0 := *abi.ConvertType(out[0], new(bool)).(*bool)
	return out0, nil
}

// PackProvingActivationEpoch is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x725e3216.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function provingActivationEpoch(uint256 dataSetId) view returns(uint256)
func (stateView *StateView) PackProvingActivationEpoch(dataSetId *big.Int) []byte {
	enc, err := stateView.abi.Pack("provingActivationEpoch", dataSetId)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackProvingActivationEpoch is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x725e3216.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function provingActivationEpoch(uint256 dataSetId) view returns(uint256)
func (stateView *StateView) TryPackProvingActivationEpoch(dataSetId *big.Int) ([]byte, error) {
	return stateView.abi.Pack("provingActivationEpoch", dataSetId)
}

// UnpackProvingActivationEpoch is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x725e3216.
//
// Solidity: function provingActivationEpoch(uint256 dataSetId) view returns(uint256)
func (stateView *StateView) UnpackProvingActivationEpoch(data []byte) (*big.Int, error) {
	out, err := stateView.abi.Unpack("provingActivationEpoch", data)
	if err != nil {
		return new(big.Int), err
	}
	out0 := abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	return out0, nil
}

// PackProvingDeadline is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x149ac5cc.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function provingDeadline(uint256 setId) view returns(uint256)
func (stateView *StateView) PackProvingDeadline(setId *big.Int) []byte {
	enc, err := stateView.abi.Pack("provingDeadline", setId)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackProvingDeadline is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x149ac5cc.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function provingDeadline(uint256 setId) view returns(uint256)
func (stateView *StateView) TryPackProvingDeadline(setId *big.Int) ([]byte, error) {
	return stateView.abi.Pack("provingDeadline", setId)
}

// UnpackProvingDeadline is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x149ac5cc.
//
// Solidity: function provingDeadline(uint256 setId) view returns(uint256)
func (stateView *StateView) UnpackProvingDeadline(data []byte) (*big.Int, error) {
	out, err := stateView.abi.Unpack("provingDeadline", data)
	if err != nil {
		return new(big.Int), err
	}
	out0 := abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	return out0, nil
}

// WarmStorageMetaData contains all meta data concerning the WarmStorage contract.
var WarmStorageMetaData = bind.MetaData{
	ABI: "[{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"uint256\",\"name\":\"dataSetId\",\"type\":\"uint256\"},{\"indexed\":true,\"internalType\":\"uint256\",\"name\":\"pieceId\",\"type\":\"uint256\"},{\"components\":[{\"internalType\":\"bytes\",\"name\":\"data\",\"type\":\"bytes\"}],\"indexed\":false,\"internalType\":\"structCids.Cid\",\"name\":\"pieceCid\",\"type\":\"tuple\"},{\"indexed\":false,\"internalType\":\"string[]\",\"name\":\"keys\",\"type\":\"string[]\"},{\"indexed\":false,\"internalType\":\"string[]\",\"name\":\"values\",\"type\":\"string[]\"}],\"name\":\"PieceAdded\",\"type\":\"event\"},{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"uint256\",\"name\":\"dataSetId\",\"type\":\"uint256\"},{\"indexed\":true,\"internalType\":\"uint256\",\"name\":\"providerId\",\"type\":\"uint256\"},{\"indexed\":false,\"internalType\":\"uint256\",\"name\":\"pdpRailId\",\"type\":\"uint256\"},{\"indexed\":false,\"internalType\":\"uint256\",\"name\":\"cacheMissRailId\",\"type\":\"uint256\"},{\"indexed\":false,\"internalType\":\"uint256\",\"name\":\"cdnRailId\",\"type\":\"uint256\"},{\"indexed\":false,\"internalType\":\"address\",\"name\":\"payer\",\"type\":\"address\"},{\"indexed\":false,\"internalType\":\"address\",\"name\":\"serviceProvider\",\"type\":\"address\"},{\"indexed\":false,\"internalType\":\"address\",\"name\":\"payee\",\"type\":\"address\"},{\"indexed\":false,\"internalType\":\"string[]\",\"name\":\"metadataKeys\",\"type\":\"string[]\"},{\"indexed\":false,\"internalType\":\"string[]\",\"name\":\"metadataValues\",\"type\":\"string[]\"}],\"name\":\"DataSetCreated\",\"type\":\"event\"},{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"uint256\",\"name\":\"dataSetId\",\"type\":\"uint256\"},{\"indexed\":false,\"internalType\":\"uint256\",\"name\":\"periodsFaulted\",\"type\":\"uint256\"},{\"indexed\":false,\"internalType\":\"uint256\",\"name\":\"deadline\",\"type\":\"uint256\"}],\"name\":\"FaultRecord\",\"type\":\"event\"},{\"inputs\":[],\"name\":\"viewContractAddress\",\"outputs\":[{\"internalType\":\"address\",\"name\":\"\",\"type\":\"address\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"address\",\"name\":\"payer\",\"type\":\"address\"},{\"internalType\":\"uint256\",\"name\":\"nonce\",\"type\":\"uint256\"}],\"name\":\"clientNonces\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"uint256\",\"name\":\"dataSetId\",\"type\":\"uint256\"}],\"name\":\"getDataSet\",\"outputs\":[{\"components\":[{\"internalType\":\"uint256\",\"name\":\"pdpRailId\",\"type\":\"uint256\"},{\"internalType\":\"uint256\",\"name\":\"cacheMissRailId\",\"type\":\"uint256\"},{\"internalType\":\"uint256\",\"name\":\"cdnRailId\",\"type\":\"uint256\"},{\"internalType\":\"address\",\"name\":\"payer\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"payee\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"serviceProvider\",\"type\":\"address\"},{\"internalType\":\"uint256\",\"name\":\"commissionBps\",\"type\":\"uint256\"},{\"internalType\":\"uint256\",\"name\":\"clientDataSetId\",\"type\":\"uint256\"},{\"internalType\":\"uint256\",\"name\":\"pdpEndEpoch\",\"type\":\"uint256\"},{\"internalType\":\"uint256\",\"name\":\"providerId\",\"type\":\"uint256\"},{\"internalType\":\"uint96\",\"name\":\"pendingOneTimePayments\",\"type\":\"uint96\"},{\"internalType\":\"uint96\",\"name\":\"lifecycleReserveBalance\",\"type\":\"uint96\"},{\"internalType\":\"uint256\",\"name\":\"dataSetId\",\"type\":\"uint256\"}],\"internalType\":\"structDataSetInfoView\",\"name\":\"info\",\"type\":\"tuple\"}],\"stateMutability\":\"view\",\"type\":\"function\"}]",
	ID:  "88af914c0bd3e403d022212e1dd72a464f",
}

// WarmStorage is an auto generated Go binding around an Ethereum contract.
type WarmStorage struct {
	abi abi.ABI
}

// GetABI returns the ABI associated with this contract binding.
func (c *WarmStorage) GetABI() abi.ABI {
	return c.abi
}

// NewWarmStorage creates a new instance of WarmStorage.
func NewWarmStorage() *WarmStorage {
	parsed, err := WarmStorageMetaData.ParseABI()
	if err != nil {
		panic(errors.New("invalid ABI: " + err.Error()))
	}
	return &WarmStorage{abi: *parsed}
}

// Instance creates a wrapper for a deployed contract instance at the given address.
// Use this to create the instance object passed to abigen v2 library functions Call, Transact, etc.
func (c *WarmStorage) Instance(backend bind.ContractBackend, addr common.Address) *bind.BoundContract {
	return bind.NewBoundContract(addr, c.abi, backend, backend, backend)
}

// PackClientNonces is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x35b0e3f4.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function clientNonces(address payer, uint256 nonce) view returns(uint256)
func (warmStorage *WarmStorage) PackClientNonces(payer common.Address, nonce *big.Int) []byte {
	enc, err := warmStorage.abi.Pack("clientNonces", payer, nonce)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackClientNonces is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x35b0e3f4.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function clientNonces(address payer, uint256 nonce) view returns(uint256)
func (warmStorage *WarmStorage) TryPackClientNonces(payer common.Address, nonce *big.Int) ([]byte, error) {
	return warmStorage.abi.Pack("clientNonces", payer, nonce)
}

// UnpackClientNonces is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x35b0e3f4.
//
// Solidity: function clientNonces(address payer, uint256 nonce) view returns(uint256)
func (warmStorage *WarmStorage) UnpackClientNonces(data []byte) (*big.Int, error) {
	out, err := warmStorage.abi.Unpack("clientNonces", data)
	if err != nil {
		return new(big.Int), err
	}
	out0 := abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	return out0, nil
}

// PackGetDataSet is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xbdaac056.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function getDataSet(uint256 dataSetId) view returns((uint256,uint256,uint256,address,address,address,uint256,uint256,uint256,uint256,uint96,uint96,uint256) info)
func (warmStorage *WarmStorage) PackGetDataSet(dataSetId *big.Int) []byte {
	enc, err := warmStorage.abi.Pack("getDataSet", dataSetId)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackGetDataSet is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xbdaac056.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function getDataSet(uint256 dataSetId) view returns((uint256,uint256,uint256,address,address,address,uint256,uint256,uint256,uint256,uint96,uint96,uint256) info)
func (warmStorage *WarmStorage) TryPackGetDataSet(dataSetId *big.Int) ([]byte, error) {
	return warmStorage.abi.Pack("getDataSet", dataSetId)
}

// UnpackGetDataSet is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0xbdaac056.
//
// Solidity: function getDataSet(uint256 dataSetId) view returns((uint256,uint256,uint256,address,address,address,uint256,uint256,uint256,uint256,uint96,uint96,uint256) info)
func (warmStorage *WarmStorage) UnpackGetDataSet(data []byte) (DataSetInfoView, error) {
	out, err := warmStorage.abi.Unpack("getDataSet", data)
	if err != nil {
		return *new(DataSetInfoView), err
	}
	out0 := *abi.ConvertType(out[0], new(DataSetInfoView)).(*DataSetInfoView)
	return out0, nil
}

// PackViewContractAddress is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x7a9ebc15.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function viewContractAddress() view returns(address)
func (warmStorage *WarmStorage) PackViewContractAddress() []byte {
	enc, err := warmStorage.abi.Pack("viewContractAddress")
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackViewContractAddress is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x7a9ebc15.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function viewContractAddress() view returns(address)
func (warmStorage *WarmStorage) TryPackViewContractAddress() ([]byte, error) {
	return warmStorage.abi.Pack("viewContractAddress")
}

// UnpackViewContractAddress is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x7a9ebc15.
//
// Solidity: function viewContractAddress() view returns(address)
func (warmStorage *WarmStorage) UnpackViewContractAddress(data []byte) (common.Address, error) {
	out, err := warmStorage.abi.Unpack("viewContractAddress", data)
	if err != nil {
		return *new(common.Address), err
	}
	out0 := *abi.ConvertType(out[0], new(common.Address)).(*common.Address)
	return out0, nil
}

// WarmStorageDataSetCreated represents a DataSetCreated event raised by the WarmStorage contract.
type WarmStorageDataSetCreated struct {
	DataSetId       *big.Int
	ProviderId      *big.Int
	PdpRailId       *big.Int
	CacheMissRailId *big.Int
	CdnRailId       *big.Int
	Payer           common.Address
	ServiceProvider common.Address
	Payee           common.Address
	MetadataKeys    []string
	MetadataValues  []string
	Raw             *types.Log // Blockchain specific contextual infos
}

const WarmStorageDataSetCreatedEventName = "DataSetCreated"

// ContractEventName returns the user-defined event name.
func (WarmStorageDataSetCreated) ContractEventName() string {
	return WarmStorageDataSetCreatedEventName
}

// UnpackDataSetCreatedEvent is the Go binding that unpacks the event data emitted
// by contract.
//
// Solidity: event DataSetCreated(uint256 indexed dataSetId, uint256 indexed providerId, uint256 pdpRailId, uint256 cacheMissRailId, uint256 cdnRailId, address payer, address serviceProvider, address payee, string[] metadataKeys, string[] metadataValues)
func (warmStorage *WarmStorage) UnpackDataSetCreatedEvent(log *types.Log) (*WarmStorageDataSetCreated, error) {
	event := "DataSetCreated"
	if len(log.Topics) == 0 {
		return nil, bind.ErrNoEventSignature
	}
	if log.Topics[0] != warmStorage.abi.Events[event].ID {
		return nil, bind.ErrEventSignatureMismatch
	}
	out := new(WarmStorageDataSetCreated)
	if len(log.Data) > 0 {
		if err := warmStorage.abi.UnpackIntoInterface(out, event, log.Data); err != nil {
			return nil, err
		}
	}
	var indexed abi.Arguments
	for _, arg := range warmStorage.abi.Events[event].Inputs {
		if arg.Indexed {
			indexed = append(indexed, arg)
		}
	}
	if err := abi.ParseTopics(out, indexed, log.Topics[1:]); err != nil {
		return nil, err
	}
	out.Raw = log
	return out, nil
}

// WarmStorageFaultRecord represents a FaultRecord event raised by the WarmStorage contract.
type WarmStorageFaultRecord struct {
	DataSetId      *big.Int
	PeriodsFaulted *big.Int
	Deadline       *big.Int
	Raw            *types.Log // Blockchain specific contextual infos
}

const WarmStorageFaultRecordEventName = "FaultRecord"

// ContractEventName returns the user-defined event name.
func (WarmStorageFaultRecord) ContractEventName() string {
	return WarmStorageFaultRecordEventName
}

// UnpackFaultRecordEvent is the Go binding that unpacks the event data emitted
// by contract.
//
// Solidity: event FaultRecord(uint256 indexed dataSetId, uint256 periodsFaulted, uint256 deadline)
func (warmStorage *WarmStorage) UnpackFaultRecordEvent(log *types.Log) (*WarmStorageFaultRecord, error) {
	event := "FaultRecord"
	if len(log.Topics) == 0 {
		return nil, bind.ErrNoEventSignature
	}
	if log.Topics[0] != warmStorage.abi.Events[event].ID {
		return nil, bind.ErrEventSignatureMismatch
	}
	out := new(WarmStorageFaultRecord)
	if len(log.Data) > 0 {
		if err := warmStorage.abi.UnpackIntoInterface(out, event, log.Data); err != nil {
			return nil, err
		}
	}
	var indexed abi.Arguments
	for _, arg := range warmStorage.abi.Events[event].Inputs {
		if arg.Indexed {
			indexed = append(indexed, arg)
		}
	}
	if err := abi.ParseTopics(out, indexed, log.Topics[1:]); err != nil {
		return nil, err
	}
	out.Raw = log
	return out, nil
}

// WarmStoragePieceAdded represents a PieceAdded event raised by the WarmStorage contract.
type WarmStoragePieceAdded struct {
	DataSetId *big.Int
	PieceId   *big.Int
	PieceCid  CidsCid
	Keys      []string
	Values    []string
	Raw       *types.Log // Blockchain specific contextual infos
}

const WarmStoragePieceAddedEventName = "PieceAdded"

// ContractEventName returns the user-defined event name.
func (WarmStoragePieceAdded) ContractEventName() string {
	return WarmStoragePieceAddedEventName
}

// UnpackPieceAddedEvent is the Go binding that unpacks the event data emitted
// by contract.
//
// Solidity: event PieceAdded(uint256 indexed dataSetId, uint256 indexed pieceId, (bytes) pieceCid, string[] keys, string[] values)
func (warmStorage *WarmStorage) UnpackPieceAddedEvent(log *types.Log) (*WarmStoragePieceAdded, error) {
	event := "PieceAdded"
	if len(log.Topics) == 0 {
		return nil, bind.ErrNoEventSignature
	}
	if log.Topics[0] != warmStorage.abi.Events[event].ID {
		return nil, bind.ErrEventSignatureMismatch
	}
	out := new(WarmStoragePieceAdded)
	if len(log.Data) > 0 {
		if err := warmStorage.abi.UnpackIntoInterface(out, event, log.Data); err != nil {
			return nil, err
		}
	}
	var indexed abi.Arguments
	for _, arg := range warmStorage.abi.Events[event].Inputs {
		if arg.Indexed {
			indexed = append(indexed, arg)
		}
	}
	if err := abi.ParseTopics(out, indexed, log.Topics[1:]); err != nil {
		return nil, err
	}
	out.Raw = log
	return out, nil
}
