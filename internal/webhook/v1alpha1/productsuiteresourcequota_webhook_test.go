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

package v1alpha1

import (
	"fmt"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
)

var seq atomic.Int64

func q(s string) resource.Quantity { return resource.MustParse(s) }

func mk(suite string, hard corev1.ResourceList) *quotav1alpha1.ProductSuiteResourceQuota {
	return &quotav1alpha1.ProductSuiteResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("wh-%d", seq.Add(1))},
		Spec:       quotav1alpha1.ProductSuiteResourceQuotaSpec{ProductSuite: suite, Hard: hard},
	}
}

func suiteName() string { return fmt.Sprintf("Suite%d", seq.Add(1)) }

// webhook 透過真實 admission 路徑驗證；envtest 沒有 node，先建一個 allocatable 為
// cpu 100 / memory 100Gi 的 node 作為容量基準（requestsFactor 1.0、limitsFactor 2.0）。
var _ = Describe("ProductSuiteResourceQuota Webhook", func() {
	BeforeEach(func() {
		var nodes corev1.NodeList
		Expect(k8sClient.List(ctx, &nodes)).To(Succeed())
		if len(nodes.Items) > 0 {
			return
		}
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "capacity-node"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		n.Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: q("100"), corev1.ResourceMemory: q("100Gi")}
		Expect(k8sClient.Status().Update(ctx, n)).To(Succeed())
	})

	cpu := func(v string) corev1.ResourceList { return corev1.ResourceList{corev1.ResourceRequestsCPU: q(v)} }

	deny := func(o *quotav1alpha1.ProductSuiteResourceQuota, contains ...string) {
		GinkgoHelper()
		err := k8sClient.Create(ctx, o)
		Expect(err).To(HaveOccurred())
		for _, c := range contains {
			Expect(err.Error()).To(ContainSubstring(c))
		}
	}

	Context("hard 白名單與值域", func() {
		It("接受合法的 key，包含 hard: 0 與 storageclass key", func() {
			o := mk(suiteName(), corev1.ResourceList{
				corev1.ResourceRequestsCPU: q("2"), corev1.ResourceLimitsMemory: q("0"),
				"netapp.storageclass.storage.k8s.io/requests.storage": q("500Gi"),
			})
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
		})
		It("拒絕不在白名單的 key，訊息指出欄位", func() {
			deny(mk(suiteName(), corev1.ResourceList{"pods": q("10")}), "spec.hard[pods]", "Unsupported value")
		})
		It("拒絕負值，訊息指出 key 與值", func() {
			deny(mk(suiteName(), cpu("-1")), "spec.hard[requests.cpu]", "-1")
		})
		It("拒絕空 hard", func() {
			deny(mk(suiteName(), corev1.ResourceList{}), "spec.hard")
		})
	})

	Context("overrides 與 excludedNamespaces", func() {
		It("拒絕 key 不在 hard 內的 override", func() {
			o := mk(suiteName(), cpu("2"))
			o.Spec.NamespaceFloors = &quotav1alpha1.NamespaceFloors{Overrides: map[string]corev1.ResourceList{
				"ns-a": {corev1.ResourceRequestsMemory: q("1Gi")},
			}}
			deny(o, "spec.namespaceFloors.overrides[ns-a][requests.memory]", "spec.hard")
		})
		It("接受 key 在 hard 內的 override", func() {
			o := mk(suiteName(), cpu("2"))
			o.Spec.NamespaceFloors = &quotav1alpha1.NamespaceFloors{Overrides: map[string]corev1.ResourceList{"ns-a": cpu("1")}}
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
		})
		It("拒絕非 DNS-1123 的排除 namespace，但不要求它存在", func() {
			bad := mk(suiteName(), cpu("1"))
			bad.Spec.ExcludedNamespaces = []string{"Not_Valid"}
			deny(bad, "spec.excludedNamespaces[0]", "Not_Valid")

			ok := mk(suiteName(), cpu("1"))
			ok.Spec.ExcludedNamespaces = []string{"does-not-exist"}
			Expect(k8sClient.Create(ctx, ok)).To(Succeed())
		})
	})

	Context("productSuite 唯一性", func() {
		It("拒絕第二個相同 productSuite 的 CR；UPDATE 改成撞名也被拒", func() {
			suite := suiteName()
			first := mk(suite, cpu("1"))
			Expect(k8sClient.Create(ctx, first)).To(Succeed())

			deny(mk(suite, cpu("1")), "spec.productSuite", first.Name)

			other := mk(suiteName(), cpu("1"))
			Expect(k8sClient.Create(ctx, other)).To(Succeed())
			other.Spec.ProductSuite = suite
			err := k8sClient.Update(ctx, other)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.productSuite"))
		})
		It("同一 CR 的 UPDATE 不會與自己撞名", func() {
			o := mk(suiteName(), cpu("1"))
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
			o.Spec.Hard = cpu("2")
			Expect(k8sClient.Update(ctx, o)).To(Succeed())
		})
	})

	Context("全域容量不變量", func() {
		// 此 Context 內的 CR 全部在 AfterEach 刪除，避免佔用其他案例的容量。
		var created []*quotav1alpha1.ProductSuiteResourceQuota
		create := func(o *quotav1alpha1.ProductSuiteResourceQuota) error {
			err := k8sClient.Create(ctx, o)
			if err == nil {
				created = append(created, o)
			}
			return err
		}
		AfterEach(func() {
			for _, o := range created {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, o))).To(Succeed())
			}
			created = nil
		})

		// 前面的案例遺留的 CR 也會計入總和，因此以「剩餘空間」為基準而非絕對值。
		remainingCPU := func() int64 {
			var list quotav1alpha1.ProductSuiteResourceQuotaList
			Expect(k8sClient.List(ctx, &list)).To(Succeed())
			var sum int64
			for _, p := range list.Items {
				if v, ok := p.Spec.Hard[corev1.ResourceRequestsCPU]; ok {
					sum += v.Value()
				}
			}
			return 100 - sum
		}

		It("requests 總和超過 allocatable × requestsFactor 被拒，訊息含總和與上限", func() {
			over := remainingCPU() + 1
			err := create(mk(suiteName(), cpu(fmt.Sprint(over))))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.hard[requests.cpu]"))
			Expect(err.Error()).To(ContainSubstring("exceeding cluster allocatable"))
		})
		It("剛好填滿容量被接受", func() {
			Expect(create(mk(suiteName(), cpu(fmt.Sprint(remainingCPU()))))).To(Succeed())
		})
		It("limits 依 limitsFactor（2.0）計：limits.cpu 可達 allocatable 的兩倍，超過被拒", func() {
			Expect(create(mk(suiteName(), corev1.ResourceList{corev1.ResourceLimitsCPU: q("200")}))).To(Succeed())
			err := create(mk(suiteName(), corev1.ResourceList{corev1.ResourceLimitsCPU: q("1")}))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("limits.cpu"))
		})
		It("storage 不參與容量檢查", func() {
			Expect(create(mk(suiteName(), corev1.ResourceList{
				"netapp.storageclass.storage.k8s.io/requests.storage": q("999Ti"),
			}))).To(Succeed())
		})
		It("UPDATE 未改 hard 時不重驗容量", func() {
			o := mk(suiteName(), cpu("1"))
			Expect(create(o)).To(Succeed())
			o.Spec.ExcludedNamespaces = []string{"x"}
			Expect(k8sClient.Update(ctx, o)).To(Succeed())
		})
	})
})
