// Package devnetwitness builds PDP witnesses from small raw pieces on the devnet.
package devnetwitness

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
)

// MaxRawSize is the largest piece the full-piece devnet source can read.
const MaxRawSize = 64 << 10

var directClient = &http.Client{
	Transport: &http.Transport{
		DisableCompression:     true,
		ForceAttemptHTTP2:      true,
		IdleConnTimeout:        90 * time.Second,
		MaxIdleConns:           16,
		MaxResponseHeaderBytes: 32 << 10,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// Proof contains the raw FR32 leaf and its Merkle branch, nearest sibling first.
type Proof struct {
	Leaf     [32]byte
	Siblings [][32]byte
}

// Verify checks that this branch proves the given position in piece.
func (p Proof) Verify(piece piececid.Piece, position uint64) bool {
	if len(p.Siblings) != int(piece.Height()) || position >= piece.LeafCount() {
		return false
	}
	var pair [2 * nodeSize]byte
	node := p.Leaf
	for _, sibling := range p.Siblings {
		left, right := node, sibling
		if position&1 != 0 {
			left, right = right, left
		}
		copy(pair[:nodeSize], left[:])
		copy(pair[nodeSize:], right[:])
		node = parentHash(pair[:])
		position >>= 1
	}
	return node == piece.Root()
}

func parentHash(pair []byte) [nodeSize]byte {
	sum := sha256.Sum256(pair)
	sum[nodeSize-1] &= 0x3f
	return sum
}

// Fetch retrieves an entire raw piece from the configured direct resource URL,
// using ctx for the deadline, then verifies it and builds proofs in input order.
func Fetch(ctx context.Context, resourceURL string, piece piececid.Piece, positions []uint64) ([]Proof, error) {
	if err := checkGeometry(piece, positions); err != nil {
		return nil, err
	}
	size := piece.RawSize()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resourceURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating full-piece request: %w", err)
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Cache-Control", "no-cache, no-store")
	resp, err := directClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching full piece: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching full piece: HTTP %d", resp.StatusCode)
	}
	if encoding := resp.Header.Values("Content-Encoding"); len(encoding) != 0 &&
		(len(encoding) != 1 || !strings.EqualFold(encoding[0], "identity")) {
		return nil, fmt.Errorf("fetching full piece: incompatible Content-Encoding")
	}
	if len(resp.Header.Values("Content-Range")) != 0 {
		return nil, fmt.Errorf("fetching full piece: unexpected Content-Range")
	}
	if resp.ContentLength >= 0 && resp.ContentLength != size {
		return nil, fmt.Errorf("full-piece Content-Length is %d bytes, want %d", resp.ContentLength, size)
	}

	raw := make([]byte, size)
	if n, err := io.ReadFull(resp.Body, raw); err != nil {
		return nil, fmt.Errorf("reading full piece (%d of %d bytes): %w", n, size, err)
	}
	if resp.ContentLength < 0 {
		// Limit an unknown-length response to the signed size plus an EOF probe.
		var extra [1]byte
		if _, err := io.ReadFull(resp.Body, extra[:]); err != io.EOF {
			if err != nil {
				return nil, fmt.Errorf("checking end of full piece: %w", err)
			}
			return nil, fmt.Errorf("full-piece response exceeds the expected %d bytes", size)
		}
	}
	return build(piece, raw, positions)
}

// Build verifies raw against pieceCID and returns proofs for piece-relative FR32
// leaf positions, in input order. The tree is zero-filled to the CID's height.
func Build(pieceCID string, raw []byte, positions []uint64) ([]Proof, error) {
	piece, err := piececid.ParseText(pieceCID)
	if err != nil {
		return nil, err
	}
	if err := checkGeometry(piece, positions); err != nil {
		return nil, err
	}
	if size := piece.RawSize(); int64(len(raw)) != size {
		return nil, fmt.Errorf("raw piece is %d bytes, want %d", len(raw), size)
	}
	return build(piece, raw, positions)
}

const nodeSize = sha256.Size

func checkGeometry(piece piececid.Piece, positions []uint64) error {
	if size := piece.RawSize(); size > MaxRawSize {
		return fmt.Errorf("raw piece is %d bytes, full-piece witness limit is %d", size, MaxRawSize)
	}
	leaves := piece.LeafCount()
	for _, pos := range positions {
		if pos >= leaves {
			return fmt.Errorf("FR32 leaf index %d is outside the %d-leaf piece", pos, leaves)
		}
	}
	return nil
}

func build(piece piececid.Piece, raw []byte, positions []uint64) ([]Proof, error) {
	height := int(piece.Height())
	leaves := 1 << height
	// Store the tree as a binary heap, so children are adjacent for hashing.
	tree := make([]byte, 2*leaves*nodeSize)
	padFR32(tree[leaves*nodeSize:], raw)
	for i := leaves - 1; i > 0; i-- {
		off := 2 * i * nodeSize
		sum := parentHash(tree[off : off+2*nodeSize])
		copy(tree[i*nodeSize:], sum[:])
	}
	if [nodeSize]byte(tree[nodeSize:]) != piece.Root() {
		return nil, fmt.Errorf("raw piece commitment does not match PieceCIDv2")
	}

	proofs := make([]Proof, len(positions))
	siblings := make([][nodeSize]byte, len(positions)*height)
	for i, pos := range positions {
		node := leaves + int(pos)
		start, end := i*height, (i+1)*height
		proofs[i] = Proof{Leaf: [nodeSize]byte(tree[node*nodeSize:]), Siblings: siblings[start:end:end]}
		for j := range proofs[i].Siblings {
			proofs[i].Siblings[j] = [nodeSize]byte(tree[(node^1)*nodeSize:])
			node >>= 1
		}
	}
	return proofs, nil
}

// FR32 packs consecutive 254-bit chunks of raw into 32-byte little-endian
// leaves. The initially zero destination extends raw with the CID's padding.
func padFR32(dst, raw []byte) {
	const leafBits = 8*nodeSize - 2
	for pos := range len(dst) / nodeSize {
		startBit := pos * leafBits
		base, shift := startBit/8, uint(startBit%8)
		if base >= len(raw) {
			break
		}
		leaf := dst[pos*nodeSize : (pos+1)*nodeSize]
		src := raw[base:min(len(raw), base+nodeSize+1)]
		if shift == 0 {
			copy(leaf, src)
		} else {
			last := min(len(src)-1, nodeSize)
			for i := range last {
				leaf[i] = src[i]>>shift | src[i+1]<<(8-shift)
			}
			if last < nodeSize {
				leaf[last] = src[last] >> shift
			}
		}
		leaf[nodeSize-1] &= 0x3f
	}
}
