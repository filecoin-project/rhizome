package proving

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/filecoin-project/rhizome/internal/contractevents"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/witness"
)

type target struct {
	Piece uint64
	Leaf  uint64
	CID   common.Hash
}

func sameTargets(a, b []target) bool { return slices.Equal(a, b) }

func challengeIndices(seed common.Hash, dataset, count, leaves uint64) []*big.Int {
	// Solidity uses abi.encodePacked(uint256 seed, uint256 setId, uint64 i).
	var payload [72]byte
	copy(payload[:32], seed[:])
	binary.BigEndian.PutUint64(payload[56:64], dataset)
	rangeSize := uintArg(leaves)
	indices := make([]*big.Int, count)
	for i := range indices {
		binary.BigEndian.PutUint64(payload[64:], uint64(i))
		digest := crypto.Keccak256Hash(payload[:])
		n := new(big.Int).SetBytes(digest[:])
		indices[i] = n.Mod(n, rangeSize)
	}
	return indices
}

func (a *Adapter) challenge(ctx context.Context, s datasetState, dataset uint64) (common.Hash, []target, map[uint64]evm.Piece, error) {
	seed, err := a.beacon(ctx, s.view, s.Challenge)
	if err != nil {
		return common.Hash{}, nil, nil, err
	}
	id := uintArg(dataset)
	mapping, err := readAt(ctx, a, s.view, a.cfg.Verifier, pdp.PackFindPieceIds(id, challengeIndices(seed, dataset, s.Count, s.Range)), pdp.UnpackFindPieceIds)
	if err != nil {
		return common.Hash{}, nil, nil, err
	}
	if uint64(len(mapping)) != s.Count {
		return common.Hash{}, nil, nil, errors.New("verifier returned the wrong number of challenge targets")
	}
	targets := make([]target, len(mapping))
	for i, m := range mapping {
		piece, err := uintValue(m.PieceId, "challenge piece ID")
		if err != nil {
			return common.Hash{}, nil, nil, err
		}
		leaf, err := uintValue(m.Offset, "challenge piece offset")
		if err != nil {
			return common.Hash{}, nil, nil, err
		}
		targets[i] = target{Piece: piece, Leaf: leaf}
	}
	reads, cids, byPiece := a.pieceReads(nil, id, targets)
	if err := a.readAll(ctx, s.view, reads); err != nil {
		return common.Hash{}, nil, nil, err
	}
	pieces := make(map[uint64]evm.Piece, len(byPiece))
	hashes := make([]common.Hash, len(cids))
	for pieceID, i := range byPiece {
		piece, err := decodeCID(cids[i].Data)
		if err != nil {
			return common.Hash{}, nil, nil, fmt.Errorf("decode verifier piece %d: %w", pieceID, err)
		}
		pieces[pieceID] = piece
		hashes[i] = crypto.Keccak256Hash(piece.Bytes)
	}
	for i := range targets {
		t := &targets[i]
		piece := pieces[t.Piece]
		if t.Leaf >= uint64(1)<<piece.Bytes[len(piece.Bytes)-33] {
			return common.Hash{}, nil, nil, errors.New("verifier challenge offset is outside its piece")
		}
		t.CID = hashes[byPiece[t.Piece]]
	}
	return seed, targets, pieces, nil
}

func (a *Adapter) pieceReads(reads []readRequest, dataset *big.Int, targets []target) ([]readRequest, []contractevents.CidsCid, map[uint64]int) {
	byPiece := make(map[uint64]int, len(targets))
	cids := make([]contractevents.CidsCid, len(targets))
	for _, t := range targets {
		if _, ok := byPiece[t.Piece]; !ok {
			i := len(byPiece)
			byPiece[t.Piece] = i
			reads = append(reads, readInto(a.cfg.Verifier, pdp.PackGetPieceCid(dataset, uintArg(t.Piece)), pdp.UnpackGetPieceCid, &cids[i]))
		}
	}
	return reads, cids[:len(byPiece)], byPiece
}

func (a *Adapter) planProof(ctx context.Context, s datasetState, e expected, source Source) (*Action, error) {
	if source == nil {
		return nil, errors.New("no authorized witness source resolver")
	}
	seed, targets, pieces, err := a.challenge(ctx, s, e.Dataset)
	if err != nil {
		return nil, err
	}
	fee, err := a.proofFee(ctx, s.view, e.Dataset)
	if err != nil {
		return nil, err
	}
	proofs, err := collect(ctx, source, targets, pieces)
	if err != nil {
		return nil, err
	}
	data := pdp.PackProvePossession(uintArg(e.Dataset), proofs)
	e.Seed, e.Targets = seed, targets
	return a.preflight(ctx, Prove, e, s.view, data, fee)
}

func collect(ctx context.Context, source Source, targets []target, pieces map[uint64]evm.Piece) ([]contractevents.IPDPTypesProof, error) {
	// Deduplicate leaf requests by verifier piece, and preserve the original
	// ordered (including repeated) verifier slots when assembling calldata.
	type group struct {
		id     uint64
		leaves []uint64
		proofs []witness.Proof
	}
	type binding struct{ group, leaf int }
	bindings := make([]binding, len(targets))
	byPiece := make(map[uint64]int, len(pieces))
	groups := make([]group, 0, len(pieces))
	for i, t := range targets {
		g, exists := byPiece[t.Piece]
		if !exists {
			g = len(groups)
			byPiece[t.Piece] = g
			groups = append(groups, group{id: t.Piece})
		}
		leaf := slices.Index(groups[g].leaves, t.Leaf)
		if leaf == -1 {
			leaf = len(groups[g].leaves)
			groups[g].leaves = append(groups[g].leaves, t.Leaf)
		}
		bindings[i] = binding{group: g, leaf: leaf}
	}
	for i := range groups {
		g := &groups[i]
		piece := pieces[g.id]
		resp, err := source(ctx, g.id, piece, g.leaves)
		if err != nil {
			return nil, fmt.Errorf("resolve witnesses for piece %d: %w", g.id, err)
		}
		if len(resp) != len(g.leaves) {
			return nil, fmt.Errorf("wrong witness count for piece %d", g.id)
		}
		for j := range resp {
			if !verifyBranch(piece, g.leaves[j], resp[j]) {
				return nil, fmt.Errorf("invalid witness for piece %d leaf %d", g.id, g.leaves[j])
			}
		}
		g.proofs = resp
	}
	out := make([]contractevents.IPDPTypesProof, len(bindings))
	for i, b := range bindings {
		p := groups[b.group].proofs[b.leaf]
		out[i] = contractevents.IPDPTypesProof{Leaf: p.Leaf, Proof: p.Siblings}
	}
	return out, nil
}

func verifyBranch(piece evm.Piece, position uint64, proof witness.Proof) bool {
	height := int(piece.Bytes[len(piece.Bytes)-33])
	if len(proof.Siblings) != height || position >= uint64(1)<<height {
		return false
	}
	var pair [64]byte
	node := proof.Leaf
	for _, sibling := range proof.Siblings {
		left, right := node, sibling
		if position&1 != 0 {
			left, right = right, left
		}
		copy(pair[:32], left[:])
		copy(pair[32:], right[:])
		node = sha256.Sum256(pair[:])
		node[31] &= 0x3f
		position >>= 1
	}
	return node == [32]byte(piece.Bytes[len(piece.Bytes)-32:])
}
