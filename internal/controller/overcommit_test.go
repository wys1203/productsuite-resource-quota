package controller

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
)

var _ = Describe("ClusterOvercommitted", func() {
	It("node allocatable 縮水使 Σhard 超過上限 → 標 True 並發 event；node 回補 → 解除", func() {
		suite := fmt.Sprintf("OverSuite%d", seq.Add(1))
		n := fmt.Sprintf("oc-%d", seq.Add(1))
		mkNamespace(n, testSuiteLabelKey, suite)
		name := "psrq-" + n
		mkPSRQ(name, suite, "10")

		isOver := func(g Gomega) bool {
			var p quotav1alpha1.ProductSuiteResourceQuota
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &p)).To(Succeed())
			return meta.IsStatusConditionTrue(p.Status.Conditions, quotav1alpha1.ConditionClusterOvercommitted)
		}
		Eventually(isOver).Should(BeFalse())
		Eventually(func(g Gomega) {
			var p quotav1alpha1.ProductSuiteResourceQuota
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &p)).To(Succeed())
			g.Expect(meta.FindStatusCondition(p.Status.Conditions, quotav1alpha1.ConditionClusterOvercommitted)).NotTo(BeNil())
		}).Should(Succeed())

		DeferCleanup(setNodeAllocatable, "baseline-node", "1000", "1000Gi")
		setNodeAllocatable("baseline-node", "1", "1000Gi")

		Eventually(isOver).Should(BeTrue())
		Eventually(func() []string { return eventReasons("ProductSuiteResourceQuota", name, "") }).Should(ContainElement("ClusterOvercommitted"))
		// 不回溯拒絕：受管 RQ 照常存在。
		Expect(rqHardCPU(n)()).NotTo(Equal("<none>"))

		setNodeAllocatable("baseline-node", "1000", "1000Gi")
		Eventually(isOver).Should(BeFalse())
	})
})
