package postgres

import (
	"fmt"
	"math"
	"math/big"

	"github.com/jackc/pgx/v5/pgtype"
)

// NumericFromUint64 binds an unsigned integer without narrowing it to bigint.
func NumericFromUint64(v uint64) pgtype.Numeric {
	return pgtype.Numeric{Int: new(big.Int).SetUint64(v), Valid: true}
}

// NumericToUint64 decodes a non-NULL numeric with scale zero. The pgx binary
// codec can put trailing zeroes in Exp instead of Int, even for these columns.
func NumericToUint64(n pgtype.Numeric) (uint64, error) {
	if !n.Valid || n.Int == nil || !n.Int.IsUint64() || n.Exp < 0 {
		return 0, fmt.Errorf("expected an unsigned 64-bit integer")
	}
	v := n.Int.Uint64()
	if v == 0 {
		return 0, nil
	}
	for range n.Exp {
		if v > math.MaxUint64/10 {
			return 0, fmt.Errorf("numeric exceeds unsigned 64-bit range")
		}
		v *= 10
	}
	return v, nil
}
