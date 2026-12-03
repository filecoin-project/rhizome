package piececid_test

import (
	"encoding/hex"
	"testing"

	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
)

func TestParseBinaryRejectsOverlongPadding(t *testing.T) {
	const text = "bafkzcibcpybwiktap34inmaex4wbs6cghlq5i2j2yd2bb2zndn5ep7ralzphkdy"
	raw, err := hex.DecodeString("01559120227e03642a607ef886b004bf2c1978463ae1d4693ac0f410eb2d1b7a47fe205e5e750f")
	if err != nil {
		t.Fatal(err)
	}
	piece, err := piececid.ParseBinary(raw)
	if err != nil {
		t.Fatal(err)
	}
	if piece.String() != text || piece.Height() != 3 || piece.RawSize() != 128 || piece.Root() != [32]byte(raw[7:]) {
		t.Fatalf("incorrect PieceCID or geometry: %s, height %d, size %d, root %x", piece, piece.Height(), piece.RawSize(), piece.Root())
	}

	// 0xfe, 0x00 also encodes 126, but the verifier's binary CID must
	// spell the padding minimally just like admission's text CID.
	overlong := append([]byte{0x01, 0x55, 0x91, 0x20, 0x23, 0xfe, 0x00}, raw[6:]...)
	if _, err := piececid.ParseBinary(overlong); err == nil {
		t.Fatal("accepted an overlong binary padding varint")
	}
}
