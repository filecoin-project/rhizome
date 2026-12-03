package proving

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/filecoin-project/rhizome/internal/platform/assert"
	"github.com/filecoin-project/rhizome/internal/platform/devnetwitness"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
)

type target struct {
	Piece uint64
	Leaf  uint64
	CID   common.Hash
}

func sameTargets(a, b []target) bool { return slices.Equal(a, b) }

func validChallengeCount(count uint64) bool {
	return count > 0 && count <= 64
}

func challengeIndices(ctx context.Context, seed common.Hash, dataset, count, challengeRange uint64) []*big.Int {
	assert.That(ctx, validChallengeCount(count) && challengeRange != 0, "proof indices require a bounded challenge count and nonzero range",
		"dataset_id", dataset, "challenge_count", count, "challenge_range", challengeRange)
	// Solidity uses abi.encodePacked(uint256 seed, uint256 setId, uint64 i).
	var payload [72]byte
	copy(payload[:32], seed[:])
	binary.BigEndian.PutUint64(payload[56:64], dataset)
	rangeSize := uintArg(challengeRange)
	indices := make([]*big.Int, count)
	for i := range indices {
		binary.BigEndian.PutUint64(payload[64:], uint64(i))
		digest := crypto.Keccak256Hash(payload[:])
		n := new(big.Int).SetBytes(digest[:])
		indices[i] = n.Mod(n, rangeSize)
	}
	return indices
}

func (a *Adapter) challenge(ctx context.Context, s datasetState, dataset uint64) (common.Hash, []target, map[uint64]piececid.Piece, error) {
	seed, err := a.beacon(ctx, s.view, s.Challenge)
	if err != nil {
		return common.Hash{}, nil, nil, err
	}
	id := uintArg(dataset)
	mapping, err := readAt(ctx, a, s.view, a.cfg.Verifier, pdp.PackFindPieceIds(id, challengeIndices(ctx, seed, dataset, s.Count, s.Range)), pdp.UnpackFindPieceIds)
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
	pieces := make(map[uint64]piececid.Piece, len(byPiece))
	hashes := make([]common.Hash, len(cids))
	for pieceID, i := range byPiece {
		piece, err := piececid.ParseBinary(cids[i].Data)
		if err != nil {
			return common.Hash{}, nil, nil, fmt.Errorf("decode verifier piece %d: %w", pieceID, err)
		}
		pieces[pieceID] = piece
		hashes[i] = crypto.Keccak256Hash(piece.Bytes)
	}
	for i := range targets {
		t := &targets[i]
		piece := pieces[t.Piece]
		if t.Leaf >= piece.LeafCount() {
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

const proofPreflightReserve = 500 * time.Millisecond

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
	witnessCtx := ctx
	var cancel context.CancelFunc
	// All piece reads share a deadline that leaves time for pinned preflight.
	if deadline, ok := ctx.Deadline(); ok {
		witnessCtx, cancel = context.WithDeadline(ctx, deadline.Add(-proofPreflightReserve))
	}
	proofs, err := collect(witnessCtx, source, targets, pieces)
	if cancel != nil {
		cancel()
	}
	if err != nil {
		return nil, err
	}
	data := pdp.PackProvePossession(uintArg(e.Dataset), proofs)
	e.Seed, e.Targets = seed, targets
	return a.preflight(ctx, Prove, e, s.view, data, fee)
}

func collect(ctx context.Context, source Source, targets []target, pieces map[uint64]piececid.Piece) ([]contractevents.IPDPTypesProof, error) {
	// Deduplicate leaf requests by verifier piece, and preserve the original
	// ordered (including repeated) verifier slots when assembling calldata.
	type group struct {
		id     uint64
		leaves []uint64
		proofs []devnetwitness.Proof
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
		piece, ok := pieces[g.id]
		assert.That(ctx, ok, "witness group has a parsed challenge piece", "piece_id", g.id)
		resp, err := source(ctx, g.id, piece, g.leaves)
		if err != nil {
			return nil, fmt.Errorf("resolve witnesses for piece %d: %w", g.id, err)
		}
		if len(resp) != len(g.leaves) {
			return nil, fmt.Errorf("wrong witness count for piece %d", g.id)
		}
		for j := range resp {
			if !resp[j].Verify(piece, g.leaves[j]) {
				return nil, fmt.Errorf("invalid witness for piece %d leaf %d", g.id, g.leaves[j])
			}
		}
		g.proofs = resp
	}
	out := make([]contractevents.IPDPTypesProof, len(bindings))
	for i, b := range bindings {
		t := targets[i]
		assert.That(ctx, b.group >= 0 && b.group < len(groups), "proof slot selects a collected witness group",
			"slot", i, "piece_id", t.Piece)
		g := &groups[b.group]
		// Provider responses were verified in group order. Verify the inverse
		// mapping before copying them into the verifier's original slots.
		assert.That(ctx, g.id == t.Piece && b.leaf >= 0 && b.leaf < len(g.proofs) && g.leaves[b.leaf] == t.Leaf,
			"proof slot selects the verified witness for its exact piece and leaf",
			"slot", i, "piece_id", t.Piece, "leaf", t.Leaf)
		p := g.proofs[b.leaf]
		out[i] = contractevents.IPDPTypesProof{Leaf: p.Leaf, Proof: p.Siblings}
	}
	return out, nil
}
