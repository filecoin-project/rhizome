// Package pgcodec installs Rhizome's PostgreSQL bindings on pgx connections.
package pgcodec

import (
	"context"
	"errors"
	"math/big"

	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// AfterConnect installs the adapter without looking up schema-specific OIDs.
func AfterConnect(_ context.Context, conn *pgx.Conn) error {
	m := conn.TypeMap()
	m.RegisterType(&pgtype.Type{Name: "numeric", OID: pgtype.NumericOID, Codec: numericCodec{}})
	m.RegisterDefaultPgType(uint256.Int{}, "numeric")
	m.RegisterDefaultPgType((*uint256.Int)(nil), "numeric")
	return nil
}

type numericCodec struct{ pgtype.NumericCodec }

func (c numericCodec) PlanEncode(m *pgtype.Map, oid uint32, format int16, value any) pgtype.EncodePlan {
	if _, ok := value.(uint256.Int); ok {
		if plan := c.NumericCodec.PlanEncode(m, oid, format, pgtype.Numeric{}); plan != nil {
			return encodeUint256{plan}
		}
	}
	return c.NumericCodec.PlanEncode(m, oid, format, value)
}

type encodeUint256 struct{ plan pgtype.EncodePlan }

func (p encodeUint256) Encode(value any, buf []byte) ([]byte, error) {
	return p.plan.Encode(pgtype.Numeric{Int: value.(uint256.Int).Big(), Valid: true}, buf)
}

func (c numericCodec) PlanScan(m *pgtype.Map, oid uint32, format int16, target any) pgtype.ScanPlan {
	if _, ok := target.(*uint256.Int); ok {
		if plan := c.NumericCodec.PlanScan(m, oid, format, (*scanUint256)(nil)); plan != nil {
			return scanUint256Plan{plan}
		}
	}
	return c.NumericCodec.PlanScan(m, oid, format, target)
}

type scanUint256Plan struct{ plan pgtype.ScanPlan }

func (p scanUint256Plan) Scan(src []byte, target any) error {
	return p.plan.Scan(src, (*scanUint256)(target.(*uint256.Int)))
}

type scanUint256 uint256.Int

func (s *scanUint256) ScanNumeric(n pgtype.Numeric) error {
	if !n.Valid || n.NaN || n.InfinityModifier != pgtype.Finite || n.Int == nil ||
		n.Int.Sign() < 0 || n.Int.BitLen() > 256 || n.Exp < 0 || n.Exp > 77 {
		return errors.New("expected an unsigned 256-bit integer")
	}
	v := n.Int
	if n.Exp > 0 && v.Sign() != 0 {
		// pgx may encode trailing zeroes in the exponent even for scale-zero columns.
		factor := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n.Exp)), nil)
		v = factor.Mul(factor, v)
	}
	value, ok := uint256.FromBig(v)
	if !ok {
		return errors.New("numeric exceeds unsigned 256-bit range")
	}
	*s = scanUint256(value)
	return nil
}
