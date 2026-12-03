// Package uint256 defines Rhizome's unsigned 256-bit integer values.
package uint256

import (
	"bytes"
	"encoding/binary"
	"math/big"
)

// Int is an unsigned 256-bit integer in big-endian byte order. Its zero value
// is zero. Assignment copies the value, and equality compares it numerically.
type Int [32]byte

// FromBig returns false for nil, negative, or out-of-range values.
func FromBig(n *big.Int) (Int, bool) {
	var v Int
	if n == nil || n.Sign() < 0 || n.BitLen() > 256 {
		return v, false
	}
	n.FillBytes(v[:])
	return v, true
}

func FromUint64(n uint64) Int {
	var v Int
	binary.BigEndian.PutUint64(v[24:], n)
	return v
}

// Big returns an independent copy for callers using math/big APIs.
func (v Int) Big() *big.Int { return new(big.Int).SetBytes(v[:]) }

func (v Int) String() string { return v.Big().String() }

func (v Int) Cmp(other Int) int { return bytes.Compare(v[:], other[:]) }

func (v Int) IsZero() bool { return v == Int{} }
