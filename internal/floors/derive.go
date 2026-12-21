// Package floors 實作 floor 推導層（ADR-0015、design.md §6.1）：從 namespace 的
// workload 宣告推導 demand，再經壓力閘門與預算閘門得到 granted。
// 純函式，不碰 API server；發配引擎（internal/allocator）只收 granted 表。
package floors

import (
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	// ReasonLimitRangeMissing：有 container 未宣告某資源，且 namespace 無 LimitRange
	// 預設值可回落，推導值低估。
	ReasonLimitRangeMissing = "limitrange_missing"
	// ReasonKedaUnavailable：ScaledObject 不可讀，scale-to-zero 服務可能拿到 floor 0。
	ReasonKedaUnavailable = "keda_unavailable"
)

// ScaledObject 是 KEDA ScaledObject 中推導用到的欄位。
type ScaledObject struct {
	// TargetKind 為 scaleTargetRef.kind，空值等同 Deployment（KEDA 預設）。
	TargetKind string
	TargetName string
	// MinReplicaCount 為 nil 時依 KEDA 預設視為 0。
	MinReplicaCount *int32
}

// Defaults 為 namespace 內 LimitRange（type=Container）提供的預設值。
type Defaults struct {
	Request corev1.ResourceList
	Limit   corev1.ResourceList
}

// LimitDefaults 合併 namespace 內所有 LimitRange 的 container 預設值，同一資源以
// 名稱最小的 LimitRange 為準（確定性）。
func LimitDefaults(lrs []corev1.LimitRange) Defaults {
	sorted := slices.Clone(lrs)
	slices.SortFunc(sorted, func(a, b corev1.LimitRange) int { return strings.Compare(a.Name, b.Name) })
	d := Defaults{Request: corev1.ResourceList{}, Limit: corev1.ResourceList{}}
	for _, lr := range sorted {
		for _, item := range lr.Spec.Limits {
			if item.Type != corev1.LimitTypeContainer {
				continue
			}
			fillMissing(d.Request, item.DefaultRequest)
			fillMissing(d.Limit, item.Default)
		}
	}
	return d
}

func fillMissing(dst, src corev1.ResourceList) {
	for k, v := range src {
		if _, ok := dst[k]; !ok {
			dst[k] = v
		}
	}
}

// Inputs 為單一 namespace 的 workload 宣告快照。
type Inputs struct {
	Deployments   []appsv1.Deployment
	StatefulSets  []appsv1.StatefulSet
	HPAs          []autoscalingv2.HorizontalPodAutoscaler
	ScaledObjects []ScaledObject
	Defaults      Defaults
}

// Derivation 為單一 namespace 的推導結果。
type Derivation struct {
	// Demand 含 keys 內可推導的資源（requests／limits 的 cpu、memory）。
	// 儲存類 key 沒有 workload 副本語意，不在推導範圍。
	Demand corev1.ResourceList
	// Baseline 為未含 surge 的基準規模（Σ baseline × pod 資源量），與 Demand 同 key 域。
	// 供校準：hard 須滿足 Σbaseline ≤ hard × floorRatio ÷ (1 + surge)（ADR-0014）。
	Baseline corev1.ResourceList
	// Degraded 列出推導值可能低估的原因（去重、排序）。
	Degraded []string
}

// Derive 依 design.md §6.1 推導 namespace 的 floor 需求：
//
//	demand = Σ workloads: (baseline + surge) × pod 資源量
//
// Job / CronJob 沒有持續副本數，不在輸入內，自然得 0。
func Derive(in Inputs, keys []corev1.ResourceName) Derivation {
	type workload struct {
		base  int64
		count int64
		pod   corev1.PodSpec
	}
	workloads := make([]workload, 0, len(in.Deployments)+len(in.StatefulSets))
	for _, dep := range in.Deployments {
		base := baseline("Deployment", dep.Name, dep.Spec.Replicas, in)
		workloads = append(workloads, workload{base, base + deploymentSurge(dep, base), dep.Spec.Template.Spec})
	}
	for _, sts := range in.StatefulSets {
		// StatefulSet 逐一替換，無 surge。
		base := baseline("StatefulSet", sts.Name, sts.Spec.Replicas, in)
		workloads = append(workloads, workload{base, base, sts.Spec.Template.Spec})
	}

	demand, baselineTotals := corev1.ResourceList{}, corev1.ResourceList{}
	degraded := map[string]struct{}{}
	for _, key := range keys {
		qk, ok := parseKey(key)
		if !ok {
			continue
		}
		var total, baseTotal int64
		for _, w := range workloads {
			if w.count == 0 {
				continue
			}
			milli, missing := podMilli(w.pod, qk, in.Defaults)
			if missing {
				degraded[ReasonLimitRangeMissing] = struct{}{}
			}
			total += milli * w.count
			baseTotal += milli * w.base
		}
		demand[key] = *resource.NewMilliQuantity(total, qk.format())
		baselineTotals[key] = *resource.NewMilliQuantity(baseTotal, qk.format())
	}

	out := Derivation{Demand: demand, Baseline: baselineTotals}
	for r := range degraded {
		out.Degraded = append(out.Degraded, r)
	}
	slices.Sort(out.Degraded)
	return out
}

// baseline 為 workload 的基準副本數（design.md §6.1）：
// ScaledObject > HPA > 自身 replicas。有 autoscaler 管轄時下限為 1——
// scale-to-zero 的服務以 1 計，否則凍結時 hard 會被壓到 0，無法從零擴回
// （ADR-0011 情境 5）。
func baseline(kind, name string, replicas *int32, in Inputs) int64 {
	for _, so := range in.ScaledObjects {
		target := so.TargetKind
		if target == "" {
			target = "Deployment"
		}
		if target == kind && so.TargetName == name {
			var m int32
			if so.MinReplicaCount != nil {
				m = *so.MinReplicaCount
			}
			return int64(max(m, 1))
		}
	}
	for _, hpa := range in.HPAs {
		ref := hpa.Spec.ScaleTargetRef
		if ref.Kind == kind && ref.Name == name {
			m := int32(1)
			if hpa.Spec.MinReplicas != nil {
				m = *hpa.Spec.MinReplicas
			}
			return int64(max(m, 1))
		}
	}
	if replicas == nil {
		return 1
	}
	return int64(*replicas)
}

// deploymentSurge 為滾動更新期間額外的 pod 數：ceil(baseline × maxSurge)。
func deploymentSurge(dep appsv1.Deployment, base int64) int64 {
	if dep.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType {
		return 0
	}
	surge := intstr.FromString("25%") // Deployment 的預設值
	if ru := dep.Spec.Strategy.RollingUpdate; ru != nil && ru.MaxSurge != nil {
		surge = *ru.MaxSurge
	}
	n, err := intstr.GetScaledValueFromIntOrPercent(&surge, int(base), true)
	if err != nil || n < 0 {
		return 0
	}
	return int64(n)
}

// quotaKey 為可推導的 spec.hard key 拆解結果。
type quotaKey struct {
	limits bool
	res    corev1.ResourceName
}

func parseKey(k corev1.ResourceName) (quotaKey, bool) {
	switch k {
	case corev1.ResourceRequestsCPU:
		return quotaKey{false, corev1.ResourceCPU}, true
	case corev1.ResourceRequestsMemory:
		return quotaKey{false, corev1.ResourceMemory}, true
	case corev1.ResourceLimitsCPU:
		return quotaKey{true, corev1.ResourceCPU}, true
	case corev1.ResourceLimitsMemory:
		return quotaKey{true, corev1.ResourceMemory}, true
	}
	return quotaKey{}, false
}

func (k quotaKey) format() resource.Format {
	if k.res == corev1.ResourceMemory {
		return resource.BinarySI
	}
	return resource.DecimalSI
}

// podMilli 為單一 pod 在 quota 下的有效用量（milli 單位）：
// max(Σ containers, max initContainers)。missing 表示有 container 在宣告與
// LimitRange 預設都找不到該資源。
func podMilli(spec corev1.PodSpec, k quotaKey, d Defaults) (milli int64, missing bool) {
	var sum, maxInit int64
	for _, c := range spec.Containers {
		v, ok := containerMilli(c, k, d)
		missing = missing || !ok
		sum += v
	}
	for _, c := range spec.InitContainers {
		v, ok := containerMilli(c, k, d)
		missing = missing || !ok
		maxInit = max(maxInit, v)
	}
	return max(sum, maxInit), missing
}

// containerMilli 解析單一 container 的用量。requests 缺漏時 K8s 預設為 limit，
// 再回落 LimitRange 的 defaultRequest／default；limits 缺漏回落 LimitRange 的 default。
func containerMilli(c corev1.Container, k quotaKey, d Defaults) (int64, bool) {
	var order []corev1.ResourceList
	if k.limits {
		order = []corev1.ResourceList{c.Resources.Limits, d.Limit}
	} else {
		order = []corev1.ResourceList{c.Resources.Requests, c.Resources.Limits, d.Request, d.Limit}
	}
	for _, list := range order {
		if q, ok := list[k.res]; ok {
			return q.MilliValue(), true
		}
	}
	return 0, false
}
