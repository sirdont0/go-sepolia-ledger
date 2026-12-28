package domain

import (
	"math/big"
	"testing"
)

func TestParseEtherExact(t *testing.T) {
	for input, want := range map[string]string{
		"0.01": "10000000000000000",
		"0.02": "20000000000000000",
		"0.03": "30000000000000000",
		"1":    "1000000000000000000",
		"1.5":  "1500000000000000000",
	} {
		got, err := ParseEther(input, false)
		if err != nil || got.String() != want {
			t.Fatalf("ParseEther(%q) = %q, %v; want %q", input, got.String(), err, want)
		}
	}
}

func TestParseWeiRejectsInvalidAndOverflow(t *testing.T) {
	for _, input := range []string{"", "00", "01", "-1", "+1", "1.0", "1e18", "NaN", " 1", "1 "} {
		if _, err := ParseWei(input, true); err == nil {
			t.Errorf("ParseWei(%q) unexpectedly succeeded", input)
		}
	}
	max := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	if _, err := ParseWei(max.String(), false); err != nil {
		t.Fatalf("uint256 max rejected: %v", err)
	}
	if _, err := ParseWei(new(big.Int).Add(max, big.NewInt(1)).String(), false); err == nil {
		t.Fatal("uint256 max+1 accepted")
	}
}

func TestWeiCopiesBigInt(t *testing.T) {
	input := big.NewInt(123)
	amount, err := WeiFromBigInt(input, false)
	if err != nil {
		t.Fatal(err)
	}
	input.SetInt64(999)
	copy := amount.BigInt()
	copy.SetInt64(777)
	if amount.String() != "123" {
		t.Fatalf("amount mutated through alias: %s", amount.String())
	}
}

func TestEtherString(t *testing.T) {
	for wei, want := range map[string]string{"0": "0", "10000000000000000": "0.01", "1500000000000000000": "1.5", "1000000000000000001": "1.000000000000000001"} {
		amount, err := ParseWei(wei, true)
		if err != nil {
			t.Fatal(err)
		}
		if got := amount.EtherString(); got != want {
			t.Errorf("EtherString(%s) = %s, want %s", wei, got, want)
		}
	}
}

func FuzzWeiRoundTrip(f *testing.F) {
	for _, s := range []string{"0", "1", "10000000000000000", "20000000000000000", "NaN", "-1", "01", "1e18", maxUint256.String()} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		if len(input) > 256 {
			return
		}
		amount, err := ParseWei(input, true)
		if err != nil {
			return
		}
		if amount.String() != input || amount.BigInt().Sign() < 0 || amount.BigInt().BitLen() > 256 {
			t.Fatal("noncanonical or out-of-range parsed value")
		}
		roundtrip, err := ParseEther(amount.EtherString(), true)
		if err != nil || roundtrip != amount {
			t.Fatalf("wei/ETH round trip failed: %v", err)
		}
	})
}
