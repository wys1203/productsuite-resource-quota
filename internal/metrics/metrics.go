// Package metrics 曝光 observability.md 定義的 psrq_ 指標。
//
// 狀態型指標以 Collector 在 scrape 時輸出，而不是在 reconcile 內 Set／Delete：
// PSRQ 刪除或成員離開時不會殘留過期的 label 組合。逐 suite 的快照由 reconcile 寫入，
// 與 API 狀態相關的全域指標（orphan、全域容量、重複 suite）在 scrape 時讀 cache 現算。
package metrics

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
	"github.com/wys1203/productsuite-resource-quota/internal/capacity"
)

// Gate 為 floor 上調被擋住的閘門名稱（psrq_namespace_floor_gate_blocked 的 gate label）。
const (
	GatePressure = "pressure"
	GateBudget   = "budget"
)

// NamespaceSnapshot 為單一成員 namespace 的快照。
type NamespaceSnapshot struct {
	Name    string
	Used    corev1.ResourceList
	Hard    corev1.ResourceList
	Demand  corev1.ResourceList
	Granted corev1.ResourceList
	// GateBlocked 為空表示 floor 上調未被擋住。
	GateBlocked string
}

// SuiteSnapshot 為單一 PSRQ 最近一輪 reconcile 的快照。
type SuiteSnapshot struct {
	Suite         string
	Hard          corev1.ResourceList
	TotalUsed     corev1.ResourceList
	PoolRemaining corev1.ResourceList
	FloorTotal    corev1.ResourceList
	Overshoot     corev1.ResourceList
	// FloorBudget 為 hard × floorRatio，用來算 floor_budget_ratio。
	FloorBudget corev1.ResourceList
	// Baseline 為 Σ 成員 baseline（未含 surge）；FloorDemand 為 Σ 成員 floor 需求（含 surge 與 overrides）。
	// 兩者除以 hard 即校準 floorRatio 所需的實測值（Issue #3）。
	Baseline    corev1.ResourceList
	FloorDemand corev1.ResourceList
	Members     int
	Excluded    int
	// Conditions 為四種 condition type 是否為 True。
	Conditions map[string]bool
	// Degraded 為推導層降級原因（去重）。
	Degraded   []string
	Namespaces []NamespaceSnapshot
	// SyncTight 為自適應同步當前檔位：true 收緊（逐事件立即寫回）、false 放鬆。
	SyncTight bool
}

// Collector 實作 prometheus.Collector。
type Collector struct {
	reader         client.Reader
	suiteLabelKey  string
	requestsFactor float64
	limitsFactor   float64

	mu     sync.RWMutex
	suites map[string]SuiteSnapshot // key 為 PSRQ 名稱

	descs  descs
	writes *prometheus.CounterVec
	drift  *prometheus.CounterVec
}

// New 建立 Collector。reader 應為 manager 的 cache client（scrape 時讀取，不打 API server）。
func New(reader client.Reader, suiteLabelKey string, requestsFactor, limitsFactor float64) *Collector {
	return &Collector{
		reader: reader, suiteLabelKey: suiteLabelKey,
		requestsFactor: requestsFactor, limitsFactor: limitsFactor,
		suites: map[string]SuiteSnapshot{}, descs: newDescs(),
		writes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "psrq_managed_rq_writes_total",
			Help: "Managed ResourceQuota writes by result.",
		}, []string{labelSuite, "result"}),
		drift: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "psrq_managed_rq_drift_total",
			Help: "Managed ResourceQuotas modified out of band and repaired.",
		}, []string{labelSuite}),
	}
}

// CountWrite 累計受管 RQ 的寫入結果（updated／skipped_noop／skipped_quantized／skipped_debounced／error）。
func (c *Collector) CountWrite(suite, result string) { c.writes.WithLabelValues(suite, result).Inc() }

// CountDrift 累計受管 RQ 被外部修改而被修復的次數。
func (c *Collector) CountDrift(suite string) { c.drift.WithLabelValues(suite).Inc() }

// Observe 記錄 PSRQ 最近一輪的快照。
func (c *Collector) Observe(psrq string, s SuiteSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.suites[psrq] = s
}

// Forget 移除 PSRQ 的快照（PSRQ 刪除或不再發配）。
func (c *Collector) Forget(psrq string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.suites, psrq)
}

// Describe implements prometheus.Collector.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range c.descs.all() {
		ch <- d
	}
	c.writes.Describe(ch)
	c.drift.Describe(ch)
}

// Collect implements prometheus.Collector.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	c.mu.RLock()
	names := make([]string, 0, len(c.suites))
	for n := range c.suites {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		c.collectSuite(ch, c.suites[n])
	}
	c.mu.RUnlock()

	c.collectGlobal(ch)
	c.writes.Collect(ch)
	c.drift.Collect(ch)
}

func (c *Collector) collectSuite(ch chan<- prometheus.Metric, s SuiteSnapshot) {
	d := c.descs
	for _, r := range sortedKeys(s.Hard) {
		hard := float(s.Hard[r])
		emit(ch, d.suiteHard, hard, s.Suite, string(r))
		emit(ch, d.suiteUsed, float(s.TotalUsed[r]), s.Suite, string(r))
		// hard = 0（禁用資源）沒有使用率可言，不輸出（observability.md §1）。
		if hard > 0 {
			emit(ch, d.suiteUtilization, float(s.TotalUsed[r])/hard, s.Suite, string(r))
		}
		emit(ch, d.suitePool, float(s.PoolRemaining[r]), s.Suite, string(r))
		emit(ch, d.suiteFloorTotal, float(s.FloorTotal[r]), s.Suite, string(r))
		emit(ch, d.suiteOvershoot, float(s.Overshoot[r]), s.Suite, string(r))
		emit(ch, d.suiteBaseline, float(s.Baseline[r]), s.Suite, string(r))
		if hard > 0 {
			emit(ch, d.suiteFloorDemandRatio, float(s.FloorDemand[r])/hard, s.Suite, string(r))
		}
		if budget := float(s.FloorBudget[r]); budget > 0 {
			emit(ch, d.suiteFloorBudgetRatio, float(s.FloorTotal[r])/budget, s.Suite, string(r))
		}
	}
	emit(ch, d.syncMode, boolFloat(s.SyncTight), s.Suite)
	emit(ch, d.suiteMembers, float64(s.Members), s.Suite)
	emit(ch, d.suiteExcluded, float64(s.Excluded), s.Suite)
	for _, t := range conditionTypes {
		emit(ch, d.suiteCondition, boolFloat(s.Conditions[t]), s.Suite, t)
	}
	for _, reason := range s.Degraded {
		emit(ch, d.degraded, 1, s.Suite, reason)
	}
	for _, ns := range s.Namespaces {
		for _, r := range sortedKeys(s.Hard) {
			emit(ch, d.nsUsed, float(ns.Used[r]), s.Suite, ns.Name, string(r))
			emit(ch, d.nsHard, float(ns.Hard[r]), s.Suite, ns.Name, string(r))
			emit(ch, d.nsDemand, float(ns.Demand[r]), s.Suite, ns.Name, string(r))
			emit(ch, d.nsGranted, float(ns.Granted[r]), s.Suite, ns.Name, string(r))
		}
		for _, gate := range []string{GatePressure, GateBudget} {
			emit(ch, d.nsGateBlocked, boolFloat(ns.GateBlocked == gate), s.Suite, ns.Name, gate)
		}
	}
}

// collectGlobal 輸出需讀取 API 狀態的指標：orphan namespace、全域容量餘裕、重複 suite。
func (c *Collector) collectGlobal(ch chan<- prometheus.Metric) {
	ctx := context.Background()
	var psrqs quotav1alpha1.ProductSuiteResourceQuotaList
	if err := c.reader.List(ctx, &psrqs); err != nil {
		return
	}

	bySuite := map[string]int{}
	hards := make([]corev1.ResourceList, 0, len(psrqs.Items))
	for _, p := range psrqs.Items {
		bySuite[p.Spec.ProductSuite]++
		hards = append(hards, p.Spec.Hard)
	}
	dup := 0
	for _, n := range bySuite {
		dup += n - 1
	}
	emit(ch, c.descs.duplicates, float64(dup))

	var nsList corev1.NamespaceList
	if err := c.reader.List(ctx, &nsList); err == nil {
		orphans := 0
		for _, ns := range nsList.Items {
			if suite, ok := ns.Labels[c.suiteLabelKey]; ok && bySuite[suite] == 0 {
				orphans++
			}
		}
		emit(ch, c.descs.orphans, float64(orphans))
	}

	var nodes corev1.NodeList
	if err := c.reader.List(ctx, &nodes); err == nil {
		alloc := capacity.Allocatable(nodes.Items)
		for _, kind := range []string{"requests", "limits"} {
			factor := c.requestsFactor
			if kind == "limits" {
				factor = c.limitsFactor
			}
			for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
				var sum int64
				for _, h := range hards {
					q := h[corev1.ResourceName(kind+"."+string(res))]
					sum += q.MilliValue()
				}
				if limit := float64(alloc[res]) * factor; limit > 0 {
					emit(ch, c.descs.committedRatio, float64(sum)/limit, string(res), kind)
				}
			}
		}
	}
}

var conditionTypes = []string{
	quotav1alpha1.ConditionReady, quotav1alpha1.ConditionExceeded,
	quotav1alpha1.ConditionClusterOvercommitted, quotav1alpha1.ConditionFloorBudgetExhausted,
}

func emit(ch chan<- prometheus.Metric, d *prometheus.Desc, v float64, labels ...string) {
	ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
}

func float(q resource.Quantity) float64 { return q.AsApproximateFloat64() }

func boolFloat(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func sortedKeys(l corev1.ResourceList) []corev1.ResourceName {
	keys := make([]corev1.ResourceName, 0, len(l))
	for k := range l {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b corev1.ResourceName) int { return strings.Compare(string(a), string(b)) })
	return keys
}
