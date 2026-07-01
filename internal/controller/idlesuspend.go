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

package controller

import (
	"context"
	"os"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
)

// LastActiveAnnotation carries the unix-seconds timestamp of the last brokered
// user interaction. It is stamped by the Mission Control gateway broker on every
// browser->pod frame (Mission Control reports activity; the operator owns the
// idle decision). For a running instance that has never been brokered the
// operator seeds it (now) on reconcile so the idle clock starts; otherwise a
// never-opened pod would run forever.
const LastActiveAnnotation = "openclaw.rocks/last-active"

// idleSuspendAfter returns the configured idle window, or 0 (disabled) when the
// OPENCLAW_IDLE_SUSPEND_AFTER env var is unset or unparseable. Accepts any Go
// duration string, e.g. "1h", "30m".
func idleSuspendAfter() time.Duration {
	d, err := time.ParseDuration(os.Getenv("OPENCLAW_IDLE_SUSPEND_AFTER"))
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

// shouldIdleSuspend is the pure decision: given the instance annotations, the
// idle window, and the current time, should this (running) instance scale to
// zero? Pure so it is unit-testable without a cluster. A missing or unparseable
// last-active annotation means "leave alone" (never-active instances are not
// swept).
func shouldIdleSuspend(annotations map[string]string, window time.Duration, now time.Time) bool {
	if window <= 0 {
		return false
	}
	raw := annotations[LastActiveAnnotation]
	if raw == "" {
		return false
	}
	sec, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return false
	}
	return now.Sub(time.Unix(sec, 0)) >= window
}

// shouldSeedLastActive reports whether a running instance needs its idle clock
// started: idle-suspend is enabled but the last-active annotation is absent. A
// never-brokered instance has no annotation, which shouldIdleSuspend treats as
// "leave alone" forever; seeding it (now) lets the sweep fire one window later.
// Pure so it is unit-testable without a cluster.
func shouldSeedLastActive(annotations map[string]string, window time.Duration) bool {
	return window > 0 && annotations[LastActiveAnnotation] == ""
}

// maybeIdleSuspend flips spec.suspended=true when a running instance has been
// idle past the configured window. Returns true if it patched the instance, in
// which case the caller should requeue (the next reconcile drives scale-to-zero
// through the existing suspended path). Disabled and already-suspended instances
// are no-ops. A running instance with no last-active annotation gets its idle
// clock seeded (now) first, so a never-brokered pod is still swept eventually.
func (r *OpenClawInstanceReconciler) maybeIdleSuspend(ctx context.Context, instance *openclawv1alpha1.OpenClawInstance) (bool, error) {
	window := idleSuspendAfter()
	if instance.Spec.Suspended {
		return false, nil
	}
	now := time.Now()
	if shouldSeedLastActive(instance.Annotations, window) {
		if instance.Annotations == nil {
			instance.Annotations = map[string]string{}
		}
		instance.Annotations[LastActiveAnnotation] = strconv.FormatInt(now.Unix(), 10)
		// reconcile-guard:allow - seeds the idle clock on the CR itself (metadata),
		// fires at most once (only when the annotation is absent).
		if err := r.Update(ctx, instance); err != nil {
			return false, err
		}
		return false, nil
	}
	if !shouldIdleSuspend(instance.Annotations, window, now) {
		return false, nil
	}
	log.FromContext(ctx).Info("Idle window exceeded, suspending instance", "window", window.String())
	instance.Spec.Suspended = true
	// reconcile-guard:allow - intentional spec write on the CR itself (not a managed
	// child resource). Guarded above so it fires at most once per idle transition.
	if err := r.Update(ctx, instance); err != nil {
		return false, err
	}
	r.Recorder.Event(instance, corev1.EventTypeNormal, "IdleSuspended",
		"Instance idle past "+window.String()+", scaled to zero")
	return true, nil
}
