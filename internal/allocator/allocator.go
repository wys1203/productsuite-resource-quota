/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package allocator 實作 PSRQ 的動態發配引擎（design.md §6.2）。
//
// 本套件是純函式的：不 import client-go、不碰 API server、不做 I/O，
// 輸入一份 suite 快照即算出各成員 namespace 的目標 hard。reconciler 是它的薄
// adapter（list 成員 → 讀受管 RQ 的 used → 呼叫 Allocate → 寫回受管 RQ 與 status）。
//
// 引擎不自己解析 spec.namespaceFloors：floor 以「已解析的 per-ns 表」餵進來，
// 讓 ADR-0012 的授予預算制與 ADR-0015 的推導層能插在解析層，引擎本體不改。
//
// 逐資源獨立計算，公式（design.md §6.2）：
//
//	共享池        = spec.hard − Σ floors(成員)
//	池內已用(i)   = max(used(i) − floor(i), 0)
//	池剩餘        = max(共享池 − Σ 池內已用, 0)
//	hard(i)      = used(i) + max(floor(i) − used(i), 0) + 池剩餘
//
// Exceeded 時公式不變——floor 優先（ADR-0011 Decision）：低於 floor 的成員仍可長到
// 自己的 floor，suite 總量在退化情境下可能暫時超過 hard。
//
// hard = 0 為合法設定，語意是「本 suite 完全禁用該資源」（design.md §5-2）：Σfloors
// 受預算閘門壓為 0，公式自然收斂到 hard(i) = used(i)——全新 suite 得 0、帶載加入者
// 凍結在當下用量。引擎不為此加特例，但**依賴**推導層維持「hard(r)=0 ⟹ granted(r)=0」
// 的不變量（design.md §6.1）；若被授予非零 floor，floor 優先會在禁用資源上開洞。
package allocator

import (
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Member 為單一成員 namespace 的用量快照。
//
// 呼叫端只傳入**成員**——例外 namespace（spec.excludedNamespaces）在此之前就被濾掉，
// 其用量不計入 suite 總量、也不會拿到受管 RQ（ADR-0010）。
type Member struct {
	// Namespace 為成員 namespace 名稱。
	Namespace string

	// Used 為該 namespace 受管 RQ 的 status.used 快照。
	// hard 沒有的 key 一律忽略；缺漏的 key 以 0 計。
	Used corev1.ResourceList
}

// Input 為單輪發配的輸入快照。
type Input struct {
	// Hard 為 suite 總額（spec.hard）。輸出的資源 key 域完全由它決定。
	Hard corev1.ResourceList

	// Members 為成員 namespace 的用量快照，順序不影響輸出。
	// 同一個 namespace 重複出現時只計一次（後者覆蓋前者）。
	Members []Member

	// Floors 為**已解析**的 per-ns floor 表，即 design.md §6.1 的 granted(i)。
	// key 為 namespace 名稱。未出現的成員底額為 0；非成員的條目一律忽略——
	// 共享池只計成員的 floors，overrides 列名但尚未加入的 ns 不預留池空間
	// （ADR-0011 Decision 4）。
	Floors map[string]corev1.ResourceList
}

// Result 為單輪發配的結果，逐資源獨立計算。
//
// 各 Quantity 的**數值**正確且唯一，但**字面格式**（DecimalSI / BinarySI）沿用輸入
// 的 used / floor，同一資源在不同 namespace 可能不一致。呼叫端比較新舊值時一律用
// Quantity.Cmp（語意比較），不可比字串——受管 RQ 的 no-op 偵測尤其依賴這點。
type Result struct {
	// HardByNamespace 為各成員受管 RQ 的目標 hard，key 域與 Input.Hard 相同。
	HardByNamespace map[string]corev1.ResourceList

	// TotalUsed 為全 suite 加總用量（Σ 成員 used）。
	TotalUsed corev1.ResourceList

	// FloorTotal 為 Σ floors(成員)，供 psrq_suite_floor_total 與預算閘門觀察。
	FloorTotal corev1.ResourceList

	// PoolRemaining 為共享池剩餘，供 psrq_suite_pool_remaining 與自適應同步判斷。
	PoolRemaining corev1.ResourceList

	// Overshoot 為 max(totalUsed − hard, 0)，即帳面超額量
	// （race window 與 floor 優先退化情境的實測，psrq_suite_overshoot）。
	Overshoot corev1.ResourceList

	// ExceededResources 為 totalUsed > 0 且 totalUsed ≥ hard 的資源，依 key 排序。
	// reconciler 依它寫 Exceeded condition（design.md §9）。
	ExceededResources []corev1.ResourceName
}

// Exceeded 回報是否至少有一項資源達到 totalUsed > 0 且 totalUsed ≥ hard。
func (r Result) Exceeded() bool {
	return len(r.ExceededResources) > 0
}

// IsExceeded 回報單一資源是否 totalUsed > 0 且 totalUsed ≥ hard。
func (r Result) IsExceeded(name corev1.ResourceName) bool {
	return slices.Contains(r.ExceededResources, name)
}

// Allocate 依 design.md §6.2 的發配公式算出各成員的目標 hard。
//
// 純函式：不改寫 in，回傳值不與 in 共用底層物件。相同輸入恆得相同輸出
// （成員與資源皆以名稱排序後計算），與 Members 的排列無關。
func Allocate(in Input) Result {
	snap := newSnapshot(in)

	res := Result{
		HardByNamespace:   make(map[string]corev1.ResourceList, len(snap.namespaces)),
		TotalUsed:         corev1.ResourceList{},
		FloorTotal:        corev1.ResourceList{},
		PoolRemaining:     corev1.ResourceList{},
		Overshoot:         corev1.ResourceList{},
		ExceededResources: []corev1.ResourceName{},
	}
	for _, ns := range snap.namespaces {
		res.HardByNamespace[ns] = corev1.ResourceList{}
	}

	for _, name := range slices.Sorted(maps.Keys(in.Hard)) {
		out := allocateResource(name, in.Hard[name], snap)

		for ns, q := range out.hards {
			res.HardByNamespace[ns][name] = q
		}
		res.TotalUsed[name] = out.totalUsed
		res.FloorTotal[name] = out.floorTotal
		res.PoolRemaining[name] = out.poolRemaining
		res.Overshoot[name] = out.overshoot
		if out.exceeded {
			res.ExceededResources = append(res.ExceededResources, name)
		}
	}

	return res
}

// snapshot 為去重且以名稱排序後的成員快照——發配公式的三個輸入恆同進同出。
type snapshot struct {
	namespaces []string
	used       map[string]corev1.ResourceList
	floors     map[string]corev1.ResourceList
}

func newSnapshot(in Input) snapshot {
	used := make(map[string]corev1.ResourceList, len(in.Members))
	for _, m := range in.Members {
		used[m.Namespace] = m.Used
	}
	return snapshot{
		namespaces: slices.Sorted(maps.Keys(used)),
		used:       used,
		floors:     in.Floors,
	}
}

// usedOf 取出成員的用量副本，缺漏時以 0 計。
func (s snapshot) usedOf(ns string, name corev1.ResourceName, format resource.Format) resource.Quantity {
	return lookup(s.used[ns], name, format)
}

// floorOf 取出成員的 floor 副本，缺漏時以 0 計——floor 表中未出現的成員底額為 0。
func (s snapshot) floorOf(ns string, name corev1.ResourceName, format resource.Format) resource.Quantity {
	return lookup(s.floors[ns], name, format)
}

// resourceOutcome 為單一資源的發配結果。
type resourceOutcome struct {
	hards         map[string]resource.Quantity
	totalUsed     resource.Quantity
	floorTotal    resource.Quantity
	poolRemaining resource.Quantity
	overshoot     resource.Quantity
	exceeded      bool
}

// allocateResource 對單一資源套用 design.md §6.2 的公式。
func allocateResource(name corev1.ResourceName, hard resource.Quantity, snap snapshot) resourceOutcome {
	format := hard.Format

	totalUsed := zeroLike(format)
	floorTotal := zeroLike(format)
	poolUsed := zeroLike(format)
	for _, ns := range snap.namespaces {
		used := snap.usedOf(ns, name, format)
		floor := snap.floorOf(ns, name, format)

		totalUsed.Add(used)
		floorTotal.Add(floor)
		// 池內已用(i) = max(used(i) − floor(i), 0)
		poolUsed.Add(positivePart(sub(used, floor)))
	}

	// 池剩餘 = max(共享池 − Σ 池內已用, 0)。共享池為負（預算閘門失效）時自然夾為 0。
	poolRemaining := positivePart(sub(sub(hard, floorTotal), poolUsed))

	hards := make(map[string]resource.Quantity, len(snap.namespaces))
	for _, ns := range snap.namespaces {
		used := snap.usedOf(ns, name, format)
		floor := snap.floorOf(ns, name, format)

		// hard(i) = used(i) + max(floor(i) − used(i), 0) + 池剩餘
		// DeepCopy 不可省：Quantity 的淺拷貝會與來源共用 inf.Dec，Add 就地改寫。
		h := used.DeepCopy()
		h.Add(positivePart(sub(floor, used)))
		h.Add(poolRemaining)
		hards[ns] = h
	}

	return resourceOutcome{
		hards:         hards,
		totalUsed:     totalUsed,
		floorTotal:    floorTotal,
		poolRemaining: poolRemaining,
		overshoot:     positivePart(sub(totalUsed, hard)),
		// Exceeded = totalUsed > 0 且 totalUsed ≥ hard（design.md §9）。
		// totalUsed > 0 只排除 hard=0 且無人使用的禁用資源——那是唯一一種
		// 「條件成立但無事可處置」的組合；hard>0 時 used=0 本就不滿足 0 ≥ hard。
		exceeded: totalUsed.Sign() > 0 && totalUsed.Cmp(hard) >= 0,
	}
}

// zeroLike 回傳指定格式的 0。
func zeroLike(format resource.Format) resource.Quantity {
	return *resource.NewQuantity(0, format)
}

// lookup 取出資源值的副本，缺漏時以 0 計。
func lookup(list corev1.ResourceList, name corev1.ResourceName, format resource.Format) resource.Quantity {
	if q, ok := list[name]; ok {
		return q.DeepCopy()
	}
	return zeroLike(format)
}

// sub 回傳 a − b，不改寫兩者。
func sub(a, b resource.Quantity) resource.Quantity {
	out := a.DeepCopy()
	out.Sub(b)
	return out
}

// positivePart 回傳 max(q, 0)。
func positivePart(q resource.Quantity) resource.Quantity {
	if q.Sign() < 0 {
		return zeroLike(q.Format)
	}
	return q
}
