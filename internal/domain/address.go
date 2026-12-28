package domain

import (
	"encoding/hex"
	"errors"
	"strings"

	"github.com/ethereum/go-ethereum/common"
)

var errInvalidAddress = errors.New("invalid Ethereum address")

type Address [20]byte

type Hash [32]byte

func ParseAddress(value string) (Address, error) {
	var out Address
	if len(value) != 42 || !strings.HasPrefix(value, "0x") {
		return out, errInvalidAddress
	}
	raw, err := hex.DecodeString(value[2:])
	if err != nil || len(raw) != len(out) {
		return out, errInvalidAddress
	}
	copy(out[:], raw)
	if hasMixedHexCase(value[2:]) && common.BytesToAddress(out[:]).Hex() != value {
		return Address{}, errInvalidAddress
	}
	if out.IsZero() {
		return Address{}, errInvalidAddress
	}
	return out, nil
}

func (a Address) String() string { return common.BytesToAddress(a[:]).Hex() }
func (a Address) Bytes() []byte  { return append([]byte(nil), a[:]...) }
func (a Address) IsZero() bool   { return a == Address{} }

func ParseHash(value string) (Hash, error) {
	var out Hash
	if len(value) != 66 || !strings.HasPrefix(value, "0x") {
		return out, errors.New("invalid transaction hash")
	}
	raw, err := hex.DecodeString(value[2:])
	if err != nil || len(raw) != len(out) {
		return out, errors.New("invalid transaction hash")
	}
	copy(out[:], raw)
	return out, nil
}

func (h Hash) String() string { return "0x" + hex.EncodeToString(h[:]) }
func (h Hash) Bytes() []byte  { return append([]byte(nil), h[:]...) }

func hasMixedHexCase(value string) bool {
	var lower, upper bool
	for _, r := range value {
		if r >= 'a' && r <= 'f' {
			lower = true
		}
		if r >= 'A' && r <= 'F' {
			upper = true
		}
	}
	return lower && upper
}
