// kms-emu runs a local stand-in for GCP KMS (GetPublicKey, AsymmetricSign
// on a secp256k1 key) so the production KMS signer can run without a
// Google account. Point the keeper at it with POPPIE_KMS_ENDPOINT.
//
//	KMS_EMU_KEY=<hex secp256k1 key> KMS_EMU_ADDR=127.0.0.1:9011 kms-emu
//
// Optionally also serve an ML-DSA-44 authority key (POP-110):
// KMS_EMU_MLDSA_SEED=<hex 32-byte seed> KMS_EMU_MLDSA_KEY_NAME=<resource name>.
//
// Faults are changed at runtime over HTTP (KMS_EMU_CONTROL, default
// 127.0.0.1:9012): GET /faults, POST /faults {json Faults}, GET /stats.
// Development only. Never deploy.
package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/oku-trade/poppie/pkg/kmsemu"
)

func getenv(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func main() {
	key := os.Getenv("KMS_EMU_KEY")
	if key == "" {
		fmt.Fprintln(os.Stderr, "KMS_EMU_KEY (hex secp256k1 private key) is required")
		os.Exit(2)
	}
	srv, err := kmsemu.New(key, os.Getenv("KMS_EMU_KEY_NAME"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if seed := os.Getenv("KMS_EMU_MLDSA_SEED"); seed != "" {
		if err := srv.AddMLDSA44(seed, os.Getenv("KMS_EMU_MLDSA_KEY_NAME")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	addr, stop, err := srv.Serve(getenv("KMS_EMU_ADDR", "127.0.0.1:9011"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer stop()

	mux := http.NewServeMux()
	mux.HandleFunc("/faults", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var f kmsemu.Faults
			if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			srv.SetFaults(f)
			slog.Info("faults updated", "faults", f)
		}
		_ = json.NewEncoder(w).Encode(srv.GetFaults())
	})
	mux.HandleFunc("/stats", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"address": srv.Address(), "signs": srv.Signs.Load(), "failures": srv.Failures.Load(),
		})
	})
	ctl := getenv("KMS_EMU_CONTROL", "127.0.0.1:9012")
	go func() { _ = http.ListenAndServe(ctl, mux) }()

	slog.Info("kms-emu ready", "grpc", addr, "control", ctl, "address", srv.Address())
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
}
