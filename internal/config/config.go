package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/sirdont0/sepolia-ledger/internal/domain"
)

const (
	DefaultRPCURLA = "https://ethereum-sepolia-rpc.publicnode.com"
	DefaultRPCURLB = "https://sepolia.gateway.tenderly.co"
)

type Config struct {
	Receiver         domain.Address
	RPCURLA          string
	RPCURLB          string
	ScannerDSN       string
	APIDSN           string
	ReconcileDSN     string
	MigratorDSN      string
	ListenAddr       string
	ContainerMode    bool
	PollInterval     time.Duration
	RequestTimeout   time.Duration
	MaxResponseBytes int64
}

func Load() (Config, error) {
	var cfg Config
	var err error

	receiver, ok := os.LookupEnv("LEDGER_RECEIVER")
	if !ok || receiver == "" {
		return cfg, errors.New("LEDGER_RECEIVER is required")
	}
	cfg.Receiver, err = domain.ParseAddress(receiver)
	if err != nil {
		return cfg, fmt.Errorf("LEDGER_RECEIVER: %w", err)
	}

	cfg.RPCURLA = envOr("LEDGER_RPC_URL_A", DefaultRPCURLA)
	cfg.RPCURLB = envOr("LEDGER_RPC_URL_B", DefaultRPCURLB)
	if err := validateRPCURL(cfg.RPCURLA); err != nil {
		return cfg, fmt.Errorf("LEDGER_RPC_URL_A: %w", err)
	}
	if err := validateRPCURL(cfg.RPCURLB); err != nil {
		return cfg, fmt.Errorf("LEDGER_RPC_URL_B: %w", err)
	}
	// Both URLs have already passed the strict allowlist. Compare hosts rather
	// than raw URLs so an explicit default :443 cannot impersonate a second provider.
	a, _ := url.Parse(cfg.RPCURLA)
	b, _ := url.Parse(cfg.RPCURLB)
	if a.Hostname() == b.Hostname() {
		return cfg, errors.New("RPC endpoints must be distinct")
	}

	cfg.ScannerDSN = os.Getenv("DATABASE_SCANNER_URL")
	cfg.APIDSN = os.Getenv("DATABASE_API_URL")
	cfg.ReconcileDSN = os.Getenv("DATABASE_RECONCILE_URL")
	cfg.MigratorDSN = os.Getenv("DATABASE_MIGRATOR_URL")
	cfg.ListenAddr = envOr("LEDGER_LISTEN_ADDR", "127.0.0.1:8080")
	cfg.ContainerMode = os.Getenv("LEDGER_CONTAINER_MODE") == "true"
	if value := os.Getenv("LEDGER_CONTAINER_MODE"); value != "" && value != "true" && value != "false" {
		return cfg, errors.New("LEDGER_CONTAINER_MODE must be true or false")
	}
	if err := validateListener(cfg.ListenAddr, cfg.ContainerMode); err != nil {
		return cfg, fmt.Errorf("LEDGER_LISTEN_ADDR: %w", err)
	}
	cfg.PollInterval, err = durationEnv("LEDGER_POLL_INTERVAL", 10*time.Second)
	if err != nil || cfg.PollInterval < time.Second || cfg.PollInterval > time.Minute {
		return cfg, errors.New("LEDGER_POLL_INTERVAL must be between 1s and 1m")
	}
	cfg.RequestTimeout, err = durationEnv("LEDGER_RPC_TIMEOUT", 10*time.Second)
	if err != nil || cfg.RequestTimeout < time.Second || cfg.RequestTimeout > 30*time.Second {
		return cfg, errors.New("LEDGER_RPC_TIMEOUT must be between 1s and 30s")
	}
	cfg.MaxResponseBytes = 32 << 20
	return cfg, nil
}

func validateRPCURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" {
		return errors.New("must be an allowlisted HTTPS endpoint without credentials or custom path")
	}
	switch u.Hostname() {
	case "ethereum-sepolia-rpc.publicnode.com", "sepolia.drpc.org", "sepolia.gateway.tenderly.co":
		if u.Port() != "" && u.Port() != "443" {
			return errors.New("non-standard RPC port is not allowed")
		}
		return nil
	default:
		return errors.New("host is not in the Sepolia RPC allowlist")
	}
}

func validateListener(address string, allowContainer bool) error {
	if address == "" {
		return errors.New("empty address")
	}
	host, port, err := netSplitHostPort(address)
	if err != nil {
		return err
	}
	if host != "127.0.0.1" && !(allowContainer && host == "0.0.0.0") {
		return errors.New("listener must bind to 127.0.0.1 (or 0.0.0.0 inside the loopback-published container)")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return errors.New("invalid TCP port")
	}
	return nil
}

var netSplitHostPort = func(address string) (string, string, error) {
	return net.SplitHostPort(address)
}

func durationEnv(name string, fallback time.Duration) (time.Duration, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	return time.ParseDuration(value)
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
