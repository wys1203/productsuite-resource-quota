package controller

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
)

func ptr[T any](v T) *T { return &v }

func mkNamespace(name, labelKey, suite string) {
	GinkgoHelper()
	Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{labelKey: suite}}})).To(Succeed())
}

func mkDeployment(ns, name string, replicas int32, surge int32) *appsv1.Deployment {
	GinkgoHelper()
	labels := map[string]string{"app": name}
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(replicas),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Strategy: appsv1.DeploymentStrategy{
				Type: appsv1.RollingUpdateDeploymentStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDeployment{
					MaxSurge:       ptr(intstr.FromInt32(surge)),
					MaxUnavailable: ptr(intstr.FromInt32(1)),
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "c", Image: "busybox",
					Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: mustParse("1")}},
				}}},
			},
		},
	}
	Expect(k8sClient.Create(ctx, d)).To(Succeed())
	return d
}

func scaleDeployment(d *appsv1.Deployment, replicas int32) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var cur appsv1.Deployment
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(d), &cur)).To(Succeed())
		cur.Spec.Replicas = ptr(replicas)
		g.Expect(k8sClient.Update(ctx, &cur)).To(Succeed())
	}).Should(Succeed())
}

func mkPSRQ(name, suite, hardCPU string) {
	GinkgoHelper()
	Expect(k8sClient.Create(ctx, &quotav1alpha1.ProductSuiteResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: quotav1alpha1.ProductSuiteResourceQuotaSpec{
			ProductSuite: suite,
			Hard:         corev1.ResourceList{corev1.ResourceRequestsCPU: mustParse(hardCPU)},
		},
	})).To(Succeed())
}

func floorStatusOf(psrq, ns string) func() quotav1alpha1.NamespaceFloorStatus {
	return func() quotav1alpha1.NamespaceFloorStatus {
		var p quotav1alpha1.ProductSuiteResourceQuota
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: psrq}, &p); err != nil {
			return quotav1alpha1.NamespaceFloorStatus{}
		}
		return p.Status.FloorsByNamespace[ns]
	}
}

func cpuOf(l corev1.ResourceList) string {
	q := l[corev1.ResourceRequestsCPU]
	return q.String()
}

func rqHardCPU(ns string) func() string {
	return func() string {
		var rq corev1.ResourceQuota
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: ManagedRQName}, &rq); err != nil {
			return "<none>"
		}
		return cpuOf(rq.Spec.Hard)
	}
}

func setRQUsed(ns, cpu string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var rq corev1.ResourceQuota
		g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: ManagedRQName}, &rq)).To(Succeed())
		rq.Status.Used = corev1.ResourceList{corev1.ResourceRequestsCPU: mustParse(cpu)}
		g.Expect(k8sClient.Status().Update(ctx, &rq)).To(Succeed())
	}).Should(Succeed())
}

func eventReasons(kind, name, namespace string) []string {
	var list corev1.EventList
	Expect(k8sClient.List(ctx, &list)).To(Succeed())
	var out []string
	for _, e := range list.Items {
		if e.InvolvedObject.Kind == kind && e.InvolvedObject.Name == name && e.InvolvedObject.Namespace == namespace {
			out = append(out, e.Reason)
		}
	}
	return out
}

var _ = Describe("Floor 推導層", func() {
	var suite string
	BeforeEach(func() { suite = fmt.Sprintf("FloorSuite%d", seq.Add(1)) })

	It("floor 隨 workload 宣告上升；Exceeded 期間低於 floor 的成員 hard 仍 ≥ floor（ADR-0011）", func() {
		a, b := fmt.Sprintf("f-a-%d", seq.Add(1)), fmt.Sprintf("f-b-%d", seq.Add(1))
		mkNamespace(a, testSuiteLabelKey, suite)
		mkNamespace(b, testSuiteLabelKey, suite)
		mkDeployment(a, "web", 2, 1) // demand = (2+1) × 1 = 3
		name := "psrq-" + a
		mkPSRQ(name, suite, "10")

		Eventually(func() string { return cpuOf(floorStatusOf(name, a)().Granted) }).Should(Equal("3"))
		Eventually(rqHardCPU(b)).Should(Equal("7")) // 池 = 10 − 3
		// 校準用指標：baseline 不含 surge（2），demand 含 surge（3）；demand/hard = 0.3。
		Eventually(gauge("psrq_suite_baseline_total", "suite="+suite, "resource=requests.cpu")).Should(Equal(2.0))
		Eventually(gauge("psrq_suite_floor_demand_ratio", "suite="+suite, "resource=requests.cpu")).Should(BeNumerically("~", 0.3, 0.001))

		setRQUsed(b, "10")
		Eventually(func(g Gomega) {
			var p quotav1alpha1.ProductSuiteResourceQuota
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &p)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(p.Status.Conditions, quotav1alpha1.ConditionExceeded)).To(BeTrue())
		}).Should(Succeed())
		// a 的 used 為 0、低於 floor 3：hard 仍保有 floor。
		Consistently(rqHardCPU(a), "2s").Should(Equal("3"))
		Expect(rqHardCPU(b)()).To(Equal("10"))
	})

	It("縮編 → 額度釋回共享池，其他成員 hard 上升", func() {
		a, b := fmt.Sprintf("f-c-%d", seq.Add(1)), fmt.Sprintf("f-d-%d", seq.Add(1))
		mkNamespace(a, testSuiteLabelKey, suite)
		mkNamespace(b, testSuiteLabelKey, suite)
		d := mkDeployment(a, "web", 3, 0) // demand 3
		name := "psrq-" + a
		mkPSRQ(name, suite, "10")
		Eventually(rqHardCPU(b)).Should(Equal("7"))

		scaleDeployment(d, 1)
		Eventually(func() string { return cpuOf(floorStatusOf(name, a)().Granted) }).Should(Equal("1"))
		Eventually(rqHardCPU(b)).Should(Equal("9"))
	})

	It("預算不足：部分授予、reason 與 FloorBudgetExhausted 正確，並雙發 FloorDemandUnmet", func() {
		a := fmt.Sprintf("f-e-%d", seq.Add(1))
		mkNamespace(a, testSuiteLabelKey, suite)
		mkDeployment(a, "big", 9, 0) // demand 9；預算 = 10 × 0.8 = 8
		name := "psrq-" + a
		mkPSRQ(name, suite, "10")

		Eventually(floorStatusOf(name, a)).Should(And(
			HaveField("Reason", quotav1alpha1.FloorReasonBudgetLimited),
			WithTransform(func(s quotav1alpha1.NamespaceFloorStatus) string { return cpuOf(s.Granted) }, Equal("8")),
			WithTransform(func(s quotav1alpha1.NamespaceFloorStatus) string { return cpuOf(s.Demand) }, Equal("9")),
		))
		Eventually(func(g Gomega) {
			var p quotav1alpha1.ProductSuiteResourceQuota
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &p)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(p.Status.Conditions, quotav1alpha1.ConditionFloorBudgetExhausted)).To(BeTrue())
		}).Should(Succeed())
		Eventually(func() []string { return eventReasons("ProductSuiteResourceQuota", name, "") }).Should(ContainElement("FloorDemandUnmet"))
		Eventually(func() []string { return eventReasons("ResourceQuota", ManagedRQName, a) }).Should(ContainElement("FloorDemandUnmet"))
	})

	It("禁用資源不變量：hard=0 時 granted 恆為 0，且標示需求未滿足", func() {
		a := fmt.Sprintf("f-f-%d", seq.Add(1))
		mkNamespace(a, testSuiteLabelKey, suite)
		mkDeployment(a, "web", 2, 0)
		name := "psrq-" + a
		mkPSRQ(name, suite, "0")

		Eventually(floorStatusOf(name, a)).Should(And(
			HaveField("Reason", quotav1alpha1.FloorReasonBudgetLimited),
			WithTransform(func(s quotav1alpha1.NamespaceFloorStatus) string { return cpuOf(s.Granted) }, Equal("0")),
		))
		Eventually(rqHardCPU(a)).Should(Equal("0"))
	})

	It("ScaledObject minReplicaCount: 0 以 1 計，scale-from-zero 不鎖死", func() {
		a := fmt.Sprintf("f-g-%d", seq.Add(1))
		mkNamespace(a, testSuiteLabelKey, suite)
		mkDeployment(a, "worker", 0, 1) // KEDA 已縮到 0；baseline 以 1 計 → (1+1) × 1 = 2
		so := &unstructured.Unstructured{Object: map[string]any{
			"spec": map[string]any{
				"scaleTargetRef":  map[string]any{"name": "worker"},
				"minReplicaCount": int64(0),
			},
		}}
		so.SetGroupVersionKind(scaledObjectGVK)
		so.SetNamespace(a)
		so.SetName("worker")
		Expect(k8sClient.Create(ctx, so)).To(Succeed())
		name := "psrq-" + a
		mkPSRQ(name, suite, "10")

		Eventually(func() string { return cpuOf(floorStatusOf(name, a)().Granted) }).Should(Equal("2"))
	})

	It("overrides 以人工值取代推導值", func() {
		a := fmt.Sprintf("f-h-%d", seq.Add(1))
		mkNamespace(a, testSuiteLabelKey, suite)
		name := "psrq-" + a
		Expect(k8sClient.Create(ctx, &quotav1alpha1.ProductSuiteResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: quotav1alpha1.ProductSuiteResourceQuotaSpec{
				ProductSuite: suite,
				Hard:         corev1.ResourceList{corev1.ResourceRequestsCPU: mustParse("10")},
				NamespaceFloors: &quotav1alpha1.NamespaceFloors{
					Overrides: map[string]corev1.ResourceList{a: {corev1.ResourceRequestsCPU: mustParse("4")}},
				},
			},
		})).To(Succeed())

		Eventually(func() string { return cpuOf(floorStatusOf(name, a)().Granted) }).Should(Equal("4"))
	})

	It("deriveNamespace：KEDA 讀取被關閉時降級，CRD 不存在時不降級", func() {
		a := fmt.Sprintf("f-i-%d", seq.Add(1))
		mkNamespace(a, testSuiteLabelKey+"-unused", suite)
		mkDeployment(a, "web", 1, 0)
		keys := []corev1.ResourceName{corev1.ResourceRequestsCPU}
		base := ProductSuiteResourceQuotaReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), APIReader: k8sClient}

		disabled := base
		disabled.Keda = KedaDisabled
		d, err := disabled.deriveNamespace(ctx, a, keys)
		Expect(err).NotTo(HaveOccurred())
		Expect(d.Degraded).To(ConsistOf("keda_unavailable"))

		absent := base
		absent.Keda = KedaAbsent
		d, err = absent.deriveNamespace(ctx, a, keys)
		Expect(err).NotTo(HaveOccurred())
		Expect(d.Degraded).To(BeEmpty())
		Expect(cpuOf(d.Demand)).To(Equal("1"))
	})
})
