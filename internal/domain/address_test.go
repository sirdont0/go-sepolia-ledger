package domain

import (
	"strings"
	"testing"
)

func TestParseAddress(t *testing.T) {
	valid := "0x0000000000000000000000000000000000000001"
	address, err := ParseAddress(valid)
	if err != nil || address.String() != "0x0000000000000000000000000000000000000001" {
		t.Fatalf("ParseAddress: %v, %v", address, err)
	}
	for _, input := range []string{"", "0x1", "0000000000000000000000000000000000000001", "0x0000000000000000000000000000000000000000", "0x00000000000000000000000000000000000000zz"} {
		if _, err := ParseAddress(input); err == nil {
			t.Errorf("ParseAddress(%q) unexpectedly succeeded", input)
		}
	}
}

func TestChecksumAndStrictHash(t *testing.T) {
	const lower = "0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaed"
	const checksum = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	for _, value := range []string{lower, checksum, "0x" + strings.ToUpper(lower[2:])} {
		got, err := ParseAddress(value)
		if err != nil || got.String() != checksum {
			t.Fatalf("valid address %q rejected: %v", value, err)
		}
	}
	for _, value := range []string{"0x5aAeb6053f3E94C9b9A09f33669435E7Ef1BeAed", lower + "0", " " + lower, "0X" + lower[2:]} {
		if _, err := ParseAddress(value); err == nil {
			t.Fatalf("invalid address accepted: %s", value)
		}
	}
	valid := "0x" + strings.Repeat("aB", 32)
	hash, err := ParseHash(valid)
	if err != nil || hash.String() != strings.ToLower(valid) {
		t.Fatalf("hash: %v", err)
	}
	for _, value := range []string{"", "0x1", valid[2:], valid + "0", "0x" + strings.Repeat("z", 64), " " + valid} {
		if _, err := ParseHash(value); err == nil {
			t.Fatalf("invalid hash accepted: %q", value)
		}
	}
}
