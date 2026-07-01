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

package waker

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
	"github.com/paperclipinc/openclaw-operator/internal/resources"
)

const (
	testSlug      = "alice"
	testNamespace = "tenants"
	testToken     = "s3cr3t-gateway-token"
	// lastActiveAnnotationTest mirrors the annotation the operator reads; it must
	// match internal/controller/idlesuspend.go LastActiveAnnotation.
	lastActiveAnnotationTest = "openclaw.rocks/last-active"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("add clientgo scheme: %v", err)
	}
	if err := openclawv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add openclaw scheme: %v", err)
	}
	return s
}

func newInstance(suspended bool) *openclawv1alpha1.OpenClawInstance {
	return &openclawv1alpha1.OpenClawInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testSlug,
			Namespace: testNamespace,
		},
		Spec: openclawv1alpha1.OpenClawInstanceSpec{
			Suspended: suspended,
		},
	}
}

func newTokenSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testSlug + "-gateway-token",
			Namespace: testNamespace,
		},
		Data: map[string][]byte{
			resources.GatewayTokenSecretKey: []byte(testToken),
		},
	}
}

func fixedNow() time.Time { return time.Unix(1_700_000_000, 0) }

// wakeReq builds a POST /wake request with a raw JSON body.
func wakeReq(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/wake", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestWake_ValidToken_UnsuspendsAndStamps(t *testing.T) {
	scheme := testScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(newInstance(true), newTokenSecret()).
		Build()

	h := New(c, WithNow(fixedNow))
	rec := httptest.NewRecorder()
	h.Wake(rec, wakeReq(`{"slug":"alice","token":"`+testToken+`"}`))

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (body=%q)", rec.Code, rec.Body.String())
	}

	got := &openclawv1alpha1.OpenClawInstance{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: testSlug, Namespace: testNamespace}, got); err != nil {
		t.Fatalf("get instance: %v", err)
	}
	if got.Spec.Suspended {
		t.Errorf("expected Spec.Suspended=false after wake, got true")
	}
	if v := got.Annotations[lastActiveAnnotationTest]; v != "1700000000" {
		t.Errorf("expected last-active annotation %q, got %q", "1700000000", v)
	}
}

func TestWake_BadTokenAndUnknownSlug_AreIdentical(t *testing.T) {
	scheme := testScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(newInstance(true), newTokenSecret()).
		Build()
	h := New(c, WithNow(fixedNow))

	// Wrong token for a known slug.
	recBad := httptest.NewRecorder()
	h.Wake(recBad, wakeReq(`{"slug":"alice","token":"wrong-token"}`))

	// Unknown slug entirely.
	recUnknown := httptest.NewRecorder()
	h.Wake(recUnknown, wakeReq(`{"slug":"does-not-exist","token":"wrong-token"}`))

	if recBad.Code != recUnknown.Code {
		t.Fatalf("status codes differ: bad-token=%d unknown-slug=%d", recBad.Code, recUnknown.Code)
	}
	if !bytes.Equal(recBad.Body.Bytes(), recUnknown.Body.Bytes()) {
		t.Fatalf("bodies differ: bad-token=%q unknown-slug=%q", recBad.Body.String(), recUnknown.Body.String())
	}
	if recBad.Code == http.StatusOK {
		t.Fatalf("unauthorized cases must not return 200")
	}

	// The instance must remain suspended (no wake happened).
	got := &openclawv1alpha1.OpenClawInstance{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: testSlug, Namespace: testNamespace}, got); err != nil {
		t.Fatalf("get instance: %v", err)
	}
	if !got.Spec.Suspended {
		t.Errorf("instance must stay suspended after a bad-token request")
	}
}

func TestWake_AlreadyRunning_IsIdempotent(t *testing.T) {
	scheme := testScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(newInstance(false), newTokenSecret()).
		Build()
	h := New(c, WithNow(fixedNow))

	rec := httptest.NewRecorder()
	h.Wake(rec, wakeReq(`{"slug":"alice","token":"`+testToken+`"}`))

	if rec.Code < 200 || rec.Code >= 300 {
		t.Fatalf("expected 2xx for idempotent wake, got %d", rec.Code)
	}
	got := &openclawv1alpha1.OpenClawInstance{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: testSlug, Namespace: testNamespace}, got); err != nil {
		t.Fatalf("get instance: %v", err)
	}
	if got.Spec.Suspended {
		t.Errorf("expected Spec.Suspended=false")
	}
	if got.Annotations[lastActiveAnnotationTest] == "" {
		t.Errorf("expected last-active annotation to be stamped even when already running")
	}
}

func TestWake_PanicInClientCall_Returns500AndSurvives(t *testing.T) {
	scheme := testScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(newInstance(true), newTokenSecret()).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
				panic("injected list panic")
			},
		}).
		Build()
	h := New(c, WithNow(fixedNow))

	rec := httptest.NewRecorder()
	// Must not propagate the panic out of the handler.
	h.Wake(rec, wakeReq(`{"slug":"alice","token":"`+testToken+`"}`))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on panic, got %d", rec.Code)
	}
}

func TestWake_BodyOverCap_IsRejected(t *testing.T) {
	scheme := testScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(newInstance(true), newTokenSecret()).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
				t.Fatal("client must not be reached for an over-cap body")
				return nil
			},
		}).
		Build()
	h := New(c, WithNow(fixedNow), WithMaxBodyBytes(64))

	// Build a body larger than the 64-byte cap.
	big := `{"slug":"alice","token":"` + strings.Repeat("A", 512) + `"}`
	rec := httptest.NewRecorder()
	h.Wake(rec, wakeReq(big))

	if rec.Code != http.StatusRequestEntityTooLarge && rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 413 or 400 for over-cap body, got %d", rec.Code)
	}
}

func TestWake_UnknownJSONField_IsRejected(t *testing.T) {
	scheme := testScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(newInstance(true), newTokenSecret()).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
				t.Fatal("client must not be reached for a malformed body")
				return nil
			},
		}).
		Build()
	h := New(c, WithNow(fixedNow))

	rec := httptest.NewRecorder()
	h.Wake(rec, wakeReq(`{"slug":"alice","token":"`+testToken+`","evil":"field"}`))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown JSON field, got %d", rec.Code)
	}
}

func TestWake_NonPOST_IsRejected(t *testing.T) {
	scheme := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	h := New(c, WithNow(fixedNow))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/wake", http.NoBody)
	h.Wake(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET, got %d", rec.Code)
	}
}

func TestWake_Metrics_RecordOutcomes(t *testing.T) {
	scheme := testScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(newInstance(true), newTokenSecret()).
		Build()
	reg := prometheus.NewRegistry()
	h := New(c, WithNow(fixedNow), WithRegistry(reg))

	// One ok, one bad-token.
	h.Wake(httptest.NewRecorder(), wakeReq(`{"slug":"alice","token":"`+testToken+`"}`))
	h.Wake(httptest.NewRecorder(), wakeReq(`{"slug":"alice","token":"nope"}`))

	if got := countMetric(t, reg, "openclaw_waker_requests_total", "ok"); got != 1 {
		t.Errorf("expected ok counter=1, got %v", got)
	}
	if got := countMetric(t, reg, "openclaw_waker_requests_total", "bad-token"); got != 1 {
		t.Errorf("expected bad-token counter=1, got %v", got)
	}
}

// countMetric gathers the named counter and returns the value for the given
// outcome label.
func countMetric(t *testing.T, g prometheus.Gatherer, name, outcome string) float64 {
	t.Helper()
	families, err := g.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, mf := range families {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "outcome" && lp.GetValue() == outcome {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}
