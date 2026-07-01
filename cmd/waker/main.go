/*
Copyright 2026 Paperclip Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Command waker is a minimal-RBAC HTTP service that scales suspended
// OpenClawInstances back up. Local Mission Control POSTs {slug, token} to
// /wake; on a valid per-tenant gateway token the service clears spec.suspended
// and stamps the last-active annotation. It runs as a standalone Deployment
// (not part of the operator manager) so the internet-facing listener is kept off
// the cluster-admin-privileged operator and does not gate on leader election.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.).
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
	"github.com/paperclipinc/openclaw-operator/internal/waker"
)

// version is set at build time via ldflags (see .goreleaser.yaml).
var version = "dev"

func main() {
	var (
		wakeAddr       string
		healthAddr     string
		requestTimeout time.Duration
		maxBodyBytes   int64
	)
	flag.StringVar(&wakeAddr, "wake-bind-address", ":8080", "Address the public /wake endpoint binds to.")
	flag.StringVar(&healthAddr, "health-bind-address", ":8081", "Address the internal /healthz and /metrics endpoints bind to.")
	flag.DurationVar(&requestTimeout, "request-timeout", 10*time.Second, "Timeout applied to each Kubernetes API call made while handling a wake.")
	flag.Int64Var(&maxBodyBytes, "max-body-bytes", 4<<10, "Maximum accepted /wake request body size in bytes.")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)
	logger.Info("starting openclaw waker", "version", version)

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(openclawv1alpha1.AddToScheme(scheme))

	cl, err := client.New(ctrl.GetConfigOrDie(), client.Options{Scheme: scheme})
	if err != nil {
		logger.Error("unable to build Kubernetes client", "error", err)
		os.Exit(1)
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	handler := waker.New(cl,
		waker.WithLogger(logger),
		waker.WithTimeout(requestTimeout),
		waker.WithMaxBodyBytes(maxBodyBytes),
		waker.WithRegistry(reg),
	)

	// Public server: only the /wake endpoint is exposed via the Ingress.
	wakeMux := http.NewServeMux()
	wakeMux.HandleFunc("/wake", handler.Wake)
	wakeServer := newServer(wakeAddr, wakeMux)

	// Internal server: liveness/readiness probes and Prometheus scraping. Kept
	// on a separate port so /metrics is never reachable through the public
	// Ingress.
	healthMux := http.NewServeMux()
	healthMux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	healthMux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	healthServer := newServer(healthAddr, healthMux)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 2)
	go func() {
		logger.Info("serving /wake", "address", wakeAddr)
		errCh <- wakeServer.ListenAndServe()
	}()
	go func() {
		logger.Info("serving /healthz and /metrics", "address", healthAddr)
		errCh <- healthServer.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received, draining connections")
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			logger.Error("server failed", "error", err)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := wakeServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("error shutting down wake server", "error", err)
	}
	if err := healthServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("error shutting down health server", "error", err)
	}
	logger.Info("waker stopped")
}

// newServer builds an http.Server with conservative timeouts. ReadHeaderTimeout
// guards against Slowloris-style attacks (gosec G112).
func newServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}
