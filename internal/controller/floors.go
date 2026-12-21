package controller

import (
	"context"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
	"github.com/wys1203/productsuite-resource-quota/internal/allocator"
	"github.com/wys1203/productsuite-resource-quota/internal/floors"
)

// floorOutcome 為單輪 floor 推導層的產出。
type floorOutcome struct {
	// floors 為 granted 表，直接餵給發配引擎。
	floors map[string]corev1.ResourceList
	grants map[string]floors.Grant
	// degraded 為各 namespace 推導值可能低估的原因。
	degraded map[string][]string
	// baseline 為各 namespace 未含 surge 的基準規模（校準用，見 metrics psrq_suite_baseline_total）。
	baseline map[string]corev1.ResourceList
}

// deriveFloors 執行 design.md §7 步驟 4：逐 ns 推導 demand → 壓力閘門 → 預算閘門 → granted。
// 壓力閘門用上一輪的 granted 搭配本輪 used 判斷，避免以本輪結果當條件的自我參照。
func (r *ProductSuiteResourceQuotaReconciler) deriveFloors(ctx context.Context, psrq *quotav1alpha1.ProductSuiteResourceQuota, members memberSet, snapshot []allocator.Member) (floorOutcome, error) {
	out := floorOutcome{degraded: map[string][]string{}, baseline: map[string]corev1.ResourceList{}}

	keys := make([]corev1.ResourceName, 0, len(psrq.Spec.Hard))
	for k := range psrq.Spec.Hard {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var overrides map[string]corev1.ResourceList
	if psrq.Spec.NamespaceFloors != nil {
		overrides = psrq.Spec.NamespaceFloors.Overrides
	}

	prevFloors := map[string]corev1.ResourceList{}
	claims := make([]floors.Claim, 0, len(snapshot))
	for _, m := range snapshot {
		prev := psrq.Status.FloorsByNamespace[m.Namespace].Granted
		prevFloors[m.Namespace] = prev

		d, err := r.deriveNamespace(ctx, m.Namespace, keys)
		if err != nil {
			return out, err
		}
		demand := d.Demand
		out.baseline[m.Namespace] = d.Baseline
		for k, v := range overrides[m.Namespace] {
			if _, ok := psrq.Spec.Hard[k]; ok {
				demand[k] = v
			}
		}
		if len(d.Degraded) > 0 {
			out.degraded[m.Namespace] = d.Degraded
		}
		claims = append(claims, floors.Claim{Namespace: m.Namespace, Demand: demand, Prev: prev})
	}
	slices.SortFunc(claims, func(a, b floors.Claim) int {
		if c := members.created[a.Namespace].Compare(members.created[b.Namespace].Time); c != 0 {
			return c
		}
		return stringsCompare(a.Namespace, b.Namespace)
	})

	pressure := allocator.Allocate(allocator.Input{Hard: psrq.Spec.Hard, Members: snapshot, Floors: prevFloors})
	open := map[corev1.ResourceName]bool{}
	for k := range psrq.Spec.Hard {
		pool := pressure.PoolRemaining[k]
		open[k] = pool.Sign() > 0 && !pressure.IsExceeded(k)
	}

	out.grants = floors.Allocate(floors.GrantInput{
		Hard: psrq.Spec.Hard, FloorRatio: r.FloorRatio, Claims: claims, PressureOpen: open,
	})
	out.floors = make(map[string]corev1.ResourceList, len(out.grants))
	for ns, g := range out.grants {
		if g.Reason == quotav1alpha1.FloorReasonSatisfied && len(out.degraded[ns]) > 0 {
			g.Reason = quotav1alpha1.FloorReasonDerivationDegraded
			out.grants[ns] = g
		}
		out.floors[ns] = g.Granted
	}
	return out, nil
}

func stringsCompare(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// deriveNamespace 讀取 namespace 內的 workload 宣告並推導 demand。
func (r *ProductSuiteResourceQuotaReconciler) deriveNamespace(ctx context.Context, ns string, keys []corev1.ResourceName) (floors.Derivation, error) {
	var (
		deps appsv1.DeploymentList
		stss appsv1.StatefulSetList
		hpas autoscalingv2.HorizontalPodAutoscalerList
		lrs  corev1.LimitRangeList
	)
	in := client.InNamespace(ns)
	for _, l := range []client.ObjectList{&deps, &stss, &hpas, &lrs} {
		if err := r.List(ctx, l, in); err != nil {
			return floors.Derivation{}, err
		}
	}

	inputs := floors.Inputs{
		Deployments: deps.Items, StatefulSets: stss.Items, HPAs: hpas.Items,
		Defaults: floors.LimitDefaults(lrs.Items),
	}
	var kedaDegraded bool
	switch r.Keda {
	case KedaEnabled:
		sos, err := listScaledObjects(ctx, r.APIReader, ns)
		if err != nil {
			logf.FromContext(ctx).Error(err, "Failed to list ScaledObjects, falling back to workload replicas", "namespace", ns)
			kedaDegraded = true
		}
		inputs.ScaledObjects = sos
	case KedaDisabled:
		kedaDegraded = true
	}

	d := floors.Derive(inputs, keys)
	if kedaDegraded {
		d.Degraded = append(d.Degraded, floors.ReasonKedaUnavailable)
		slices.Sort(d.Degraded)
	}
	return d, nil
}

// floorStatuses 轉成 status.floorsByNamespace。
func floorStatuses(grants map[string]floors.Grant) map[string]quotav1alpha1.NamespaceFloorStatus {
	out := make(map[string]quotav1alpha1.NamespaceFloorStatus, len(grants))
	for ns, g := range grants {
		out[ns] = quotav1alpha1.NamespaceFloorStatus{Granted: g.Granted, Demand: g.Demand, Reason: g.Reason}
	}
	return out
}

// anyUnmet 回報是否有任何成員 demand > granted。
func anyUnmet(grants map[string]floors.Grant) bool {
	for _, g := range grants {
		if g.Unmet() {
			return true
		}
	}
	return false
}
