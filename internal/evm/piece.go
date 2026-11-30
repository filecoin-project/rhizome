package evm

import (
	"bytes"
	"encoding/base32"
	"encoding/binary"
	"fmt"
)

// Piece retains both the canonical retrieval name and the exact signed CID bytes.
type Piece struct {
	CID     string
	Bytes   []byte
	RawSize int64
}

var cidBase32 = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// DecodePieceCID accepts the canonical base32 spelling of a nonempty PDP PieceCIDv2.
func DecodePieceCID(text string) (Piece, error) {
	// CIDv1/raw, padded-binary-tree multihash, digest size, 1–9 byte padding,
	// 1 byte height and a 32 byte commitment. The length guard bounds decoding.
	if len(text) < 64 || len(text) > 77 || text[0] != 'b' {
		return Piece{}, fmt.Errorf("%w: expected a base32 PieceCIDv2", ErrInvalidRequest)
	}
	data, err := cidBase32.DecodeString(text[1:])
	if err != nil || cidBase32.EncodeToString(data) != text[1:] {
		return Piece{}, fmt.Errorf("%w: invalid canonical PieceCIDv2 text", ErrInvalidRequest)
	}
	size, err := pieceRawSize(data)
	if err != nil {
		return Piece{}, err
	}
	return Piece{CID: text, Bytes: data, RawSize: size}, nil
}

func pieceRawSize(data []byte) (int64, error) {
	if len(data) < 39 || len(data) > 47 || !bytes.HasPrefix(data, []byte{0x01, 0x55, 0x91, 0x20}) || int(data[4]) != len(data)-5 {
		return 0, fmt.Errorf("%w: invalid PieceCIDv2 multihash", ErrInvalidRequest)
	}
	padding, n := binary.Uvarint(data[5 : len(data)-33])
	if n != len(data)-38 || n > 1 && data[5+n-1] == 0 {
		return 0, fmt.Errorf("%w: invalid PieceCIDv2 padding varint", ErrInvalidRequest)
	}
	height := data[len(data)-33]
	if height < 2 || height > 50 {
		return 0, fmt.Errorf("%w: PieceCIDv2 height outside PDP range", ErrInvalidRequest)
	}
	capacity := uint64(127) << (height - 2)
	if padding >= capacity || height > 2 && padding >= capacity/2 {
		return 0, fmt.Errorf("%w: empty or nonminimal PieceCIDv2 tree", ErrInvalidRequest)
	}
	return int64(capacity - padding), nil
}
