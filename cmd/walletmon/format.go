package main

import (
	"math/big"
	"strings"
)

// formatUnits renders a base-units integer (e.g. wei) as a decimal string with
// the given number of fractional digits, using only integer math so there is no
// float rounding — important when reporting balances.
//
//	formatUnits(1_500_000_000_000_000_000, 18) == "1.5"
//	formatUnits(1_000_000_000_000_000_000, 18) == "1"
//	formatUnits(0, 18)                          == "0"
func formatUnits(value *big.Int, decimals int) string {
	if value == nil {
		return "0"
	}
	if decimals <= 0 {
		return value.String()
	}

	neg := value.Sign() < 0
	abs := new(big.Int).Abs(value)

	base := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	intPart, frac := new(big.Int).QuoRem(abs, base, new(big.Int))

	out := intPart.String()
	if frac.Sign() != 0 {
		// Left-pad the fraction to `decimals` digits, then trim trailing zeros.
		fracStr := frac.String()
		if pad := decimals - len(fracStr); pad > 0 {
			fracStr = strings.Repeat("0", pad) + fracStr
		}
		fracStr = strings.TrimRight(fracStr, "0")
		out += "." + fracStr
	}
	if neg {
		out = "-" + out
	}
	return out
}

// signedDelta formats (newV - oldV) with an explicit sign, so logs read like
// "+0.25" or "-1.0". A nil old or new value is treated as zero.
func signedDelta(oldV, newV *big.Int, decimals int) string {
	if oldV == nil {
		oldV = big.NewInt(0)
	}
	if newV == nil {
		newV = big.NewInt(0)
	}
	diff := new(big.Int).Sub(newV, oldV)
	s := formatUnits(diff, decimals)
	if diff.Sign() > 0 {
		return "+" + s // negatives already carry '-', zero stays "0"
	}
	return s
}
