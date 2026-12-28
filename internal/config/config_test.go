package config

import "testing"

func setRequiredEnv(t *testing.T) {
	t.Helper()
	t.Setenv("LEDGER_RECEIVER", "0x0000000000000000000000000000000000000001")
	t.Setenv("DATABASE_SCANNER_URL", "postgres://scanner:secret@127.0.0.1:5432/ledger?sslmode=disable")
	t.Setenv("DATABASE_API_URL", "postgres://api:secret@127.0.0.1:5432/ledger?sslmode=disable")
	t.Setenv("DATABASE_MIGRATOR_URL", "postgres://migrator:secret@127.0.0.1:5432/ledger?sslmode=disable")
	t.Setenv("LEDGER_RPC_URL_A", DefaultRPCURLA)
	t.Setenv("LEDGER_RPC_URL_B", DefaultRPCURLB)
	t.Setenv("LEDGER_LISTEN_ADDR", "127.0.0.1:8080")
	t.Setenv("LEDGER_POLL_INTERVAL", "10s")
	t.Setenv("LEDGER_RPC_TIMEOUT", "10s")
}

func TestLoadValidConfiguration(t *testing.T) {
	setRequiredEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Receiver.String() != "0x0000000000000000000000000000000000000001" || cfg.ListenAddr != "127.0.0.1:8080" || cfg.RPCURLB != "https://sepolia.gateway.tenderly.co" {
		t.Fatalf("unexpected config: %#v", cfg)
	}
}

func TestLoadAcceptsAllowlistedSecondaryRPCProviders(t *testing.T) {
	for _, endpoint := range []string{"https://sepolia.gateway.tenderly.co", "https://sepolia.drpc.org"} {
		t.Run(endpoint, func(t *testing.T) {
			setRequiredEnv(t)
			t.Setenv("LEDGER_RPC_URL_B", endpoint)
			if _, err := Load(); err != nil {
				t.Fatalf("allowlisted secondary RPC rejected: %v", err)
			}
		})
	}
}

func TestLoadRejectsNonAllowlistedRPCAndPublicListener(t *testing.T) {
	setRequiredEnv(t)
	t.Setenv("LEDGER_RPC_URL_A", "https://attacker.example")
	if _, err := Load(); err == nil {
		t.Fatal("non-allowlisted RPC endpoint accepted")
	}
	setRequiredEnv(t)
	t.Setenv("LEDGER_LISTEN_ADDR", "0.0.0.0:8080")
	if _, err := Load(); err == nil {
		t.Fatal("public listener accepted")
	}
}

func TestLoadRejectsSameRPCProviderAndInvalidIntervals(t *testing.T) {
	setRequiredEnv(t)
	t.Setenv("LEDGER_RPC_URL_B", DefaultRPCURLA)
	if _, err := Load(); err == nil {
		t.Fatal("duplicate RPC provider accepted")
	}
	t.Setenv("LEDGER_RPC_URL_B", DefaultRPCURLA+":443")
	if _, err := Load(); err == nil {
		t.Fatal("duplicate RPC provider with explicit default port accepted")
	}
	setRequiredEnv(t)
	t.Setenv("LEDGER_POLL_INTERVAL", "100ms")
	if _, err := Load(); err == nil {
		t.Fatal("poll interval below minimum accepted")
	}
}
