package floors

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
)

// Claim 為單一 namespace 的授予請求。
type Claim struct {
	Namespace string
	// Demand 為推導（含 overrides）出的需求。
	Demand corev1.ResourceList
	// Prev 為上一輪已授予的量。
	Prev corev1.ResourceList
}

// GrantInput 為單輪授予的輸入。
type GrantInput struct {
	// Hard 為 spec.hard；結果的資源 key 域限於它。
	Hard corev1.ResourceList
	// FloorRatio 為預算閘門比例（flag --floor-ratio）。
	FloorRatio float64
	// Claims 依先到先服務順序排列；順序決定釋出預算時誰先被補齊。
	Claims []Claim
	// PressureOpen 為壓力閘門逐資源的開關（池剩餘 > 0 且非 Exceeded）。
	// 缺漏的資源視為關閉（保守）。
	PressureOpen map[corev1.ResourceName]bool
}

// Grant 為單一 namespace 的授予結果。
type Grant struct {
	Granted corev1.ResourceList
	Demand  corev1.ResourceList
	// Reason 為 quotav1alpha1.FloorReason* 之一；Satisfied 表示 demand 全數授予。
	Reason string
}

// Unmet 回報是否有任何資源 demand > granted。
func (g Grant) Unmet() bool {
	return g.Reason == quotav1alpha1.FloorReasonBudgetLimited || g.Reason == quotav1alpha1.FloorReasonPressureHeld
}

// Allocate 依 design.md §6.1 的兩道閘門與授予規則算出各 namespace 的 granted：
//
//   - 向下調整隨時生效：granted ≤ min(prev, demand)。
//   - 向上調整需壓力閘門放行，且受預算 hard × floorRatio 節制；預算不足時部分授予。
//   - 已授予只隨該 namespace 自己的宣告變動，不因他人動作縮水。
//   - 禁用資源不變量：hard(r) = 0 ⟹ 所有 granted(r) = 0。
func Allocate(in GrantInput) map[string]Grant {
	out := make(map[string]Grant, len(in.Claims))
	for _, c := range in.Claims {
		out[c.Namespace] = Grant{Granted: corev1.ResourceList{}, Demand: corev1.ResourceList{}}
	}
	budgetLimited := map[string]bool{}
	pressureHeld := map[string]bool{}

	for _, name := range sortedKeys(in) {
		hard, ok := in.Hard[name]
		if !ok {
			continue
		}
		budget := int64(float64(hard.MilliValue()) * in.FloorRatio)
		format := hard.Format

		granted := make([]int64, len(in.Claims))
		demand := make([]int64, len(in.Claims))
		var sum int64
		for i, c := range in.Claims {
			demand[i] = milliOf(c.Demand, name)
			granted[i] = min(milliOf(c.Prev, name), demand[i])
			if budget == 0 {
				granted[i] = 0
			}
			sum += granted[i]
		}
		left := max(budget-sum, 0)
		for i, c := range in.Claims {
			if demand[i] <= granted[i] {
				continue
			}
			if !in.PressureOpen[name] {
				pressureHeld[c.Namespace] = true
				continue
			}
			give := min(demand[i]-granted[i], left)
			granted[i] += give
			left -= give
			if granted[i] < demand[i] {
				budgetLimited[c.Namespace] = true
			}
		}
		for i, c := range in.Claims {
			g := out[c.Namespace]
			g.Granted[name] = *resource.NewMilliQuantity(granted[i], format)
			g.Demand[name] = *resource.NewMilliQuantity(demand[i], format)
			if budget == 0 && demand[i] > 0 {
				budgetLimited[c.Namespace] = true
			}
		}
	}

	for ns, g := range out {
		switch {
		case budgetLimited[ns]:
			g.Reason = quotav1alpha1.FloorReasonBudgetLimited
		case pressureHeld[ns]:
			g.Reason = quotav1alpha1.FloorReasonPressureHeld
		default:
			g.Reason = quotav1alpha1.FloorReasonSatisfied
		}
		out[ns] = g
	}
	return out
}

// sortedKeys 回傳需要處理的資源：hard 內且在任一 claim 的 demand 或 prev 出現者。
func sortedKeys(in GrantInput) []corev1.ResourceName {
	seen := map[corev1.ResourceName]struct{}{}
	for _, c := range in.Claims {
		for k := range c.Demand {
			seen[k] = struct{}{}
		}
		for k := range c.Prev {
			seen[k] = struct{}{}
		}
	}
	var keys []corev1.ResourceName
	for k := range seen {
		if _, ok := in.Hard[k]; ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

func milliOf(l corev1.ResourceList, k corev1.ResourceName) int64 {
	q, ok := l[k]
	if !ok {
		return 0
	}
	return q.MilliValue()
}
