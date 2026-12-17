// Command receiver is a tiny webhook consumer for local testing. It logs every
// delivery it gets and can verify signatures and simulate failures.
package main

import (
	"flag"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"Webhook-engine/internal/webhooks"
)

func main() {
	addr := flag.String("addr", ":4001", "port the receiver listens on")
	secret := flag.String("secret", "", "endpoint secret; when set, requests with a bad signature get 401")
	status := flag.Int("status", http.StatusOK, "status code to answer with (e.g. 500 to test retries)")
	failFirst := flag.Int("fail-first", 0, "answer 500 to the first N requests, then -status")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	var received atomic.Int64

	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhooks", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			logger.Error("failed to read webhook body", "error", err)
			http.Error(w, "unable to read request body", http.StatusBadRequest)
			return
		}

		n := received.Add(1)
		signature := r.Header.Get(webhooks.SignatureHeader)

		if *secret != "" {
			if err := webhooks.Verify(*secret, signature, body, 5*time.Minute, time.Now()); err != nil {
				logger.Warn("rejected webhook: bad signature", "error", err)
				http.Error(w, "invalid signature", http.StatusUnauthorized)
				return
			}
		}

		reply := *status
		if n <= int64(*failFirst) {
			reply = http.StatusInternalServerError
		}

		logger.Info("webhook received",
			"n", n,
			"event_id", r.Header.Get("X-Webhook-Event-Id"),
			"event_type", r.Header.Get("X-Webhook-Event-Type"),
			"delivery_id", r.Header.Get("X-Webhook-Delivery-Id"),
			"attempt", r.Header.Get("X-Webhook-Attempt"),
			"signature_verified", *secret != "",
			"reply", reply,
			"bytes", len(body),
			"body", string(body),
		)

		w.WriteHeader(reply)
	})

	srv := &http.Server{
		Addr:         *addr,
		Handler:      mux,
		IdleTimeout:  time.Minute,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
		ErrorLog:     slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	logger.Info("starting receiver", "addr", *addr, "verify_signatures", *secret != "", "fail_first", *failFirst)
	if err := srv.ListenAndServe(); err != nil {
		logger.Error("receiver terminated", "error", err)
		os.Exit(1)
	}
}
