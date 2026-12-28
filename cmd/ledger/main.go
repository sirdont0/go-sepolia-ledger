package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sirdont0/sepolia-ledger/internal/chain"
	"github.com/sirdont0/sepolia-ledger/internal/config"
	"github.com/sirdont0/sepolia-ledger/internal/httpapi"
	"github.com/sirdont0/sepolia-ledger/internal/postgres"
	"github.com/sirdont0/sepolia-ledger/internal/scanner"
)

func main() {
	if err := run(); err != nil {
		slog.Error("ledger stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.ScannerDSN == "" || cfg.APIDSN == "" {
		return errors.New("DATABASE_SCANNER_URL and DATABASE_API_URL are required for the ledger service")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	scannerPool, err := postgres.OpenPool(ctx, cfg.ScannerDSN, "sepolia-ledger-scanner", 2)
	if err != nil {
		return err
	}
	defer scannerPool.Close()
	apiPool, err := postgres.OpenPool(ctx, cfg.APIDSN, "sepolia-ledger-api", 5)
	if err != nil {
		return err
	}
	defer apiPool.Close()

	dialCtx, cancelDial := context.WithTimeout(ctx, cfg.RequestTimeout)
	endpointA, err := chain.DialEndpoint(dialCtx, "rpc-a", cfg.RPCURLA, cfg.RequestTimeout, cfg.MaxResponseBytes)
	if err != nil {
		cancelDial()
		return err
	}
	endpointB, err := chain.DialEndpoint(dialCtx, "rpc-b", cfg.RPCURLB, cfg.RequestTimeout, cfg.MaxResponseBytes)
	cancelDial()
	if err != nil {
		endpointA.Close()
		return err
	}
	chainClient := chain.NewClientSet(endpointA, endpointB, cfg.Receiver)
	defer chainClient.Close()

	apiServer, err := httpapi.New(postgres.NewAPIRepository(apiPool), chainClient, cfg.ListenAddr, logger)
	if err != nil {
		return err
	}
	var processReady atomic.Bool
	apiServer.SetProcessReadyCheck(processReady.Load)
	httpServer := apiServer.HTTPServer(cfg.ListenAddr)
	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return err
	}
	serverErrors := make(chan error, 1)
	go func() {
		logger.Info("HTTP server listening", "address", cfg.ListenAddr)
		serverErrors <- httpServer.Serve(listener)
	}()

	scannerService := scanner.New(chainClient, postgres.NewScannerRepository(scannerPool), cfg.Receiver, cfg.PollInterval, logger)
	scannerService.SetReadinessCallback(processReady.Store)
	scannerErrors := make(chan error, 1)
	go func() { scannerErrors <- scannerService.Run(ctx) }()

	var scannerErrorChannel <-chan error = scannerErrors
	select {
	case err := <-serverErrors:
		if !errors.Is(err, http.ErrServerClosed) {
			stop()
			return err
		}
	case err := <-scannerErrorChannel:
		if err != nil {
			logger.Error("scanner stopped; HTTP remains available for inspection", "error", err)
			statusCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if statusErr := postgres.NewScannerRepository(scannerPool).SetStatus(statusCtx, "DEGRADED"); statusErr != nil {
				logger.Error("could not mark stopped scanner degraded", "error", statusErr)
			}
			cancel()
		}
		scannerErrorChannel = nil
		select {
		case serverErr := <-serverErrors:
			if !errors.Is(serverErr, http.ErrServerClosed) {
				stop()
				return serverErr
			}
		case <-ctx.Done():
		}
	case <-ctx.Done():
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		_ = httpServer.Close()
		return err
	}
	return nil
}
