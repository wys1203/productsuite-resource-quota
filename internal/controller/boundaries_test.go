package controller

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
)

func getPSRQStatus(name string) quotav1alpha1.ProductSuiteResourceQuotaStatus {
	var p quotav1alpha1.ProductSuiteResourceQuota
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &p); err != nil {
		return quotav1alpha1.ProductSuiteResourceQuotaStatus{}
	}
	return p.Status
}

func rqExists(ns string) bool {
	var rq corev1.ResourceQuota
	err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: ManagedRQName}, &rq)
	return err == nil
}

var _ = Describe("邊界行為", func() {
	var suite string
	BeforeEach(func() { suite = fmt.Sprintf("BoundSuite%d", seq.Add(1)) })

	Context("例外 namespace", func() {
		It("加入排除清單 → 既有受管 RQ 被移除、用量不計入、status 可見；移出 → 恢復納管並可能 Exceeded", func() {
			in, ex := fmt.Sprintf("b-in-%d", seq.Add(1)), fmt.Sprintf("b-ex-%d", seq.Add(1))
			mkNamespace(in, testSuiteLabelKey, suite)
			mkNamespace(ex, testSuiteLabelKey, suite)
			name := "psrq-" + in
			mkPSRQ(name, suite, "10")
			Eventually(func() bool { return rqExists(ex) }).Should(BeTrue())
			setRQUsed(ex, "10")
			Eventually(func(g Gomega) {
				g.Expect(meta.IsStatusConditionTrue(getPSRQStatus(name).Conditions, quotav1alpha1.ConditionExceeded)).To(BeTrue())
			}).Should(Succeed())

			By("加入排除清單")
			patchExcluded := func(list []string) {
				GinkgoHelper()
				Eventually(func(g Gomega) {
					var p quotav1alpha1.ProductSuiteResourceQuota
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &p)).To(Succeed())
					p.Spec.ExcludedNamespaces = list
					g.Expect(k8sClient.Update(ctx, &p)).To(Succeed())
				}).Should(Succeed())
			}
			patchExcluded([]string{ex})

			Eventually(func() bool { return rqExists(ex) }).Should(BeFalse())
			Eventually(func(g Gomega) {
				st := getPSRQStatus(name)
				g.Expect(st.ExcludedNamespaces).To(ConsistOf(ex))
				g.Expect(st.Namespaces).To(ConsistOf(in))
				total := st.TotalUsed[corev1.ResourceRequestsCPU]
				g.Expect(total.IsZero()).To(BeTrue())
				g.Expect(meta.IsStatusConditionTrue(st.Conditions, quotav1alpha1.ConditionExceeded)).To(BeFalse())
			}).Should(Succeed())
			Expect(rqHardCPU(in)()).To(Equal("10"))

			By("移出排除清單：恢復納管")
			patchExcluded(nil)
			Eventually(func() bool { return rqExists(ex) }).Should(BeTrue())
			setRQUsed(ex, "10")
			Eventually(func(g Gomega) {
				g.Expect(meta.IsStatusConditionTrue(getPSRQStatus(name).Conditions, quotav1alpha1.ConditionExceeded)).To(BeTrue())
			}).Should(Succeed())
		})

		It("豁免權只在 PSRQ CR：namespace annotation 無任何豁免效果", func() {
			n := fmt.Sprintf("b-an-%d", seq.Add(1))
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name:        n,
				Labels:      map[string]string{testSuiteLabelKey: suite},
				Annotations: map[string]string{"quota.wys1203.dev/exclude": "true", "quota.wys1203.dev/excluded": "true"},
			}})).To(Succeed())
			mkPSRQ("psrq-"+n, suite, "10")

			Eventually(func() bool { return rqExists(n) }).Should(BeTrue())
		})
	})

	Context("防禦性重複 suite 偵測", func() {
		It("兩個同 suite 的 CR 並存時，僅最舊者發配，另一個標 Ready=False/DuplicateSuite 並發 event", func() {
			n := fmt.Sprintf("b-dup-%d", seq.Add(1))
			mkNamespace(n, testSuiteLabelKey, suite)
			older, newer := "psrq-old-"+n, "psrq-new-"+n
			mkPSRQ(older, suite, "10")
			Eventually(func() bool { return rqExists(n) }).Should(BeTrue())
			time.Sleep(1100 * time.Millisecond) // creationTimestamp 的精度為秒
			mkPSRQ(newer, suite, "3")

			Eventually(func(g Gomega) {
				c := meta.FindStatusCondition(getPSRQStatus(newer).Conditions, quotav1alpha1.ConditionReady)
				g.Expect(c).NotTo(BeNil())
				g.Expect(c.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(c.Reason).To(Equal(ReasonDuplicateSuite))
				g.Expect(c.Message).To(ContainSubstring(older))
			}).Should(Succeed())
			Eventually(func() []string { return eventReasons("ProductSuiteResourceQuota", newer, "") }).Should(ContainElement(ReasonDuplicateSuite))

			// 受管 RQ 仍由最舊者管轄，hard 不被落選者改寫。
			Consistently(rqHardCPU(n), "2s").Should(Equal("10"))
			var rq corev1.ResourceQuota
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: n, Name: ManagedRQName}, &rq)).To(Succeed())
			Expect(rq.Labels).To(HaveKeyWithValue(ManagedByLabel, older))
			Expect(getPSRQStatus(newer).Namespaces).To(BeEmpty())

			By("最舊者被刪除後，落選者接手")
			var o quotav1alpha1.ProductSuiteResourceQuota
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: older}, &o)).To(Succeed())
			Expect(k8sClient.Delete(ctx, &o)).To(Succeed())
			Eventually(func(g Gomega) {
				c := meta.FindStatusCondition(getPSRQStatus(newer).Conditions, quotav1alpha1.ConditionReady)
				g.Expect(c).NotTo(BeNil())
				g.Expect(c.Status).To(Equal(metav1.ConditionTrue))
			}).Should(Succeed())
		})
	})
})
