package contractevents

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"encoding/json"

	"github.com/ethereum/go-ethereum/accounts/abi"
)

// The published callback ABIs expose only bytes. This supplement describes the
// argument lists encoded inside those bytes, not callable contract methods.
//
//go:embed extra_data.abi.json
var extraDataABI []byte

var extraDataArguments = parseExtraDataABI()

var (
	PDPCreateAndAdd     = extraDataCodec{extraDataArguments.Combined}
	FWSSCreate          = extraDataCodec{extraDataArguments.Create}
	FWSSAdd             = extraDataCodec{extraDataArguments.Add}
	fwssCreateWithTerms = extraDataCodec{extraDataArguments.CreateWithTerms}
)

func parseExtraDataABI() (args struct {
	Combined        abi.Arguments `json:"combined"`
	Create          abi.Arguments `json:"create"`
	CreateWithTerms abi.Arguments `json:"createWithTerms"`
	Add             abi.Arguments `json:"add"`
}) {
	if err := json.Unmarshal(extraDataABI, &args); err != nil {
		panic(err)
	}
	return args
}

type FWSSCreateFormat uint8

const (
	FWSSCreateInvalid FWSSCreateFormat = iota
	FWSSCreateFormatCreate
	FWSSCreateFormatCreateWithTerms
)

// DetectFWSSCreateFormat follows FWSSDataSetModule's metadataKeys offset
// discriminator, then checks the selected layout without allocating.
func DetectFWSSCreateFormat(data []byte) FWSSCreateFormat {
	const keysOffsetWord = 2 * 32
	if len(data) < keysOffsetWord+32 {
		return FWSSCreateInvalid
	}
	switch abiSize(data[keysOffsetWord:]) {
	case 5 * 32:
		if FWSSCreate.IsCanonical(data) {
			return FWSSCreateFormatCreate
		}
	case 6 * 32:
		if fwssCreateWithTerms.IsCanonical(data) {
			return FWSSCreateFormatCreateWithTerms
		}
	}
	return FWSSCreateInvalid
}

type extraDataCodec struct{ args abi.Arguments }

func (a extraDataCodec) Pack(values ...any) ([]byte, error) { return a.args.Pack(values...) }
func (a extraDataCodec) Unpack(data []byte) ([]any, error)   { return a.args.Unpack(data) }

// IsCanonical checks consecutive, non-aliasing tails and zero padding before
// Unpack can allocate from untrusted input.
func (a extraDataCodec) IsCanonical(data []byte) bool {
	end := 32 * len(a.args)
	if len(data) < end {
		return false
	}
	for i, arg := range a.args {
		word := data[32*i : 32*(i+1)]
		switch arg.Type.T {
		case abi.AddressTy:
			var zero [12]byte
			if !bytes.Equal(word[:12], zero[:]) {
				return false
			}
		case abi.BytesTy, abi.StringTy, abi.SliceTy:
			if abiSize(word) != end {
				return false
			}
			n := extraDataTailSize(data[end:], &arg.Type)
			if n < 0 {
				return false
			}
			end += n
		}
	}
	return end == len(data)
}

func extraDataTailSize(data []byte, typ *abi.Type) int {
	n := abiSize(data)
	if n < 0 || n > len(data)-32 {
		return -1
	}
	data = data[32:]
	if typ.T != abi.SliceTy {
		padded := (n + 31) &^ 31
		if padded > len(data) {
			return -1
		}
		for _, b := range data[n:padded] {
			if b != 0 {
				return -1
			}
		}
		return 32 + padded
	}
	if n > len(data)/32 {
		return -1
	}
	end := 32 * n
	for i := range n {
		if abiSize(data[i*32:]) != end {
			return -1
		}
		size := extraDataTailSize(data[end:], typ.Elem)
		if size < 0 {
			return -1
		}
		end += size
	}
	return 32 + end
}

// An extraData offset or length must fit within a Filecoin message.
func abiSize(data []byte) int {
	if len(data) < 32 {
		return -1
	}
	for _, b := range data[:30] {
		if b != 0 {
			return -1
		}
	}
	return int(binary.BigEndian.Uint16(data[30:32]))
}
