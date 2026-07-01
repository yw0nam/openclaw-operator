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

package e2e

// NOTE: This spec drives the in-process waker Handler against the LIVE cluster
// used by the e2e suite (kind + the deployed operator). It is only run via
// `make test-e2e` and REQUIRES a running cluster; it is excluded from the unit
// test target (`make test` filters out ./test/e2e/...). It was authored but
// could NOT be executed here because no cluster was available.
//
// The pure handler logic is covered without a cluster in
// internal/waker/waker_test.go via the controller-runtime fake client; this
// spec adds the end-to-end proof that a valid wake flips spec.suspended and the
// operator's reconcile scales the StatefulSet from 0 to 1 replica.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
	"github.com/paperclipinc/openclaw-operator/internal/resources"
	"github.com/paperclipinc/openclaw-operator/internal/waker"
)

var _ = Describe("Waker service", func() {
	const (
		timeout  = time.Second * 120
		interval = time.Second * 2
	)

	Context("When waking a suspended instance with a valid token", func() {
		var namespace string
		const (
			instanceName = "waker-test"
			token        = "e2e-known-gateway-token"
		)

		BeforeEach(func() {
			namespace = "test-waker-" + time.Now().Format("20060102150405")
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			Expect(k8sClient.Create(ctx, ns)).Should(Succeed())
		})

		AfterEach(func() {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			_ = k8sClient.Delete(ctx, ns)
		})

		It("flips spec.suspended=false, stamps last-active, and scales 0->1", func() {
			// Pre-create the gateway-token Secret with a known token. The
			// operator adopts an existing <name>-gateway-token Secret rather
			// than generating one, so the token stays under our control.
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      instanceName + "-gateway-token",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					resources.GatewayTokenSecretKey: []byte(token),
				},
			}
			Expect(k8sClient.Create(ctx, secret)).Should(Succeed())

			instance := &openclawv1alpha1.OpenClawInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:      instanceName,
					Namespace: namespace,
					Annotations: map[string]string{
						"openclaw.rocks/skip-backup": "true",
					},
				},
				Spec: openclawv1alpha1.OpenClawInstanceSpec{
					Image: openclawv1alpha1.ImageSpec{
						Repository: "ghcr.io/openclaw/openclaw",
						Tag:        "latest",
					},
					Suspended: true,
				},
			}
			By("Creating a suspended instance")
			Expect(k8sClient.Create(ctx, instance)).Should(Succeed())

			By("Verifying the StatefulSet starts at 0 replicas")
			Eventually(func() *int32 {
				sts := &appsv1.StatefulSet{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: resources.StatefulSetName(instance), Namespace: namespace}, sts); err != nil {
					return nil
				}
				return sts.Spec.Replicas
			}, timeout, interval).Should(Equal(resources.Ptr(int32(0))))

			handler := waker.New(k8sClient)

			By("Rejecting a wrong token without waking (identical to unknown slug)")
			recBad := httptest.NewRecorder()
			handler.Wake(recBad, wakeRequest(`{"slug":"`+instanceName+`","token":"wrong"}`))
			Expect(recBad.Code).ShouldNot(Equal(http.StatusOK))

			recUnknown := httptest.NewRecorder()
			handler.Wake(recUnknown, wakeRequest(`{"slug":"nope","token":"wrong"}`))
			Expect(recUnknown.Code).Should(Equal(recBad.Code))
			Expect(recUnknown.Body.Bytes()).Should(Equal(recBad.Body.Bytes()))

			By("Accepting the valid token")
			recOK := httptest.NewRecorder()
			handler.Wake(recOK, wakeRequest(`{"slug":"`+instanceName+`","token":"`+token+`"}`))
			Expect(recOK.Code).Should(Equal(http.StatusOK))

			By("Verifying spec.suspended is now false and last-active is stamped")
			Eventually(func() bool {
				inst := &openclawv1alpha1.OpenClawInstance{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: instanceName, Namespace: namespace}, inst); err != nil {
					return false
				}
				return !inst.Spec.Suspended && inst.Annotations["openclaw.rocks/last-active"] != ""
			}, timeout, interval).Should(BeTrue())

			By("Verifying the operator scales the StatefulSet to 1 replica")
			Eventually(func() *int32 {
				sts := &appsv1.StatefulSet{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: resources.StatefulSetName(instance), Namespace: namespace}, sts); err != nil {
					return nil
				}
				return sts.Spec.Replicas
			}, timeout, interval).Should(Equal(resources.Ptr(int32(1))))

			By("Cleaning up")
			Expect(k8sClient.Delete(ctx, instance)).Should(Succeed())
		})
	})
})

// wakeRequest builds a POST /wake request with a JSON body.
func wakeRequest(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/wake", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}
