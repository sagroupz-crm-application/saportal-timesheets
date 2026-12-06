// Timesheets service: hours per project per day, weekly submission and
// manager approval.
// Standalone microservice — build & host independently.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"time"

	"timesheets/config"
	"timesheets/handler"
	"timesheets/routes"
	"timesheets/services"
)

func main() {
	cfg := config.Load("timesheets")
	ctx := context.Background()

	pool, err := services.Connect(ctx, cfg.DataServiceURL, cfg.InternalToken)
	if err != nil {
		slog.Error("dataservice connect failed", "err", err)
		os.Exit(1)
	}
	defer pool.Close()

	jwtm := services.NewManager(cfg.JWTSecret, cfg.JWTAccessTTL, cfg.JWTRefreshTTL)
	h := &handler.Handler{DB: pool}

	srv := &http.Server{
		Addr:              cfg.Addr(),
		Handler:           routes.New(h, jwtm),
		ReadHeaderTimeout: 5 * time.Second,
	}
	slog.Info("timesheets listening", "addr", cfg.Addr())
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("serve failed", "err", err)
		os.Exit(1)
	}
}
