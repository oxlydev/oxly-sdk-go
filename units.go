package oxly

import (
	"math/big"
	"regexp"
	"strings"
)

var decimalRe = regexp.MustCompile(`^([0-9]+)(?:\.([0-9]+))?$`)

// ParseUnits converts "1.5" with 6 decimals to 1500000. It is exact: a value with more decimals than the token is an error.
func ParseUnits(value string, decimals int) (*big.Int, error) {
	m := decimalRe.FindStringSubmatch(strings.TrimSpace(value))
	if m == nil {
		return nil, invalid("%q is not a decimal number such as \"1.25\"", value)
	}
	frac := strings.TrimRight(m[2], "0")
	if len(frac) > decimals {
		return nil, invalid("%q has more than %d decimals", value, decimals)
	}
	out, _ := new(big.Int).SetString(m[1]+frac+strings.Repeat("0", decimals-len(frac)), 10)
	return out, nil
}

// FormatUnits converts 1500000 with 6 decimals to "1.5".
func FormatUnits(value *big.Int, decimals int) string {
	s := new(big.Int).Abs(value).String()
	if len(s) <= decimals {
		s = strings.Repeat("0", decimals+1-len(s)) + s
	}
	out := s[:len(s)-decimals]
	if frac := strings.TrimRight(s[len(s)-decimals:], "0"); frac != "" {
		out += "." + frac
	}
	if value.Sign() < 0 {
		return "-" + out
	}
	return out
}

func pow10(n int) *big.Int { return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil) }

// BidEscrow is the quote locked by a buy order, rounded up, exactly as the contracts do.
func BidEscrow(amount, price *big.Int, baseDecimals int) *big.Int {
	scale := pow10(baseDecimals)
	v := new(big.Int).Mul(amount, price)
	v.Add(v, scale).Sub(v, big.NewInt(1))
	return v.Quo(v, scale)
}

// AskValue is the quote value of a sell order, rounded down, exactly as the contracts do.
func AskValue(amount, price *big.Int, baseDecimals int) *big.Int {
	v := new(big.Int).Mul(amount, price)
	return v.Quo(v, pow10(baseDecimals))
}
