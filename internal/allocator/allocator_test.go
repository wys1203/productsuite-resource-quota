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

package allocator_test

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/wys1203/productsuite-resource-quota/internal/allocator"
)

const cpuKey = corev1.ResourceRequestsCPU

// 測試中反覆出現的成員 namespace 名稱。
const (
	nsKeda     = "team-a-autoscaler"
	nsReloader = "team-a-reloader"
	nsSandbox  = "team-a-sandbox"
	nsOperator = "team-a-operator"
	nsBatch    = "team-a-batch"
)

// rl 以 key/value 交錯的字串建構 ResourceList，例：rl("requests.cpu", "20")。
func rl(kv ...string) corev1.ResourceList {
	if len(kv)%2 != 0 {
		panic("rl 需要成對的 key/value")
	}
	out := corev1.ResourceList{}
	for i := 0; i < len(kv); i += 2 {
		out[corev1.ResourceName(kv[i])] = resource.MustParse(kv[i+1])
	}
	return out
}

// cpu 是單一 requests.cpu 資源的捷徑。
func cpu(v string) corev1.ResourceList {
	return corev1.ResourceList{cpuKey: resource.MustParse(v)}
}

// member 建構一筆成員用量快照。
func member(ns, usedCPU string) allocator.Member {
	return allocator.Member{Namespace: ns, Used: cpu(usedCPU)}
}

// floorsCPU 建構只含 requests.cpu 的 floor 表。
func floorsCPU(kv ...string) map[string]corev1.ResourceList {
	if len(kv)%2 != 0 {
		panic("floorsCPU 需要成對的 ns/value")
	}
	out := map[string]corev1.ResourceList{}
	for i := 0; i < len(kv); i += 2 {
		out[kv[i]] = cpu(kv[i+1])
	}
	return out
}

// equalRL 以數值（非字面格式）比較兩個 ResourceList。
func equalRL(a, b corev1.ResourceList) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || av.Cmp(bv) != 0 {
			return false
		}
	}
	return true
}

func formatRL(l corev1.ResourceList) string {
	keys := slices.Sorted(maps.Keys(l))
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := l[k]
		parts = append(parts, fmt.Sprintf("%s=%s", k, v.String()))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// assertHards 比對逐 ns 的目標 hard。
func assertHards(t *testing.T, got, want map[string]corev1.ResourceList) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("hard 的 ns 數不符：got %d 個 (%v)、want %d 個 (%v)",
			len(got), slices.Sorted(maps.Keys(got)), len(want), slices.Sorted(maps.Keys(want)))
	}
	for _, ns := range slices.Sorted(maps.Keys(want)) {
		g, ok := got[ns]
		if !ok {
			t.Errorf("hard[%s] 缺漏，want %s", ns, formatRL(want[ns]))
			continue
		}
		if !equalRL(g, want[ns]) {
			t.Errorf("hard[%s] = %s，want %s", ns, formatRL(g), formatRL(want[ns]))
		}
	}
	for _, ns := range slices.Sorted(maps.Keys(got)) {
		if _, ok := want[ns]; !ok {
			t.Errorf("hard[%s] = %s 為非預期的 ns", ns, formatRL(got[ns]))
		}
	}
}

// allocCase 是 §6 發配公式的表格驅動測試案例。
type allocCase struct {
	name string
	// doc 標註本案例對應的設計文件性質或 ADR 情境。
	doc               string
	in                allocator.Input
	wantHards         map[string]corev1.ResourceList
	wantTotalUsed     corev1.ResourceList
	wantFloorTotal    corev1.ResourceList
	wantPoolRemaining corev1.ResourceList
	wantOvershoot     corev1.ResourceList
	wantExceeded      []corev1.ResourceName
}

// assertCore 比對每個案例都必查的三項：逐 ns 的目標 hard、totalUsed、Exceeded。
func assertCore(
	t *testing.T,
	got allocator.Result,
	wantHards map[string]corev1.ResourceList,
	wantTotalUsed corev1.ResourceList,
	wantExceeded bool,
) {
	t.Helper()
	assertHards(t, got.HardByNamespace, wantHards)
	if !equalRL(got.TotalUsed, wantTotalUsed) {
		t.Errorf("totalUsed = %s，want %s", formatRL(got.TotalUsed), formatRL(wantTotalUsed))
	}
	if got.Exceeded() != wantExceeded {
		t.Errorf("Exceeded() = %v，want %v（totalUsed=%s）",
			got.Exceeded(), wantExceeded, formatRL(got.TotalUsed))
	}
}

func runAllocCases(t *testing.T, cases []allocCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Log(tc.doc)
			got := allocator.Allocate(tc.in)

			wantExceeded := tc.wantExceeded
			if wantExceeded == nil {
				wantExceeded = []corev1.ResourceName{}
			}
			assertCore(t, got, tc.wantHards, tc.wantTotalUsed, len(wantExceeded) > 0)

			if tc.wantFloorTotal != nil && !equalRL(got.FloorTotal, tc.wantFloorTotal) {
				t.Errorf("floorTotal = %s，want %s", formatRL(got.FloorTotal), formatRL(tc.wantFloorTotal))
			}
			if !equalRL(got.PoolRemaining, tc.wantPoolRemaining) {
				t.Errorf("poolRemaining = %s，want %s", formatRL(got.PoolRemaining), formatRL(tc.wantPoolRemaining))
			}
			if tc.wantOvershoot != nil && !equalRL(got.Overshoot, tc.wantOvershoot) {
				t.Errorf("overshoot = %s，want %s", formatRL(got.Overshoot), formatRL(tc.wantOvershoot))
			}

			if !slices.Equal(got.ExceededResources, wantExceeded) {
				t.Errorf("exceededResources = %v，want %v", got.ExceededResources, wantExceeded)
			}
			for _, name := range wantExceeded {
				if !got.IsExceeded(name) {
					t.Errorf("IsExceeded(%s) = false，want true", name)
				}
			}
		})
	}
}

// TestAllocate_SharedPoolOnly 覆蓋 floors 全 0 的退化情境（design.md §6.2 末條）。
func TestAllocate_SharedPoolOnly(t *testing.T) {
	runAllocCases(t, []allocCase{
		{
			name: "floors 全部未設定——退化為純共享池",
			doc:  "design.md §6.2「所有 floors 為 0（或未設定 namespaceFloors）時退化為純共享池」",
			in: allocator.Input{
				Hard:    cpu("20"),
				Members: []allocator.Member{member("a", "5"), member("b", "3")},
			},
			wantHards: map[string]corev1.ResourceList{
				"a": cpu("17"), // 5 + 0 + 12
				"b": cpu("15"), // 3 + 0 + 12
			},
			wantTotalUsed:     cpu("8"),
			wantFloorTotal:    cpu("0"),
			wantPoolRemaining: cpu("12"),
			wantOvershoot:     cpu("0"),
		},
		{
			name: "floors 顯式為 0 與未設定等價",
			doc:  "design.md §6.2 同上——floor 表中未出現的 ns 底額為 0",
			in: allocator.Input{
				Hard:    cpu("20"),
				Members: []allocator.Member{member("a", "5"), member("b", "3")},
				Floors:  floorsCPU("a", "0", "b", "0"),
			},
			wantHards: map[string]corev1.ResourceList{
				"a": cpu("17"),
				"b": cpu("15"),
			},
			wantTotalUsed:     cpu("8"),
			wantFloorTotal:    cpu("0"),
			wantPoolRemaining: cpu("12"),
			wantOvershoot:     cpu("0"),
		},
		{
			name: "純共享池耗盡——自然凍結，hard 收斂到 used",
			doc:  "design.md §6.2「自然凍結」：池剩餘歸零時 hard(i) 收斂到 used(i)",
			in: allocator.Input{
				Hard:    cpu("20"),
				Members: []allocator.Member{member("a", "14"), member("b", "6")},
			},
			wantHards: map[string]corev1.ResourceList{
				"a": cpu("14"),
				"b": cpu("6"),
			},
			wantTotalUsed:     cpu("20"),
			wantFloorTotal:    cpu("0"),
			wantPoolRemaining: cpu("0"),
			wantOvershoot:     cpu("0"),
			wantExceeded:      []corev1.ResourceName{cpuKey},
		},
	})
}

// TestAllocate_DesignExample 逐列重現 design.md §6.3 的數值示例。
func TestAllocate_DesignExample(t *testing.T) {
	// Suite 總額 requests.cpu: 20，已授予 floors：keda=8、reloader=4 → 共享池 = 8。
	floors := floorsCPU(nsKeda, "8", nsReloader, "4")
	suite := func(kedaUsed, reloaderUsed string) allocator.Input {
		return allocator.Input{
			Hard:    cpu("20"),
			Members: []allocator.Member{member(nsKeda, kedaUsed), member(nsReloader, reloaderUsed)},
			Floors:  floors,
		}
	}

	runAllocCases(t, []allocCase{
		{
			name:              "§6.3 初始",
			doc:               "design.md §6.3 表格第 1 列：keda hard 16 (0+8+8)、reloader hard 12 (0+4+8)",
			in:                suite("0", "0"),
			wantHards:         map[string]corev1.ResourceList{nsKeda: cpu("16"), nsReloader: cpu("12")},
			wantTotalUsed:     cpu("0"),
			wantFloorTotal:    cpu("12"),
			wantPoolRemaining: cpu("8"),
			wantOvershoot:     cpu("0"),
		},
		{
			name:              "§6.3 keda 用掉 12",
			doc:               "design.md §6.3 表格第 2 列：keda hard 16 (12+0+4)、reloader hard 8 (0+4+4)",
			in:                suite("12", "0"),
			wantHards:         map[string]corev1.ResourceList{nsKeda: cpu("16"), nsReloader: cpu("8")},
			wantTotalUsed:     cpu("12"),
			wantFloorTotal:    cpu("12"),
			wantPoolRemaining: cpu("4"),
			wantOvershoot:     cpu("0"),
		},
		{
			name:              "§6.3 reloader 用掉 6",
			doc:               "design.md §6.3 表格第 3 列：keda hard 14 (12+0+2)、reloader hard 8 (6+0+2)",
			in:                suite("12", "6"),
			wantHards:         map[string]corev1.ResourceList{nsKeda: cpu("14"), nsReloader: cpu("8")},
			wantTotalUsed:     cpu("18"),
			wantFloorTotal:    cpu("12"),
			wantPoolRemaining: cpu("2"),
			wantOvershoot:     cpu("0"),
		},
		{
			name:              "§6.3 池耗盡",
			doc:               "design.md §6.3 表格第 4 列：keda hard 14（凍結）、reloader hard 6（凍結）",
			in:                suite("14", "6"),
			wantHards:         map[string]corev1.ResourceList{nsKeda: cpu("14"), nsReloader: cpu("6")},
			wantTotalUsed:     cpu("20"),
			wantFloorTotal:    cpu("12"),
			wantPoolRemaining: cpu("0"),
			wantOvershoot:     cpu("0"),
			wantExceeded:      []corev1.ResourceName{cpuKey},
		},
		{
			name: "§6.3 池耗盡後低於 floor 的成員仍可長到 floor",
			doc:  "design.md §6.3 表格下方註解：「若 reloader 當時 used < 4，仍可長到 4」",
			in:   suite("16", "2"),
			wantHards: map[string]corev1.ResourceList{
				nsKeda:     cpu("16"), // 已超過 floor，收斂到 used
				nsReloader: cpu("4"),  // 2 + max(4−2,0) + 0 = 4
			},
			wantTotalUsed:     cpu("18"),
			wantFloorTotal:    cpu("12"),
			wantPoolRemaining: cpu("0"),
			wantOvershoot:     cpu("0"),
		},
	})
}

// TestAllocate_MembershipChanges 覆蓋成員增減與 excluded 變動——引擎為純函式，
// 兩者都只表現為「輸入的成員集合不同」。
func TestAllocate_MembershipChanges(t *testing.T) {
	floors := floorsCPU(nsKeda, "8", nsReloader, "4", nsSandbox, "4")

	runAllocCases(t, []allocCase{
		{
			name: "唯一成員可用全額——非成員的 floor 不佔池",
			doc:  "ADR-0011 情境 1 註解 ※：共享池只計成員的 floors，overrides 列名但未加入的 ns 不預留池空間",
			in: allocator.Input{
				Hard:    cpu("20"),
				Members: []allocator.Member{member(nsReloader, "3")},
				Floors:  floors, // keda/sandbox 在表中，但不是成員
			},
			wantHards:         map[string]corev1.ResourceList{nsReloader: cpu("20")}, // 3 + 1 + 16
			wantTotalUsed:     cpu("3"),
			wantFloorTotal:    cpu("4"), // 只計成員 reloader 的 floor
			wantPoolRemaining: cpu("16"),
			wantOvershoot:     cpu("0"),
		},
		{
			name: "成員加入——池同時被新成員的 floor 與用量壓縮",
			doc:  "design.md §7「Namespace label 變更」；ADR-0011 定案 4：floor 於加入時才生效",
			in: allocator.Input{
				Hard:    cpu("20"),
				Members: []allocator.Member{member(nsReloader, "3"), member(nsKeda, "2")},
				Floors:  floors,
			},
			wantHards: map[string]corev1.ResourceList{
				nsReloader: cpu("12"), // 3 + 1 + 8
				nsKeda:     cpu("16"), // 2 + 6 + 8
			},
			wantTotalUsed:  cpu("5"),
			wantFloorTotal: cpu("12"),
			// 池 8 − 池內已用 0（keda used 2 < floor 8、reloader used 3 < floor 4）
			wantPoolRemaining: cpu("8"),
			wantOvershoot:     cpu("0"),
		},
		{
			name: "成員移出——其 floor 與用量一併退出計算，池回到原狀",
			doc:  "design.md §7「Namespace label 變更」：舊 suite 移除受管 RQ 並重算",
			in: allocator.Input{
				Hard:    cpu("20"),
				Members: []allocator.Member{member(nsReloader, "3")},
				Floors:  floors,
			},
			wantHards:         map[string]corev1.ResourceList{nsReloader: cpu("20")},
			wantTotalUsed:     cpu("3"),
			wantFloorTotal:    cpu("4"),
			wantPoolRemaining: cpu("16"),
			wantOvershoot:     cpu("0"),
		},
		{
			name: "沒有任何成員——池即全額，無 hard 輸出",
			doc:  "design.md §6.2：共享池 = hard − Σ floors(成員)，成員為空時 Σfloors = 0",
			in: allocator.Input{
				Hard:   cpu("20"),
				Floors: floors,
			},
			wantHards:         map[string]corev1.ResourceList{},
			wantTotalUsed:     cpu("0"),
			wantFloorTotal:    cpu("0"),
			wantPoolRemaining: cpu("20"),
			wantOvershoot:     cpu("0"),
		},
	})
}

// TestAllocate_ExcludedNamespaceRejoins 對照 excluded 變動前後——sandbox 原在
// excludedNamespaces（不計入），移出後立即計入並可能觸發 Exceeded（ADR-0010、ADR-0011 情境 4）。
func TestAllocate_ExcludedNamespaceRejoins(t *testing.T) {
	floors := floorsCPU(nsKeda, "8", nsReloader, "4", nsSandbox, "4")

	runAllocCases(t, []allocCase{
		{
			name: "sandbox 在排除清單內——用量不計入 suite 總量",
			doc:  "ADR-0010：例外 namespace 不建受管 RQ、用量不計入 suite 總量",
			in: allocator.Input{
				Hard:    cpu("20"),
				Members: []allocator.Member{member(nsKeda, "12"), member(nsReloader, "2")},
				Floors:  floors,
			},
			wantHards: map[string]corev1.ResourceList{
				nsKeda:     cpu("16"), // 12 + 0 + 4
				nsReloader: cpu("8"),  // 2 + 2 + 4
			},
			wantTotalUsed:     cpu("14"),
			wantFloorTotal:    cpu("12"),
			wantPoolRemaining: cpu("4"),
			wantOvershoot:     cpu("0"),
		},
		{
			name: "sandbox 移出排除清單——6 瞬間計入，池歸零並進入 Exceeded",
			doc:  "ADR-0011 情境 4：效果與情境 1 相同，且 reloader 仍保有 floor 4",
			in: allocator.Input{
				Hard: cpu("20"),
				Members: []allocator.Member{
					member(nsKeda, "12"), member(nsReloader, "2"), member(nsSandbox, "6"),
				},
				Floors: floors,
			},
			wantHards: map[string]corev1.ResourceList{
				nsKeda:     cpu("12"), // 12 + 0 + 0
				nsReloader: cpu("4"),  // 2 + 2 + 0——floor 優先，無辜成員保底不受影響
				nsSandbox:  cpu("6"),  // 6 + 0 + 0
			},
			wantTotalUsed:     cpu("20"),
			wantFloorTotal:    cpu("16"),
			wantPoolRemaining: cpu("0"),
			wantOvershoot:     cpu("0"),
			wantExceeded:      []corev1.ResourceName{cpuKey},
		},
	})
}

// TestAllocate_MultiResourceIndependence 驗證逐資源獨立計算（design.md §6.2 首句）。
func TestAllocate_MultiResourceIndependence(t *testing.T) {
	runAllocCases(t, []allocCase{
		{
			name: "cpu 池耗盡、memory 尚有餘裕——兩資源互不影響",
			doc:  "design.md §6.2：逐資源計算，各自獨立套用同一公式",
			in: allocator.Input{
				Hard: rl("requests.cpu", "20", "requests.memory", "40Gi"),
				Members: []allocator.Member{
					{Namespace: nsKeda, Used: rl("requests.cpu", "14", "requests.memory", "8Gi")},
					{Namespace: nsReloader, Used: rl("requests.cpu", "6", "requests.memory", "4Gi")},
				},
				Floors: map[string]corev1.ResourceList{
					nsKeda:     rl("requests.cpu", "8", "requests.memory", "16Gi"),
					nsReloader: rl("requests.cpu", "4", "requests.memory", "8Gi"),
				},
			},
			wantHards: map[string]corev1.ResourceList{
				// cpu：Σfloors=12、池=8、池內已用=6+2=8、池剩餘=0 → 凍結在 used
				// memory：Σfloors=24Gi、池=16Gi、池內已用=0、池剩餘=16Gi
				nsKeda:     rl("requests.cpu", "14", "requests.memory", "32Gi"), // 8Gi + 8Gi + 16Gi
				nsReloader: rl("requests.cpu", "6", "requests.memory", "24Gi"),  // 4Gi + 4Gi + 16Gi
			},
			wantTotalUsed:     rl("requests.cpu", "20", "requests.memory", "12Gi"),
			wantFloorTotal:    rl("requests.cpu", "12", "requests.memory", "24Gi"),
			wantPoolRemaining: rl("requests.cpu", "0", "requests.memory", "16Gi"),
			wantOvershoot:     rl("requests.cpu", "0", "requests.memory", "0"),
			// 只有 cpu 達標——逐資源的 Exceeded 判定
			wantExceeded: []corev1.ResourceName{cpuKey},
		},
		{
			name: "storage key 與 cpu 一同計算——白名單以外的資源不特殊處理",
			doc:  "ADR-0003：hard 的 key 沿用原生 RQ 命名，引擎對所有 key 一視同仁",
			in: allocator.Input{
				Hard: rl("requests.cpu", "10", "netapp.storageclass.storage.k8s.io/requests.storage", "100Gi"),
				Members: []allocator.Member{
					{Namespace: "a", Used: rl("requests.cpu", "2", "netapp.storageclass.storage.k8s.io/requests.storage", "30Gi")},
				},
				Floors: map[string]corev1.ResourceList{
					"a": rl("netapp.storageclass.storage.k8s.io/requests.storage", "50Gi"),
				},
			},
			wantHards: map[string]corev1.ResourceList{
				"a": rl("requests.cpu", "10", "netapp.storageclass.storage.k8s.io/requests.storage", "100Gi"),
			},
			wantTotalUsed:     rl("requests.cpu", "2", "netapp.storageclass.storage.k8s.io/requests.storage", "30Gi"),
			wantFloorTotal:    rl("requests.cpu", "0", "netapp.storageclass.storage.k8s.io/requests.storage", "50Gi"),
			wantPoolRemaining: rl("requests.cpu", "8", "netapp.storageclass.storage.k8s.io/requests.storage", "50Gi"),
			wantOvershoot:     rl("requests.cpu", "0", "netapp.storageclass.storage.k8s.io/requests.storage", "0"),
		},
	})
}

// TestAllocate_KeyDomain 驗證輸出的資源 key 完全由 spec.hard 決定。
func TestAllocate_KeyDomain(t *testing.T) {
	runAllocCases(t, []allocCase{
		{
			name: "used 含 hard 之外的 key——不出現在輸出",
			doc:  "design.md §3：受管 RQ 的 hard key 沿用 spec.hard；引擎逐 hard key 計算",
			in: allocator.Input{
				Hard: cpu("20"),
				Members: []allocator.Member{
					{Namespace: "a", Used: rl("requests.cpu", "5", "limits.cpu", "9", "pods", "3")},
				},
			},
			wantHards:         map[string]corev1.ResourceList{"a": cpu("20")}, // 5 + 0 + 15
			wantTotalUsed:     cpu("5"),
			wantFloorTotal:    cpu("0"),
			wantPoolRemaining: cpu("15"),
			wantOvershoot:     cpu("0"),
		},
		{
			name: "floor 只在部分資源出現——缺項以 0 計",
			doc:  "T2 驗收：floor 表中未出現的資源底額為 0",
			in: allocator.Input{
				Hard: rl("requests.cpu", "20", "requests.memory", "40Gi"),
				Members: []allocator.Member{
					{Namespace: "a", Used: rl("requests.cpu", "5", "requests.memory", "4Gi")},
				},
				Floors: map[string]corev1.ResourceList{"a": cpu("8")},
			},
			wantHards: map[string]corev1.ResourceList{
				"a": rl("requests.cpu", "20", "requests.memory", "40Gi"), // memory floor 為 0 → 全額
			},
			wantTotalUsed:     rl("requests.cpu", "5", "requests.memory", "4Gi"),
			wantFloorTotal:    rl("requests.cpu", "8", "requests.memory", "0"),
			wantPoolRemaining: rl("requests.cpu", "12", "requests.memory", "36Gi"),
			wantOvershoot:     rl("requests.cpu", "0", "requests.memory", "0"),
		},
		{
			name: "hard = 0 的禁用資源、無人使用——受管 RQ hard 為 0，且不標 Exceeded",
			doc: "design.md §5-2：hard: 0 表示本 suite 完全禁用該資源；§9：Exceeded 另需 " +
				"totalUsed > 0——這是唯一一種「條件成立但無事可處置」的組合",
			in: allocator.Input{
				Hard:    cpu("0"),
				Members: []allocator.Member{member("a", "0")},
			},
			wantHards:         map[string]corev1.ResourceList{"a": cpu("0")}, // 完全禁止
			wantTotalUsed:     cpu("0"),
			wantFloorTotal:    cpu("0"),
			wantPoolRemaining: cpu("0"),
			wantOvershoot:     cpu("0"),
		},
		{
			name: "hard = 0 的禁用資源、帶載加入——凍結在當下用量並標 Exceeded",
			doc: "design.md §5-2 + §9：禁用資源被佔用是最該告警的情況；既有負載不驅逐" +
				"（ADR-0005），但一個單位都不准再長",
			in: allocator.Input{
				Hard: rl("netapp.storageclass.storage.k8s.io/requests.storage", "0"),
				Members: []allocator.Member{
					{Namespace: "a", Used: rl("netapp.storageclass.storage.k8s.io/requests.storage", "30Gi")},
				},
			},
			wantHards: map[string]corev1.ResourceList{
				"a": rl("netapp.storageclass.storage.k8s.io/requests.storage", "30Gi"),
			},
			wantTotalUsed:     rl("netapp.storageclass.storage.k8s.io/requests.storage", "30Gi"),
			wantFloorTotal:    rl("netapp.storageclass.storage.k8s.io/requests.storage", "0"),
			wantPoolRemaining: rl("netapp.storageclass.storage.k8s.io/requests.storage", "0"),
			wantOvershoot:     rl("netapp.storageclass.storage.k8s.io/requests.storage", "30Gi"),
			wantExceeded:      []corev1.ResourceName{"netapp.storageclass.storage.k8s.io/requests.storage"},
		},
		{
			name: "hard = 0 的禁用資源被授予非零 floor——floor 優先會開洞（不變量被打破的後果）",
			doc: "design.md §6.1 禁用資源不變量：hard(r)=0 ⟹ granted(r)=0，守門人是預算閘門" +
				"而非引擎；本案例釘住不變量失守時的行為，供推導層測試對照",
			in: allocator.Input{
				Hard:    cpu("0"),
				Members: []allocator.Member{member("a", "0")},
				Floors:  floorsCPU("a", "5"),
			},
			wantHards:         map[string]corev1.ResourceList{"a": cpu("5")}, // 0 + max(5−0,0) + 0
			wantTotalUsed:     cpu("0"),
			wantFloorTotal:    cpu("5"),
			wantPoolRemaining: cpu("0"),
			wantOvershoot:     cpu("0"),
		},
		{
			name: "hard 為空——輸出逐 ns 的空 hard，無任何 Exceeded",
			doc:  "防禦性：webhook 要求 hard 非空，引擎仍不得 panic",
			in: allocator.Input{
				Members: []allocator.Member{member("a", "5")},
			},
			wantHards:         map[string]corev1.ResourceList{"a": {}},
			wantTotalUsed:     corev1.ResourceList{},
			wantFloorTotal:    corev1.ResourceList{},
			wantPoolRemaining: corev1.ResourceList{},
			wantOvershoot:     corev1.ResourceList{},
		},
	})
}

// TestAllocate_UsedExceedsHard 覆蓋 used > hard 的退化情境（floor 優先語意，ADR-0011）。
func TestAllocate_UsedExceedsHard(t *testing.T) {
	runAllocCases(t, []allocCase{
		{
			name: "全體成員都已超過自己的 floor——hard 收斂到 used，兩種語意等價",
			doc:  "ADR-0011 情境 3：矛盾的放大量只來自「當下低於自己 floor 的成員」",
			in: allocator.Input{
				Hard:    cpu("20"),
				Members: []allocator.Member{member(nsKeda, "14"), member(nsReloader, "10")},
				Floors:  floorsCPU(nsKeda, "4", nsReloader, "4"),
			},
			wantHards: map[string]corev1.ResourceList{
				nsKeda:     cpu("14"),
				nsReloader: cpu("10"),
			},
			wantTotalUsed:     cpu("24"),
			wantFloorTotal:    cpu("8"),
			wantPoolRemaining: cpu("0"),
			wantOvershoot:     cpu("4"), // max(24 − 20, 0)
			wantExceeded:      []corev1.ResourceName{cpuKey},
		},
		{
			name: "Σfloors > hard（預算閘門失效的防禦）——池剩餘夾為 0，floor 保證仍成立",
			doc:  "design.md §4-4 由 controller runtime 的預算閘門守門；引擎對負數池防禦性夾為 0",
			in: allocator.Input{
				Hard:    cpu("10"),
				Members: []allocator.Member{member("a", "2"), member("b", "1")},
				Floors:  floorsCPU("a", "8", "b", "6"),
			},
			wantHards: map[string]corev1.ResourceList{
				"a": cpu("8"), // 2 + 6 + 0
				"b": cpu("6"), // 1 + 5 + 0
			},
			wantTotalUsed:     cpu("3"),
			wantFloorTotal:    cpu("14"),
			wantPoolRemaining: cpu("0"),
			wantOvershoot:     cpu("0"),
		},
	})
}

// TestAllocate_Determinism 驗證輸出不隨成員輸入順序改變。
func TestAllocate_Determinism(t *testing.T) {
	floors := floorsCPU(nsKeda, "8", nsReloader, "4", "operator", "2")
	forward := allocator.Input{
		Hard:    cpu("20"),
		Members: []allocator.Member{member(nsKeda, "9"), member(nsReloader, "3"), member("operator", "1")},
		Floors:  floors,
	}
	reversed := allocator.Input{
		Hard:    cpu("20"),
		Members: []allocator.Member{member("operator", "1"), member(nsReloader, "3"), member(nsKeda, "9")},
		Floors:  floors,
	}

	a := allocator.Allocate(forward)
	b := allocator.Allocate(reversed)

	assertHards(t, b.HardByNamespace, a.HardByNamespace)
	if !equalRL(a.TotalUsed, b.TotalUsed) {
		t.Errorf("totalUsed 隨輸入順序改變：%s vs %s", formatRL(a.TotalUsed), formatRL(b.TotalUsed))
	}
	if !equalRL(a.PoolRemaining, b.PoolRemaining) {
		t.Errorf("poolRemaining 隨輸入順序改變：%s vs %s", formatRL(a.PoolRemaining), formatRL(b.PoolRemaining))
	}
}

// TestAllocate_DoesNotMutateInput 驗證引擎為純函式——不改寫輸入快照。
func TestAllocate_DoesNotMutateInput(t *testing.T) {
	in := allocator.Input{
		Hard:    cpu("20"),
		Members: []allocator.Member{member(nsKeda, "9"), member(nsReloader, "3")},
		Floors:  floorsCPU(nsKeda, "8", nsReloader, "4"),
	}
	wantHard := cpu("20")
	wantUsed := []corev1.ResourceList{cpu("9"), cpu("3")}
	wantFloors := floorsCPU(nsKeda, "8", nsReloader, "4")

	res := allocator.Allocate(in)

	if !equalRL(in.Hard, wantHard) {
		t.Errorf("Allocate 改寫了 in.Hard：%s", formatRL(in.Hard))
	}
	for i, m := range in.Members {
		if !equalRL(m.Used, wantUsed[i]) {
			t.Errorf("Allocate 改寫了 in.Members[%d].Used：%s", i, formatRL(m.Used))
		}
	}
	for ns, f := range in.Floors {
		if !equalRL(f, wantFloors[ns]) {
			t.Errorf("Allocate 改寫了 in.Floors[%s]：%s", ns, formatRL(f))
		}
	}

	// 輸出也不得與輸入共用底層物件。
	res.HardByNamespace[nsKeda][cpuKey] = resource.MustParse("999")
	if !equalRL(in.Hard, wantHard) {
		t.Errorf("輸出與 in.Hard 共用物件：%s", formatRL(in.Hard))
	}
}

// TestAllocate_DuplicateMembers 驗證重複的成員項目不會被重複計入總量。
func TestAllocate_DuplicateMembers(t *testing.T) {
	res := allocator.Allocate(allocator.Input{
		Hard:    cpu("20"),
		Members: []allocator.Member{member("a", "5"), member("a", "5")},
	})
	if want := cpu("5"); !equalRL(res.TotalUsed, want) {
		t.Errorf("totalUsed = %s，want %s（重複的 ns 只計一次）", formatRL(res.TotalUsed), formatRL(want))
	}
	if len(res.HardByNamespace) != 1 {
		t.Errorf("hard 的 ns 數 = %d，want 1", len(res.HardByNamespace))
	}
}
