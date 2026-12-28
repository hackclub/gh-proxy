package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // embed the IANA database so LoadLocation works on any base image

	"gh-proxy/internal/config"
	"gh-proxy/internal/db"
	"gh-proxy/internal/server"
)

func main() {
	cfg := config.Load()

	pool, err := db.Connect(context.Background(), cfg)
	if err != nil {
		log.Fatalf("db connect: %v", err)
	}
	defer pool.Close()

	if err := db.Migrate(context.Background(), pool); err != nil {
		log.Fatalf("db migrate: %v", err)
	}

	srv := server.New(pool, cfg)

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)

	httpServer := &http.Server{
		Addr:              ":8080",
		Handler:           srv.Router,
		Protocols:         protocols,
		ReadHeaderTimeout: 5 * time.Second,   // Faster header reading
		ReadTimeout:       15 * time.Second,  // Faster read timeout
		WriteTimeout:      30 * time.Second,  // Faster write timeout
		IdleTimeout:       120 * time.Second, // Keep ingress connections warm longer
		MaxHeaderBytes:    64 << 10,          // 64KB max headers
	}

	go func() {
		log.Printf("listening on %s", httpServer.Addr)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %v", err)
		}
	}()

	// start background jobs
	go srv.LogsJanitor()
	go db.MonitorPool(context.Background(), pool, time.Minute)

	// graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(ctx)
	if err := srv.Close(ctx); err != nil {
		log.Printf("flush on shutdown: %v", err)
	}
}
