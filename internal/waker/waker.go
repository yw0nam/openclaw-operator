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

// Package waker implements the HTTP handler for the OpenClaw waker service: a
// minimal-RBAC endpoint that, on a valid per-tenant gateway token, scales a
// suspended OpenClawInstance back up by clearing spec.suspended and stamping the
// last-active annotation. The operator's existing reconcile then drives the
// StatefulSet from 0 to 1 replicas.
package waker

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
	"github.com/paperclipinc/openclaw-operator/internal/resources"
)

// lastActiveAnnotation carries the unix-seconds timestamp of the last activity.
// The operator's idle-suspend controller reads it to decide when to scale to
// zero. It is re-declared here (instead of importing the heavy controller
// package into this minimal service) and must be kept in sync with
// internal/controller/idlesuspend.go:36 (LastActiveAnnotation).
const lastActiveAnnotation = "openclaw.rocks/last-active"

const (
	defaultTimeout     = 10 * time.Second
	defaultMaxBodyByte = 4 << 10 // 4 KiB is ample for {slug, token}
)

// dummyToken is a fixed secret used for a constant-time comparison when the slug
// is unknown or its Secret is missing. It keeps the unknown-slug path spending
// similar work to the wrong-token path so the two are not distinguishable.
var dummyToken = []byte("openclaw-waker-dummy-token-for-constant-time-comparison")

// Canonical, pre-rendered response bodies. bad-token and not-found MUST share
// the exact same status and body (respUnauthorized) so there is no enumeration
// oracle distinguishing "unknown slug" from "wrong token".
var (
	respOK               = []byte(`{"status":"ok"}` + "\n")
	respUnauthorized     = []byte(`{"status":"unauthorized"}` + "\n")
	respBadRequest       = []byte(`{"status":"bad request"}` + "\n")
	respTooLarge         = []byte(`{"status":"request too large"}` + "\n")
	respMethodNotAllowed = []byte(`{"status":"method not allowed"}` + "\n")
	respInternalError    = []byte(`{"status":"internal error"}` + "\n")
)

// wakeRequest is the JSON body accepted by POST /wake.
type wakeRequest struct {
	Slug  string `json:"slug"`
	Token string `json:"token"`
}

// Handler serves the /wake endpoint. Construct it with New.
type Handler struct {
	client   client.Client
	now      func() time.Time
	timeout  time.Duration
	maxBody  int64
	log      *slog.Logger
	registry prometheus.Registerer
	metrics  *metrics
}

// Option configures a Handler.
type Option func(*Handler)

// WithNow overrides the clock (used in tests).
func WithNow(now func() time.Time) Option {
	return func(h *Handler) { h.now = now }
}

// WithTimeout sets the per-request timeout applied to every Kubernetes API call.
func WithTimeout(d time.Duration) Option {
	return func(h *Handler) { h.timeout = d }
}

// WithMaxBodyBytes caps the accepted request body size.
func WithMaxBodyBytes(n int64) Option {
	return func(h *Handler) { h.maxBody = n }
}

// WithLogger sets the structured logger.
func WithLogger(l *slog.Logger) Option {
	return func(h *Handler) { h.log = l }
}

// WithRegistry registers the waker metrics on the given registerer instead of a
// fresh private registry. The value should also implement prometheus.Gatherer if
// the caller wants to scrape it (prometheus.NewRegistry does).
func WithRegistry(reg prometheus.Registerer) Option {
	return func(h *Handler) { h.registry = reg }
}

// New builds a Handler backed by the given client.
func New(c client.Client, opts ...Option) *Handler {
	h := &Handler{
		client:  c,
		now:     time.Now,
		timeout: defaultTimeout,
		maxBody: defaultMaxBodyByte,
		log:     slog.Default(),
	}
	for _, o := range opts {
		o(h)
	}
	if h.registry == nil {
		h.registry = prometheus.NewRegistry()
	}
	h.metrics = newMetrics(h.registry)
	return h
}

// Wake is the http.HandlerFunc for POST /wake. It never panics out to the
// server: a recover() guard converts any panic into a 500 so a single bad
// request can not crash the process.
func (h *Handler) Wake(w http.ResponseWriter, r *http.Request) {
	start := h.now()
	outcome := outcomeError
	defer func() {
		if rec := recover(); rec != nil {
			h.log.Error("panic recovered in wake handler",
				"panic", rec, "stack", string(debug.Stack()))
			writeJSON(w, http.StatusInternalServerError, respInternalError)
			outcome = outcomePanic
		}
		h.metrics.record(outcome, h.now().Sub(start))
	}()
	outcome = h.serve(w, r)
}

// serve does the real work and returns the metric outcome. It writes exactly
// one response.
func (h *Handler) serve(w http.ResponseWriter, r *http.Request) string {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, respMethodNotAllowed)
		return outcomeBadRequest
	}

	req, err := h.decode(w, r)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSON(w, http.StatusRequestEntityTooLarge, respTooLarge)
			return outcomeBadRequest
		}
		writeJSON(w, http.StatusBadRequest, respBadRequest)
		return outcomeBadRequest
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	instance, authOutcome, err := h.authenticate(ctx, req)
	if err != nil {
		h.log.Error("wake authentication failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, respInternalError)
		return outcomeError
	}
	if instance == nil {
		// Unknown slug OR wrong token: identical response, no oracle.
		writeJSON(w, http.StatusUnauthorized, respUnauthorized)
		return authOutcome
	}

	if err := h.wake(ctx, instance); err != nil {
		h.log.Error("wake patch failed",
			"slug", req.Slug, "namespace", instance.Namespace, "error", err)
		writeJSON(w, http.StatusInternalServerError, respInternalError)
		return outcomePatchError
	}

	h.log.Info("woke instance", "slug", req.Slug, "namespace", instance.Namespace)
	writeJSON(w, http.StatusOK, respOK)
	return outcomeOK
}

// decode reads and strictly parses the request body under a size cap.
func (h *Handler) decode(w http.ResponseWriter, r *http.Request) (wakeRequest, error) {
	r.Body = http.MaxBytesReader(w, r.Body, h.maxBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req wakeRequest
	if err := dec.Decode(&req); err != nil {
		return wakeRequest{}, err
	}
	return req, nil
}

// authenticate resolves the slug to an OpenClawInstance and verifies the token
// against the per-tenant gateway-token Secret in constant time.
//
// Return contract:
//   - success:   (instance, "", nil)
//   - not-found: (nil, outcomeNotFound, nil)   -- no instance named slug
//   - bad-token: (nil, outcomeBadToken, nil)   -- instance exists, token wrong
//   - error:     (nil, "", err)                -- Kubernetes API failure
//
// The caller MUST return an identical HTTP response for the not-found and
// bad-token cases.
func (h *Handler) authenticate(ctx context.Context, req wakeRequest) (*openclawv1alpha1.OpenClawInstance, string, error) {
	var list openclawv1alpha1.OpenClawInstanceList
	if err := h.client.List(ctx, &list); err != nil {
		return nil, "", fmt.Errorf("listing openclawinstances: %w", err)
	}

	found := false
	for i := range list.Items {
		inst := &list.Items[i]
		if inst.Name != req.Slug {
			continue
		}
		found = true

		secret := &corev1.Secret{}
		key := types.NamespacedName{
			Name:      resources.GatewayTokenSecretName(inst),
			Namespace: inst.Namespace,
		}
		if err := h.client.Get(ctx, key, secret); err != nil {
			if apierrors.IsNotFound(err) {
				continue // missing Secret: treat as a non-match for this candidate
			}
			return nil, "", fmt.Errorf("getting gateway token secret: %w", err)
		}
		want := secret.Data[resources.GatewayTokenSecretKey]
		if subtle.ConstantTimeCompare([]byte(req.Token), want) == 1 {
			return inst, "", nil
		}
	}

	// No match. Spend a dummy constant-time compare so the unknown-slug path
	// does comparable work to the wrong-token path.
	subtle.ConstantTimeCompare([]byte(req.Token), dummyToken)
	if found {
		return nil, outcomeBadToken, nil
	}
	return nil, outcomeNotFound, nil
}

// wake clears spec.suspended and stamps the last-active annotation via a merge
// patch. It is idempotent: an already-running instance is patched (refreshing
// the annotation) and still reported as success.
func (h *Handler) wake(ctx context.Context, instance *openclawv1alpha1.OpenClawInstance) error {
	orig := instance.DeepCopy()
	if instance.Annotations == nil {
		instance.Annotations = map[string]string{}
	}
	instance.Annotations[lastActiveAnnotation] = strconv.FormatInt(h.now().Unix(), 10)
	instance.Spec.Suspended = false
	if err := h.client.Patch(ctx, instance, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("patching instance %s/%s: %w", instance.Namespace, instance.Name, err)
	}
	return nil
}

// writeJSON writes a canonical JSON response.
func writeJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
