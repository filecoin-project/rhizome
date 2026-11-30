// Package witness builds PDP witnesses from small raw pieces on the devnet.
package witness

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/filecoin-project/rhizome/internal/evm"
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

// Fetch retrieves an entire raw piece from the configured direct resource URL,
// using ctx for the deadline, then verifies it and builds proofs in input order.
func Fetch(ctx context.Context, resourceURL, pieceCID string, positions []uint64) ([]Proof, error) {
	piece, height, err := geometry(pieceCID, positions)
	if err != nil {
		return nil, err
	}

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
	if resp.ContentLength >= 0 && resp.ContentLength != piece.RawSize {
		return nil, fmt.Errorf("full-piece Content-Length is %d bytes, want %d", resp.ContentLength, piece.RawSize)
	}

	raw := make([]byte, piece.RawSize)
	if n, err := io.ReadFull(resp.Body, raw); err != nil {
		return nil, fmt.Errorf("reading full piece (%d of %d bytes): %w", n, piece.RawSize, err)
	}
	if resp.ContentLength < 0 {
		// Limit an unknown-length response to the signed size plus an EOF probe.
		var extra [1]byte
		if _, err := io.ReadFull(resp.Body, extra[:]); err != io.EOF {
			if err != nil {
				return nil, fmt.Errorf("checking end of full piece: %w", err)
			}
			return nil, fmt.Errorf("full-piece response exceeds the expected %d bytes", piece.RawSize)
		}
	}
	return build(piece, height, raw, positions)
}

// Build verifies raw against pieceCID and returns proofs for piece-relative FR32
// leaf positions, in input order. The tree is zero-filled to the CID's height.
func Build(pieceCID string, raw []byte, positions []uint64) ([]Proof, error) {
	piece, height, err := geometry(pieceCID, positions)
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) != piece.RawSize {
		return nil, fmt.Errorf("raw piece is %d bytes, want %d", len(raw), piece.RawSize)
	}
	return build(piece, height, raw, positions)
}

const nodeSize = sha256.Size

func geometry(pieceCID string, positions []uint64) (evm.Piece, int, error) {
	piece, err := evm.DecodePieceCID(pieceCID)
	if err != nil {
		return evm.Piece{}, 0, err
	}
	if piece.RawSize > MaxRawSize {
		return evm.Piece{}, 0, fmt.Errorf("raw piece is %d bytes, full-piece witness limit is %d", piece.RawSize, MaxRawSize)
	}
	height := int(piece.Bytes[len(piece.Bytes)-nodeSize-1])
	leaves := uint64(1) << height
	for _, pos := range positions {
		if pos >= leaves {
			return evm.Piece{}, 0, fmt.Errorf("FR32 leaf index %d is outside the %d-leaf piece", pos, leaves)
		}
	}
	return piece, height, nil
}

func build(piece evm.Piece, height int, raw []byte, positions []uint64) ([]Proof, error) {
	leaves := 1 << height
	// Store the tree as a binary heap, so children are adjacent for hashing.
	tree := make([]byte, 2*leaves*nodeSize)
	padFR32(tree[leaves*nodeSize:], raw)
	for i := leaves - 1; i > 0; i-- {
		off := 2 * i * nodeSize
		sum := sha256.Sum256(tree[off : off+2*nodeSize])
		sum[nodeSize-1] &= 0x3f
		copy(tree[i*nodeSize:], sum[:])
	}
	digest := [nodeSize]byte(piece.Bytes[len(piece.Bytes)-nodeSize:])
	if [nodeSize]byte(tree[nodeSize:]) != digest {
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
