package main

import (
	"flag"
	"io"
	"log/slog"
	"net/http"
	"os"
	"time"
)

func main() {
	addr := flag.String("addr", ":4001", "port the receiver listens on")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhooks", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			logger.Error("failed to read webhook body", "error", err)
			http.Error(w, "unable to read request body", http.StatusBadRequest)
			return
		}

		logger.Info("webhook received",
			"signature", r.Header.Get("X-Webhook-Signature"),
			"bytes", len(body),
			"body", string(body),
		)

		w.WriteHeader(http.StatusOK)
	})

	srv := &http.Server{
		Addr:         *addr,
		Handler:      mux,
		IdleTimeout:  time.Minute,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
		ErrorLog:     slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	logger.Info("starting receiver", "addr", *addr)
	if err := srv.ListenAndServe(); err != nil {
		logger.Error("receiver terminated", "error", err)
		os.Exit(1)
	}
}
