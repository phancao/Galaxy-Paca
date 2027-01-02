// Command api is the entry point for the Paca API service.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Paca-AI/api/internal/bootstrap"
	"github.com/Paca-AI/api/internal/config"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	// "api plugins check" shows which plugins this version would load, and stops.
	if len(os.Args) == 3 && os.Args[1] == "plugins" && os.Args[2] == "check" {
		if err := bootstrap.CheckPlugins(context.Background(), cfg, os.Stdout); err != nil {
			log.Fatalf("plugins check: %v", err)
		}
		return
	}

	// "api accounts check" counts the accounts that hold a password, and stops.
	if len(os.Args) == 3 && os.Args[1] == "accounts" && os.Args[2] == "check" {
		if err := bootstrap.CheckAccounts(context.Background(), cfg, os.Stdout); err != nil {
			log.Fatalf("accounts check: %v", err)
		}
		return
	}

	// "api accounts rotate-admin" shows what giving each tenant's first
	// administrator a new password would do, and stops. Only with "--apply
	// <tenant> <directory>" does it change anything, in that one tenant.
	if len(os.Args) >= 3 && os.Args[1] == "accounts" && os.Args[2] == "rotate-admin" {
		if err := bootstrap.RotateAdminCommand(context.Background(), cfg, os.Args[3:], os.Stdout); err != nil {
			log.Fatalf("accounts rotate-admin: %v", err)
		}
		return
	}

	app, err := bootstrap.New(cfg)
	if err != nil {
		log.Fatalf("bootstrap: %v", err)
	}

	// Run server in a goroutine so we can listen for shutdown signals.
	serverErr := make(chan error, 1)
	go func() {
		serverErr <- app.Run()
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-serverErr:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server error: %v", err)
		}
	case sig := <-quit:
		log.Printf("received signal %s — shutting down", sig)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		shutdownErr := app.Shutdown(ctx)
		cancel()
		if shutdownErr != nil {
			log.Fatalf("shutdown error: %v", shutdownErr)
		}
	}
}
