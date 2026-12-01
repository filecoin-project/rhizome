// Package piececid parses canonical PDP PieceCIDv2 names and binary CIDs.
package piececid

import (
	"bytes"
	"encoding/base32"
	"encoding/binary"
	"errors"
)

const (
	rootSize     = 32
	minBinaryLen = 39
	maxBinaryLen = 47
	minTextLen   = 1 + (minBinaryLen*8+4)/5
	maxTextLen   = 1 + (maxBinaryLen*8+4)/5
)

var cidBase32 = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// Piece is a parsed nonempty PDP piece. Bytes holds its exact CID encoding
// and must be treated as read-only.
type Piece struct {
	Bytes   []byte
	text    string
	root    [rootSize]byte
	rawSize int64
	height  uint8
}

// ParseText accepts only the lowercase, unpadded base32 spelling of a PieceCIDv2.
func ParseText(text string) (Piece, error) {
	if len(text) < minTextLen || len(text) > maxTextLen || text[0] != 'b' {
		return Piece{}, errors.New("expected a base32 PieceCIDv2")
	}
	data, err := cidBase32.DecodeString(text[1:])
	if err != nil {
		return Piece{}, errors.New("invalid canonical PieceCIDv2 text")
	}
	var encoded [maxTextLen - 1]byte
	cidBase32.Encode(encoded[:], data)
	if string(encoded[:cidBase32.EncodedLen(len(data))]) != text[1:] {
		return Piece{}, errors.New("invalid canonical PieceCIDv2 text")
	}
	piece, err := ParseBinary(data)
	if err != nil {
		return Piece{}, err
	}
	piece.text = text
	return piece, nil
}

// ParseBinary accepts the canonical binary encoding. The returned Piece borrows data.
func ParseBinary(data []byte) (Piece, error) {
	// CIDv1/raw, padded-binary-tree multihash, digest size, minimal padding
	// varint, one byte of tree height, and the 32-byte root.
	if len(data) < minBinaryLen || len(data) > maxBinaryLen || !bytes.HasPrefix(data, []byte{0x01, 0x55, 0x91, 0x20}) || int(data[4]) != len(data)-5 {
		return Piece{}, errors.New("invalid PieceCIDv2 multihash")
	}
	heightAt := len(data) - rootSize - 1
	encodedPadding := data[5:heightAt]
	padding, n := binary.Uvarint(encodedPadding)
	if n != len(encodedPadding) || n > 1 && encodedPadding[n-1] == 0 {
		return Piece{}, errors.New("invalid PieceCIDv2 padding varint")
	}
	height := data[heightAt]
	if height < 2 || height > 50 {
		return Piece{}, errors.New("PieceCIDv2 height outside PDP range")
	}
	capacity := uint64(127) << (height - 2)
	if padding >= capacity || height > 2 && padding >= capacity/2 {
		return Piece{}, errors.New("empty or nonminimal PieceCIDv2 tree")
	}
	return Piece{Bytes: data, root: [rootSize]byte(data[heightAt+1:]), rawSize: int64(capacity - padding), height: height}, nil
}

func (p Piece) Height() uint8        { return p.height }
func (p Piece) Root() [rootSize]byte { return p.root }
func (p Piece) RawSize() int64       { return p.rawSize }
func (p Piece) LeafCount() uint64    { return uint64(1) << p.height }

// Header returns the read-only prefix used with Root in a packed PDP CID.
func (p Piece) Header() []byte { return p.Bytes[:len(p.Bytes)-rootSize] }

func (p Piece) String() string {
	if p.text != "" {
		return p.text
	}
	var text [maxTextLen]byte
	text[0] = 'b'
	cidBase32.Encode(text[1:], p.Bytes)
	return string(text[:1+cidBase32.EncodedLen(len(p.Bytes))])
}
