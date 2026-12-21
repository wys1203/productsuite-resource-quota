package metrics

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
)

const (
	reqCPU    = "requests.cpu"
	suiteName = "Team-Alpha"
)

func rl(kv ...string) corev1.ResourceList {
	l := corev1.ResourceList{}
	for i := 0; i < len(kv); i += 2 {
		l[corev1.ResourceName(kv[i])] = resource.MustParse(kv[i+1])
	}
	return l
}

// gather 回傳 metric 名稱 → (label 組合字串 → 值)。
func gather(t *testing.T, c *Collector) map[string]map[string]float64 {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(c); err != nil {
		t.Fatal(err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]float64{}
	for _, f := range families {
		out[f.GetName()] = map[string]float64{}
		for _, m := range f.GetMetric() {
			out[f.GetName()][labelKey(m.GetLabel())] = m.GetGauge().GetValue()
		}
	}
	return out
}

func labelKey(ls []*dto.LabelPair) string {
	var b strings.Builder
	for _, l := range ls {
		b.WriteString(l.GetName() + "=" + l.GetValue() + ",")
	}
	return b.String()
}

func newCollector(t *testing.T, objs ...client.Object) *Collector {
	t.Helper()
	s := scheme.Scheme
	if err := quotav1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return New(fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build(), "suite", 1.0, 2.0)
}

func TestSuiteMetricsFollowSnapshot(t *testing.T) {
	c := newCollector(t)
	c.Observe("p", SuiteSnapshot{
		Suite: suiteName, Hard: rl(reqCPU, "10", "limits.cpu", "0"),
		TotalUsed: rl(reqCPU, "4"), PoolRemaining: rl(reqCPU, "3"), FloorTotal: rl(reqCPU, "2"),
		FloorBudget: rl(reqCPU, "8"), Baseline: rl(reqCPU, "2"), FloorDemand: rl(reqCPU, "3"), Members: 2, Excluded: 1,
		Conditions: map[string]bool{quotav1alpha1.ConditionExceeded: true},
		Degraded:   []string{"keda_unavailable"},
		Namespaces: []NamespaceSnapshot{{Name: "a", Used: rl(reqCPU, "4"), Hard: rl(reqCPU, "9"), Demand: rl(reqCPU, "3"), Granted: rl(reqCPU, "2"), GateBlocked: GateBudget}},
	})
	got := gather(t, c)

	if v := got["psrq_suite_hard"]["resource=requests.cpu,suite=Team-Alpha,"]; v != 10 {
		t.Errorf("suite_hard = %v, want 10", v)
	}
	if v := got["psrq_suite_utilization_ratio"]["resource=requests.cpu,suite=Team-Alpha,"]; v != 0.4 {
		t.Errorf("utilization = %v, want 0.4", v)
	}
	if _, ok := got["psrq_suite_utilization_ratio"]["resource=limits.cpu,suite=Team-Alpha,"]; ok {
		t.Error("utilization must not be emitted when hard is 0")
	}
	if v := got["psrq_suite_floor_budget_ratio"]["resource=requests.cpu,suite=Team-Alpha,"]; v != 0.25 {
		t.Errorf("floor_budget_ratio = %v, want 0.25", v)
	}
	if v := got["psrq_suite_baseline_total"]["resource=requests.cpu,suite=Team-Alpha,"]; v != 2 {
		t.Errorf("baseline_total = %v, want 2", v)
	}
	if v := got["psrq_suite_floor_demand_ratio"]["resource=requests.cpu,suite=Team-Alpha,"]; v != 0.3 {
		t.Errorf("floor_demand_ratio = %v, want 0.3", v)
	}
	if _, ok := got["psrq_suite_floor_demand_ratio"]["resource=limits.cpu,suite=Team-Alpha,"]; ok {
		t.Error("floor_demand_ratio must not be emitted when hard is 0")
	}
	if v := got["psrq_suite_condition"]["suite=Team-Alpha,type=Exceeded,"]; v != 1 {
		t.Errorf("Exceeded condition = %v, want 1", v)
	}
	if v := got["psrq_suite_condition"]["suite=Team-Alpha,type=Ready,"]; v != 0 {
		t.Errorf("Ready condition = %v, want 0", v)
	}
	if v := got["psrq_floor_derivation_degraded"]["reason=keda_unavailable,suite=Team-Alpha,"]; v != 1 {
		t.Errorf("degraded = %v, want 1", v)
	}
	if v := got["psrq_namespace_floor_gate_blocked"]["gate=budget,namespace=a,suite=Team-Alpha,"]; v != 1 {
		t.Errorf("gate_blocked budget = %v, want 1", v)
	}
	if v := got["psrq_namespace_floor_gate_blocked"]["gate=pressure,namespace=a,suite=Team-Alpha,"]; v != 0 {
		t.Errorf("gate_blocked pressure = %v, want 0", v)
	}

	c.Forget("p")
	if _, ok := gather(t, c)["psrq_suite_hard"]; ok {
		t.Error("Forget must remove the suite's series")
	}
}

func TestGlobalMetrics(t *testing.T) {
	ns := func(name, suite string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"suite": suite}}}
	}
	psrq := func(name, suite, cpu string) *quotav1alpha1.ProductSuiteResourceQuota {
		return &quotav1alpha1.ProductSuiteResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       quotav1alpha1.ProductSuiteResourceQuotaSpec{ProductSuite: suite, Hard: rl(reqCPU, cpu)},
		}
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n"}, Status: corev1.NodeStatus{Allocatable: rl("cpu", "10", "memory", "10Gi")}}

	c := newCollector(t, ns("a", suiteName), ns("orphan", "Nobody"), psrq("p1", suiteName, "3"), psrq("p2", suiteName, "2"), node)
	got := gather(t, c)

	if v := got["psrq_orphan_namespaces"][""]; v != 1 {
		t.Errorf("orphan_namespaces = %v, want 1", v)
	}
	if v := got["psrq_duplicate_suite_conflicts"][""]; v != 1 {
		t.Errorf("duplicate_suite_conflicts = %v, want 1", v)
	}
	if v := got["psrq_cluster_committed_ratio"]["kind=requests,resource=cpu,"]; v != 0.5 {
		t.Errorf("committed_ratio = %v, want 0.5", v)
	}
}
