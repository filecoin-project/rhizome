package uint256

import (
	"math/big"
	"testing"
)

func TestFromBigBoundsAndOwnership(t *testing.T) {
	limit := new(big.Int).Lsh(big.NewInt(1), 256)
	for _, n := range []*big.Int{nil, big.NewInt(-1), limit} {
		if _, ok := FromBig(n); ok {
			t.Errorf("accepted %v", n)
		}
	}
	max := new(big.Int).Sub(limit, big.NewInt(1))
	value, ok := FromBig(max)
	if !ok || value.Big().Cmp(max) != 0 {
		t.Fatalf("failed to preserve max uint256: %v", value)
	}
	copy := value
	max.SetUint64(0)
	value.Big().SetUint64(1)
	if value.IsZero() || value != copy || value.Cmp(FromUint64(1)) <= 0 {
		t.Fatalf("big.Int mutation changed or misordered the value: %v", value)
	}
	if zero, ok := FromBig(max); !ok || !zero.IsZero() {
		t.Fatalf("zero conversion: %v, %v", zero, ok)
	}
}
