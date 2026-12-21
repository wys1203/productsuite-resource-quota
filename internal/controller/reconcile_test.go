package controller

import (
	"fmt"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
)

// envtest 沒有 quota controller 與 GC controller：status.used 由測試手動寫入，
// ownerReference GC 只能驗證 ownerReference 已設定，無法驗證真正的連帶刪除。
var seq atomic.Int64

var _ = Describe("Reconciler 動態發配", func() {
	var suite string

	newNamespace := func(name string, labels map[string]string) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}})).To(Succeed())
	}
	newPSRQ := func(name string, hard string, excluded ...string) *quotav1alpha1.ProductSuiteResourceQuota {
		GinkgoHelper()
		p := &quotav1alpha1.ProductSuiteResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: quotav1alpha1.ProductSuiteResourceQuotaSpec{
				ProductSuite:       suite,
				Hard:               corev1.ResourceList{corev1.ResourceRequestsCPU: mustParse(hard)},
				ExcludedNamespaces: excluded,
			},
		}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		return p
	}
	managedRQ := func(ns string) func() (*corev1.ResourceQuota, error) {
		return func() (*corev1.ResourceQuota, error) {
			var rq corev1.ResourceQuota
			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: ManagedRQName}, &rq)
			return &rq, err
		}
	}
	hardCPU := func(ns string) func(Gomega) string {
		return func(g Gomega) string {
			rq, err := managedRQ(ns)()
			g.Expect(err).NotTo(HaveOccurred())
			q := rq.Spec.Hard[corev1.ResourceRequestsCPU]
			return q.String()
		}
	}
	setUsed := func(ns, cpu string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			rq, err := managedRQ(ns)()
			g.Expect(err).NotTo(HaveOccurred())
			rq.Status.Used = corev1.ResourceList{corev1.ResourceRequestsCPU: mustParse(cpu)}
			g.Expect(k8sClient.Status().Update(ctx, rq)).To(Succeed())
		}).Should(Succeed())
	}

	BeforeEach(func() {
		suite = fmt.Sprintf("Suite%d", seq.Add(1))
	})

	It("貼 label 的 ns 獲得受管 RQ，hard 符合引擎輸出，並設好 managed-by 與 ownerReference", func() {
		n := fmt.Sprintf("t3-a-%d", seq.Add(1))
		newNamespace(n, map[string]string{testSuiteLabelKey: suite})
		newPSRQ("psrq-"+n, "10")

		Eventually(hardCPU(n)).Should(Equal("10"))
		rq, err := managedRQ(n)()
		Expect(err).NotTo(HaveOccurred())
		Expect(rq.Labels).To(HaveKeyWithValue(ManagedByLabel, "psrq-"+n))
		Expect(rq.OwnerReferences).To(HaveLen(1))
		Expect(rq.OwnerReferences[0].Kind).To(Equal("ProductSuiteResourceQuota"))
		Expect(*rq.OwnerReferences[0].Controller).To(BeTrue())
	})

	It("某成員 used 上升 → 全 suite 的 hard 同步收斂", func() {
		a, b := fmt.Sprintf("t3-b1-%d", seq.Add(1)), fmt.Sprintf("t3-b2-%d", seq.Add(1))
		newNamespace(a, map[string]string{testSuiteLabelKey: suite})
		newNamespace(b, map[string]string{testSuiteLabelKey: suite})
		newPSRQ("psrq-"+a, "10")
		Eventually(hardCPU(a)).Should(Equal("10"))
		Eventually(hardCPU(b)).Should(Equal("10"))

		setUsed(a, "6")

		Eventually(hardCPU(a)).Should(Equal("10"))
		Eventually(hardCPU(b)).Should(Equal("4"))
	})

	It("ns 移除 label → 原受管 RQ 被刪；換到另一個 suite → 新 suite 納管", func() {
		n := fmt.Sprintf("t3-c-%d", seq.Add(1))
		other := suite + "x"
		newNamespace(n, map[string]string{testSuiteLabelKey: suite})
		newPSRQ("psrq-"+n, "10")
		other1 := &quotav1alpha1.ProductSuiteResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: "psrq-" + n + "-other"},
			Spec: quotav1alpha1.ProductSuiteResourceQuotaSpec{
				ProductSuite: other,
				Hard:         corev1.ResourceList{corev1.ResourceRequestsCPU: mustParse("3")},
			},
		}
		Expect(k8sClient.Create(ctx, other1)).To(Succeed())
		Eventually(hardCPU(n)).Should(Equal("10"))

		patchLabel := func(labels map[string]string) {
			GinkgoHelper()
			var ns corev1.Namespace
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: n}, &ns)).To(Succeed())
			ns.Labels = labels
			Expect(k8sClient.Update(ctx, &ns)).To(Succeed())
		}

		patchLabel(map[string]string{})
		Eventually(func() bool { _, err := managedRQ(n)(); return client.IgnoreNotFound(err) == nil && err != nil }).Should(BeTrue())

		patchLabel(map[string]string{testSuiteLabelKey: other})
		Eventually(hardCPU(n)).Should(Equal("3"))
		rq, _ := managedRQ(n)()
		Expect(rq.Labels).To(HaveKeyWithValue(ManagedByLabel, "psrq-"+n+"-other"))
	})

	It("excludedNamespaces 內的 ns 不建受管 RQ，也不計入 suite 池", func() {
		in, out := fmt.Sprintf("t3-d1-%d", seq.Add(1)), fmt.Sprintf("t3-d2-%d", seq.Add(1))
		newNamespace(in, map[string]string{testSuiteLabelKey: suite})
		newNamespace(out, map[string]string{testSuiteLabelKey: suite})
		newPSRQ("psrq-"+in, "10", out)

		Eventually(hardCPU(in)).Should(Equal("10"))
		Consistently(func() bool { _, err := managedRQ(out)(); return err != nil }, "2s").Should(BeTrue())
	})

	It("人工 RQ（無 managed-by label）全程不被觸碰，同名佔用時該 ns 被略過", func() {
		manual, plain := fmt.Sprintf("t3-e1-%d", seq.Add(1)), fmt.Sprintf("t3-e2-%d", seq.Add(1))
		newNamespace(manual, map[string]string{testSuiteLabelKey: suite})
		newNamespace(plain, map[string]string{testSuiteLabelKey: suite})
		hand := &corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Namespace: manual, Name: ManagedRQName},
			Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceRequestsCPU: mustParse("1")}},
		}
		Expect(k8sClient.Create(ctx, hand)).To(Succeed())
		other := &corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Namespace: plain, Name: "hand-made"},
			Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceRequestsCPU: mustParse("2")}},
		}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		newPSRQ("psrq-"+manual, "10")

		Eventually(hardCPU(plain)).Should(Equal("10"))
		Consistently(hardCPU(manual), "2s").Should(Equal("1"))
		rq, _ := managedRQ(manual)()
		Expect(rq.Labels).NotTo(HaveKey(ManagedByLabel))
		var got corev1.ResourceQuota
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(other), &got)).To(Succeed())
		q := got.Spec.Hard[corev1.ResourceRequestsCPU]
		Expect(q.String()).To(Equal("2"))
	})

	getPSRQ := func(name string) func() (*quotav1alpha1.ProductSuiteResourceQuota, error) {
		return func() (*quotav1alpha1.ProductSuiteResourceQuota, error) {
			var p quotav1alpha1.ProductSuiteResourceQuota
			err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &p)
			return &p, err
		}
	}
	condStatus := func(name, condType string) func(Gomega) metav1.ConditionStatus {
		return func(g Gomega) metav1.ConditionStatus {
			p, err := getPSRQ(name)()
			g.Expect(err).NotTo(HaveOccurred())
			c := meta.FindStatusCondition(p.Status.Conditions, condType)
			if c == nil {
				return ""
			}
			return c.Status
		}
	}
	eventsFor := func(kind, name string) []string {
		var list corev1.EventList
		Expect(k8sClient.List(ctx, &list)).To(Succeed())
		var reasons []string
		for _, e := range list.Items {
			if e.InvolvedObject.Kind == kind && e.InvolvedObject.Name == name {
				reasons = append(reasons, e.Reason)
			}
		}
		return reasons
	}

	exceededEvents := func(name string) []string {
		var out []string
		for _, r := range eventsFor("ProductSuiteResourceQuota", name) {
			if r == "Exceeded" {
				out = append(out, r)
			}
		}
		return out
	}

	It("status 如實回寫：成員、排除名單、用量、observedGeneration，並設 Ready=True", func() {
		a, x := fmt.Sprintf("t4-a-%d", seq.Add(1)), fmt.Sprintf("t4-x-%d", seq.Add(1))
		newNamespace(a, map[string]string{testSuiteLabelKey: suite})
		newNamespace(x, map[string]string{testSuiteLabelKey: suite})
		name := "psrq-" + a
		newPSRQ(name, "10", x)
		Eventually(hardCPU(a)).Should(Equal("10"))
		setUsed(a, "3")

		Eventually(func(g Gomega) {
			p, err := getPSRQ(name)()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(p.Status.Namespaces).To(Equal([]string{a}))
			g.Expect(p.Status.ExcludedNamespaces).To(Equal([]string{x}))
			g.Expect(p.Status.ObservedGeneration).To(Equal(p.Generation))
			tu := p.Status.TotalUsed[corev1.ResourceRequestsCPU]
			g.Expect(tu.String()).To(Equal("3"))
			au := p.Status.UsedByNamespace[a][corev1.ResourceRequestsCPU]
			g.Expect(au.String()).To(Equal("3"))
		}).Should(Succeed())
		Eventually(condStatus(name, quotav1alpha1.ConditionReady)).Should(Equal(metav1.ConditionTrue))
		Expect(condStatus(name, quotav1alpha1.ConditionExceeded)(Default)).To(Equal(metav1.ConditionFalse))
	})

	It("用量達 hard → Exceeded=True 並對 PSRQ 與受管 RQ 雙發 event；回落後 condition 回 False", func() {
		a, b := fmt.Sprintf("t4-e1-%d", seq.Add(1)), fmt.Sprintf("t4-e2-%d", seq.Add(1))
		newNamespace(a, map[string]string{testSuiteLabelKey: suite})
		newNamespace(b, map[string]string{testSuiteLabelKey: suite})
		name := "psrq-" + a
		newPSRQ(name, "10")
		Eventually(hardCPU(a)).Should(Equal("10"))
		Eventually(hardCPU(b)).Should(Equal("10"))

		setUsed(a, "10")
		Eventually(condStatus(name, quotav1alpha1.ConditionExceeded)).Should(Equal(metav1.ConditionTrue))
		Eventually(func() []string { return eventsFor("ProductSuiteResourceQuota", name) }).Should(ContainElement("Exceeded"))
		Eventually(func() []string { return eventsFor("ResourceQuota", ManagedRQName) }).Should(ContainElement("Exceeded"))
		Eventually(hardCPU(b)).Should(Equal("0"))

		setUsed(a, "2")
		Eventually(condStatus(name, quotav1alpha1.ConditionExceeded)).Should(Equal(metav1.ConditionFalse))
		Eventually(hardCPU(b)).Should(Equal("8"))
	})

	It("Exceeded 持續期間不重複發 event", func() {
		a := fmt.Sprintf("t4-r-%d", seq.Add(1))
		newNamespace(a, map[string]string{testSuiteLabelKey: suite})
		name := "psrq-" + a
		newPSRQ(name, "10")
		Eventually(hardCPU(a)).Should(Equal("10"))
		setUsed(a, "10")
		Eventually(func() []string { return exceededEvents(name) }).Should(HaveLen(1))
		setUsed(a, "10")
		Consistently(func() []string { return exceededEvents(name) }, "2s").Should(HaveLen(1))
	})
})
