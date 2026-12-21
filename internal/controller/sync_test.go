package controller

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

func rqResourceVersion(ns string) func() string {
	return func() string {
		var rq corev1.ResourceQuota
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: ManagedRQName}, &rq); err != nil {
			return ""
		}
		return rq.ResourceVersion
	}
}

func writes(suite, result string) func() float64 {
	return func() float64 {
		v, _ := metricValue("psrq_managed_rq_writes_total", "suite="+suite, "result="+result)
		return v
	}
}

var _ = Describe("同步策略", func() {
	var suite string
	setup := func(hard string) (a, b string) {
		GinkgoHelper()
		a, b = fmt.Sprintf("s-a-%d", seq.Add(1)), fmt.Sprintf("s-b-%d", seq.Add(1))
		mkNamespace(a, testSuiteLabelKey, suite)
		mkNamespace(b, testSuiteLabelKey, suite)
		mkPSRQ("psrq-"+a, suite, hard)
		Eventually(rqHardCPU(a)).Should(Equal(hard))
		Eventually(rqHardCPU(b)).Should(Equal(hard))
		return a, b
	}

	BeforeEach(func() {
		suite = fmt.Sprintf("SyncSuite%d", seq.Add(1))
		DeferCleanup(testSettings.Set, SyncSettings{TightPoolRatio: 0.1})
	})

	It("用量變更時，hard 不變的成員不寫入（no-op 跳過）", func() {
		a, b := setup("100")
		rvA := rqResourceVersion(a)()

		setRQUsed(b, "30") // b 自己的 hard = used + 池剩餘，不變；a 的 hard 要降到 70
		Eventually(rqHardCPU(a)).Should(Equal("70"))
		Expect(rqHardCPU(b)()).To(Equal("100"))
		Consistently(rqResourceVersion(a), "2s").ShouldNot(BeEmpty())
		Expect(rqResourceVersion(a)()).NotTo(Equal(rvA))
	})

	It("放鬆模式：低於量化門檻的波動不寫入，超過門檻才寫", func() {
		testSettings.Set(SyncSettings{Quantum: 0.05, TightPoolRatio: 0.1})
		a, b := setup("100")
		rv := rqResourceVersion(b)()

		setRQUsed(a, "2") // b 的目標 hard 98，變化 2% < 5%
		Eventually(writes(suite, "skipped_quantized")).Should(BeNumerically(">=", 1))
		Consistently(rqHardCPU(b), "2s").Should(Equal("100"))
		Expect(rqResourceVersion(b)()).To(Equal(rv))

		setRQUsed(a, "30") // 變化 30% ≥ 5%
		Eventually(rqHardCPU(b)).Should(Equal("70"))
	})

	It("池剩餘逼近 0（收緊模式）：更新不被量化或 debounce 延遲", func() {
		testSettings.Set(SyncSettings{Quantum: 0.05, TightPoolRatio: 0.1, Debounce: time.Hour})
		a, b := setup("100")

		setRQUsed(a, "95") // 池剩餘 5 < 10% → 收緊
		Eventually(rqHardCPU(b)).Should(Equal("5"))
		Eventually(gauge("psrq_sync_mode", "suite="+suite)).Should(Equal(1.0))

		setRQUsed(a, "96") // 變化 1 < 量化門檻 5，且 debounce 為 1 小時；收緊模式仍須立即寫
		Eventually(rqHardCPU(b)).Should(Equal("4"))
	})

	It("放鬆模式的 debounce：延後的寫入會在間隔後補上", func() {
		testSettings.Set(SyncSettings{TightPoolRatio: 0.1, Debounce: 2 * time.Second})
		a, b := setup("100")

		setRQUsed(a, "10") // 首次調整距建立不足 2s → 被 debounce，之後 requeue 補上
		Eventually(writes(suite, "skipped_debounced")).Should(BeNumerically(">=", 1))
		Eventually(rqHardCPU(b), "10s").Should(Equal("90"))
	})

	It("controller 自身的寫入不重觸發 reconcile（predicate 過濾）", func() {
		a, b := setup("100")
		setRQUsed(a, "30")
		Eventually(rqHardCPU(b)).Should(Equal("70"))
		// 寫入穩定後，受管 RQ 的 resourceVersion 不再變動（沒有 reconcile 迴圈在改寫）。
		rv := rqResourceVersion(b)()
		Consistently(rqResourceVersion(b), "2s").Should(Equal(rv))
	})

	It("偵測 drift：受管 RQ 被外部改動後修復並計數", func() {
		a, b := setup("100")
		setRQUsed(a, "20") // 讓 controller 寫過一次，建立 tracker 紀錄
		Eventually(rqHardCPU(b)).Should(Equal("80"))

		Eventually(func(g Gomega) {
			var rq corev1.ResourceQuota
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: b, Name: ManagedRQName}, &rq)).To(Succeed())
			rq.Spec.Hard = corev1.ResourceList{corev1.ResourceRequestsCPU: mustParse("999")}
			g.Expect(k8sClient.Update(ctx, &rq)).To(Succeed())
		}).Should(Succeed())

		Eventually(rqHardCPU(b)).Should(Equal("80"))
		Eventually(func() float64 {
			v, _ := metricValue("psrq_managed_rq_drift_total", "suite="+suite)
			return v
		}).Should(BeNumerically(">=", 1))
	})
})
