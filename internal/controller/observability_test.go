package controller

import (
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
)

// metricValue 從測試 registry 取出 metric 的值；labels 為 "name=value" 的子字串集合。
func metricValue(name string, labels ...string) (float64, bool) {
	families, err := testRegistry.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
	next:
		for _, m := range f.GetMetric() {
			have := map[string]string{}
			for _, l := range m.GetLabel() {
				have[l.GetName()] = l.GetValue()
			}
			for _, want := range labels {
				k, v, _ := strings.Cut(want, "=")
				if have[k] != v {
					continue next
				}
			}
			if m.GetGauge() != nil {
				return m.GetGauge().GetValue(), true
			}
			return m.GetCounter().GetValue(), true
		}
	}
	return 0, false
}

func gauge(name string, labels ...string) func() float64 {
	return func() float64 {
		v, ok := metricValue(name, labels...)
		if !ok {
			return -1
		}
		return v
	}
}

var _ = Describe("可觀測性", func() {
	var suite string
	BeforeEach(func() { suite = fmt.Sprintf("ObsSuite%d", seq.Add(1)) })

	It("metrics 隨狀態變化，label 含 suite 與 resource；PSRQ 刪除後 series 消失", func() {
		n := fmt.Sprintf("m-%d", seq.Add(1))
		mkNamespace(n, testSuiteLabelKey, suite)
		name := "psrq-" + n
		mkPSRQ(name, suite, "10")
		Eventually(rqHardCPU(n)).Should(Equal("10"))

		Eventually(gauge("psrq_suite_hard", "suite="+suite, "resource=requests.cpu")).Should(Equal(10.0))
		Eventually(gauge("psrq_suite_member_count", "suite="+suite)).Should(Equal(1.0))

		setRQUsed(n, "4")
		Eventually(gauge("psrq_suite_used", "suite="+suite, "resource=requests.cpu")).Should(Equal(4.0))
		Eventually(gauge("psrq_suite_utilization_ratio", "suite="+suite, "resource=requests.cpu")).Should(BeNumerically("~", 0.4, 0.001))
		Eventually(gauge("psrq_namespace_used", "suite="+suite, "namespace="+n, "resource=requests.cpu")).Should(Equal(4.0))
		Eventually(gauge("psrq_namespace_hard", "suite="+suite, "namespace="+n, "resource=requests.cpu")).Should(Equal(10.0))
		Eventually(gauge("psrq_suite_condition", "suite="+suite, "type=Ready")).Should(Equal(1.0))

		setRQUsed(n, "10")
		Eventually(gauge("psrq_suite_condition", "suite="+suite, "type=Exceeded")).Should(Equal(1.0))

		By("PSRQ 刪除後 series 消失")
		var p quotav1alpha1.ProductSuiteResourceQuota
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &p)).To(Succeed())
		Expect(k8sClient.Delete(ctx, &p)).To(Succeed())
		Eventually(gauge("psrq_suite_hard", "suite="+suite)).Should(Equal(-1.0))
	})

	It("orphan namespace：有 label 無 PSRQ 時計數，建立 PSRQ 後歸零", func() {
		n := fmt.Sprintf("m-orphan-%d", seq.Add(1))
		before := gauge("psrq_orphan_namespaces")()
		mkNamespace(n, testSuiteLabelKey, suite)
		Eventually(gauge("psrq_orphan_namespaces")).Should(Equal(before + 1))

		mkPSRQ("psrq-"+n, suite, "10")
		Eventually(gauge("psrq_orphan_namespaces")).Should(Equal(before))
	})

	It("成員加入、離開與 namespace Terminating 都對 PSRQ 發 event", func() {
		a, b := fmt.Sprintf("m-a-%d", seq.Add(1)), fmt.Sprintf("m-b-%d", seq.Add(1))
		mkNamespace(a, testSuiteLabelKey, suite)
		name := "psrq-" + a
		mkPSRQ(name, suite, "10")
		Eventually(func() []string { return eventReasons("ProductSuiteResourceQuota", name, "") }).Should(ContainElement("MemberJoined"))

		mkNamespace(b, testSuiteLabelKey, suite)
		Eventually(rqHardCPU(b)).Should(Equal("10"))

		By("離開：移除 label")
		var nsB corev1.Namespace
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: b}, &nsB)).To(Succeed())
		nsB.Labels = map[string]string{}
		Expect(k8sClient.Update(ctx, &nsB)).To(Succeed())
		Eventually(func() []string { return eventReasons("ProductSuiteResourceQuota", name, "") }).Should(ContainElement("MemberLeft"))

		By("發配失敗：成員 namespace 進入 Terminating")
		Expect(k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: a}})).To(Succeed())
		Eventually(func() []string { return eventReasons("ProductSuiteResourceQuota", name, "") }).Should(ContainElement("AllocationFailed"))
	})
})
