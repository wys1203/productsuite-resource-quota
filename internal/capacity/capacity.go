// Package capacity 實作全域容量不變量（ADR-0004、design.md §4-3）：
//
//	Σ(所有 PSRQ 的 requests.*) ≤ cluster allocatable × requestsFactor
//	Σ(所有 PSRQ 的 limits.*)   ≤ cluster allocatable × limitsFactor
//
// webhook（寫入時檢查）與 controller（node 異動時重評）共用本套件，語意只有一份。
// 僅 CPU/memory；storage 沒有 node allocatable 對應概念，不在此檢查。
package capacity

import (
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// tracked 為參與檢查的 spec.hard key 及其對應的 node allocatable 資源。
var tracked = map[corev1.ResourceName]corev1.ResourceName{
	corev1.ResourceRequestsCPU:    corev1.ResourceCPU,
	corev1.ResourceRequestsMemory: corev1.ResourceMemory,
	corev1.ResourceLimitsCPU:      corev1.ResourceCPU,
	corev1.ResourceLimitsMemory:   corev1.ResourceMemory,
}

// Tracked 回報 key 是否參與全域容量檢查。
func Tracked(key corev1.ResourceName) bool {
	_, ok := tracked[key]
	return ok
}

// Allocatable 加總所有 node 的 CPU／memory allocatable（milli 單位）。
func Allocatable(nodes []corev1.Node) map[corev1.ResourceName]int64 {
	out := map[corev1.ResourceName]int64{}
	for _, n := range nodes {
		for _, r := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			if q, ok := n.Status.Allocatable[r]; ok {
				out[r] += q.MilliValue()
			}
		}
	}
	return out
}

// Violation 為單一 key 的總和超過上限。
type Violation struct {
	Key          corev1.ResourceName
	Sum          int64 // 所有 PSRQ 在此 key 的 hard 總和（milli）
	Allocatable  int64 // 對應資源的 cluster allocatable（milli）
	Factor       float64
	Limit        int64 // Allocatable × Factor
	resourceName corev1.ResourceName
}

// Message 為可讀的違規說明，含總和與上限。
func (v Violation) Message() string {
	return fmt.Sprintf("sum of %s across all PSRQs is %s, exceeding cluster allocatable %s x factor %g = %s",
		v.Key, format(v.Sum, v.resourceName), format(v.Allocatable, v.resourceName), v.Factor, format(v.Limit, v.resourceName))
}

// Check 計算 hards（全體 PSRQ 的 spec.hard）的總和是否超過上限，回傳依 key 排序的違規。
func Check(hards []corev1.ResourceList, allocatable map[corev1.ResourceName]int64, requestsFactor, limitsFactor float64) []Violation {
	sums := map[corev1.ResourceName]int64{}
	for _, h := range hards {
		for k, q := range h {
			if Tracked(k) {
				sums[k] += q.MilliValue()
			}
		}
	}
	var out []Violation
	for k, sum := range sums {
		res := tracked[k]
		factor := requestsFactor
		if strings.HasPrefix(string(k), "limits.") {
			factor = limitsFactor
		}
		limit := int64(float64(allocatable[res]) * factor)
		if sum > limit {
			out = append(out, Violation{Key: k, Sum: sum, Allocatable: allocatable[res], Factor: factor, Limit: limit, resourceName: res})
		}
	}
	slices.SortFunc(out, func(a, b Violation) int { return strings.Compare(string(a.Key), string(b.Key)) })
	return out
}

func format(milli int64, res corev1.ResourceName) string {
	f := resource.DecimalSI
	if res == corev1.ResourceMemory {
		f = resource.BinarySI
	}
	return resource.NewMilliQuantity(milli, f).String()
}
