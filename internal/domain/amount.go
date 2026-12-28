package domain

import (
	"errors"
	"math/big"
	"strings"
)

const WeiPerEther = "1000000000000000000"

var (
	errInvalidWei = errors.New("invalid wei amount")
	maxUint256    = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	weiPerEther   = new(big.Int).SetUint64(1_000_000_000_000_000_000)
)

// Wei is an immutable, canonical base-10 representation of an unsigned uint256.
// Keeping the value as a string prevents callers from mutating shared big.Ints.
type Wei struct{ decimal string }

func ParseWei(value string, allowZero bool) (Wei, error) {
	if value == "" || (len(value) > 1 && value[0] == '0') {
		return Wei{}, errInvalidWei
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return Wei{}, errInvalidWei
		}
	}
	n, ok := new(big.Int).SetString(value, 10)
	if !ok || n.Sign() < 0 || n.Cmp(maxUint256) > 0 || (!allowZero && n.Sign() == 0) {
		return Wei{}, errInvalidWei
	}
	return Wei{decimal: value}, nil
}

func ParseEther(value string, allowZero bool) (Wei, error) {
	if value == "" || strings.HasPrefix(value, "+") || strings.HasPrefix(value, "-") {
		return Wei{}, errInvalidWei
	}
	parts := strings.Split(value, ".")
	if len(parts) > 2 || parts[0] == "" {
		return Wei{}, errInvalidWei
	}
	whole, err := ParseDigits(parts[0])
	if err != nil {
		return Wei{}, errInvalidWei
	}
	fraction := ""
	if len(parts) == 2 {
		fraction = parts[1]
		if fraction == "" || len(fraction) > 18 || !allDigits(fraction) {
			return Wei{}, errInvalidWei
		}
	}
	fraction += strings.Repeat("0", 18-len(fraction))
	combined := new(big.Int).Mul(whole, weiPerEther)
	if fraction != "" {
		fractionInt, _ := new(big.Int).SetString(fraction, 10)
		combined.Add(combined, fractionInt)
	}
	return WeiFromBigInt(combined, allowZero)
}

func ParseDigits(value string) (*big.Int, error) {
	if value == "" || (len(value) > 1 && value[0] == '0') {
		return nil, errInvalidWei
	}
	if !allDigits(value) {
		return nil, errInvalidWei
	}
	n, ok := new(big.Int).SetString(value, 10)
	if !ok {
		return nil, errInvalidWei
	}
	return n, nil
}

func allDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func WeiFromBigInt(value *big.Int, allowZero bool) (Wei, error) {
	if value == nil || value.Sign() < 0 || value.Cmp(maxUint256) > 0 || (!allowZero && value.Sign() == 0) {
		return Wei{}, errInvalidWei
	}
	return Wei{decimal: new(big.Int).Set(value).String()}, nil
}

func (w Wei) String() string { return w.decimal }

func (w Wei) BigInt() *big.Int {
	if w.decimal == "" {
		return new(big.Int)
	}
	n, _ := new(big.Int).SetString(w.decimal, 10)
	return n
}

func (w Wei) EtherString() string {
	n := w.BigInt()
	whole, fraction := new(big.Int), new(big.Int)
	whole.QuoRem(n, weiPerEther, fraction)
	if fraction.Sign() == 0 {
		return whole.String()
	}
	frac := fraction.String()
	frac = strings.Repeat("0", 18-len(frac)) + frac
	frac = strings.TrimRight(frac, "0")
	return whole.String() + "." + frac
}

func (w Wei) IsZero() bool { return w.decimal == "0" }
