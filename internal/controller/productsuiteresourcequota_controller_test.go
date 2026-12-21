/*
Copyright 2026.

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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
)

var _ = Describe("ProductSuiteResourceQuota Controller", func() {
	ctx := context.Background()

	Context("When reconciling a resource", func() {
		const resourceName = "team-alpha-quota"

		typeNamespacedName := types.NamespacedName{Name: resourceName}
		productsuiteresourcequota := &quotav1alpha1.ProductSuiteResourceQuota{}

		BeforeEach(func() {
			By("creating the custom resource for the Kind ProductSuiteResourceQuota")
			err := k8sClient.Get(ctx, typeNamespacedName, productsuiteresourcequota)
			if err != nil && errors.IsNotFound(err) {
				resource := &quotav1alpha1.ProductSuiteResourceQuota{
					ObjectMeta: metav1.ObjectMeta{
						Name: resourceName,
					},
					Spec: quotav1alpha1.ProductSuiteResourceQuotaSpec{
						ProductSuite: "Team-Alpha",
						Hard: corev1.ResourceList{
							"requests.cpu":    mustParse("20"),
							"requests.memory": mustParse("64Gi"),
						},
					},
				}
				Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			}
		})

		AfterEach(func() {
			resource := &quotav1alpha1.ProductSuiteResourceQuota{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			Expect(err).NotTo(HaveOccurred())

			By("Cleanup the specific resource instance ProductSuiteResourceQuota")
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})

		It("should successfully reconcile the resource", func() {
			By("Reconciling the created resource")
			controllerReconciler := &ProductSuiteResourceQuotaReconciler{
				Client:        k8sClient,
				Scheme:        k8sClient.Scheme(),
				SuiteLabelKey: testSuiteLabelKey,
			}

			// 測試環境的 manager 也在 reconcile 同一物件；status 寫入衝突時重試即可。
			Eventually(func() error {
				_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: typeNamespacedName,
				})
				return err
			}).Should(Succeed())
		})
	})

	Context("CRD OpenAPI validation", func() {
		It("rejects a PSRQ without spec.productSuite", func() {
			resource := &quotav1alpha1.ProductSuiteResourceQuota{
				ObjectMeta: metav1.ObjectMeta{Name: "missing-suite"},
				Spec: quotav1alpha1.ProductSuiteResourceQuotaSpec{
					Hard: corev1.ResourceList{"requests.cpu": mustParse("1")},
				},
			}
			err := k8sClient.Create(ctx, resource)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("productSuite"))
		})

		It("rejects a PSRQ without spec.hard", func() {
			resource := &quotav1alpha1.ProductSuiteResourceQuota{
				ObjectMeta: metav1.ObjectMeta{Name: "missing-hard"},
				Spec: quotav1alpha1.ProductSuiteResourceQuotaSpec{
					ProductSuite: "Team-Alpha",
				},
			}
			err := k8sClient.Create(ctx, resource)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("hard"))
		})
	})
})

func mustParse(s string) resource.Quantity {
	return resource.MustParse(s)
}
