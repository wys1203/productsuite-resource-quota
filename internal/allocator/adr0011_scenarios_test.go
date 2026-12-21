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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/wys1203/productsuite-resource-quota/internal/allocator"
)

// 本檔把 ADR-0011（Exceeded 狀態下 floor 優先）的七個情境推演逐一轉為表格驅動測試，
// 數字直接取自 ADR 的情境表。共用設定（除非情境另註明）：
//
//	hard = requests.cpu: 20
//	floors：team-a-autoscaler = 8、team-a-reloader = 4 → 共享池 = 8
//
// 引擎只實作 floor 優先語意（ADR-0011 Decision），因此測試斷言的是 ADR 表格中
// 「Floor 優先」那一欄的數值。
//
// 情境與決策模擬器（prototype/adr-0011-floor-vs-freeze 分支）五個 walkthrough 的對照：
// 情境 1 = ①帶載加入、情境 2 = ②調降 quota、情境 5 = ③scale-from-zero、
// 情境 6 = ④跨 suite 外溢、情境 7 = ⑤自愈性。情境 3（race 放大）與情境 4（移出排除清單）
// 只在 ADR 文字中推演，模擬器沒有對應 walkthrough。ADR 未給具體數字之處一律採模擬器的
// 初始狀態，不自行推補。
//
// 本測試逐案驗算時發現 ADR 兩處數字敘述有誤，ADR-0011 已於 2026-08-25 更正
// （情境 3 的總量 27 → 28、情境 5 的 keda used 明定為 21，決策不變）。
// 本檔的數字即是更正後的版本——改 ADR 的數字會讓這裡變紅。

// scenarioStep 為情境中的單一時刻。
type scenarioStep struct {
	// when 描述時刻與觸發事件（對應 ADR 表格的一列）。
	when          string
	in            allocator.Input
	wantHards     map[string]corev1.ResourceList
	wantTotalUsed corev1.ResourceList
	wantExceeded  bool
	// wantSumHard 為 Σ hard(i)——floor 優先語意下 suite 可長到的上限。
	// 留白表示本時刻不檢查。
	wantSumHard corev1.ResourceList
}

type scenario struct {
	name  string
	adr   string
	steps []scenarioStep
}

func sumHards(hards map[string]corev1.ResourceList) corev1.ResourceList {
	out := corev1.ResourceList{}
	for _, l := range hards {
		for name, q := range l {
			cur, ok := out[name]
			if !ok {
				cur = *resource.NewQuantity(0, q.Format)
			} else {
				cur = cur.DeepCopy() // map 讀出是淺拷貝，Add 會就地改寫共用的 inf.Dec
			}
			cur.Add(q)
			out[name] = cur
		}
	}
	return out
}

func runScenarios(t *testing.T, scenarios []scenario) {
	t.Helper()
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			t.Log(sc.adr)
			for _, st := range sc.steps {
				t.Run(st.when, func(t *testing.T) {
					got := allocator.Allocate(st.in)

					assertCore(t, got, st.wantHards, st.wantTotalUsed, st.wantExceeded)

					if st.wantSumHard != nil {
						if s := sumHards(got.HardByNamespace); !equalRL(s, st.wantSumHard) {
							t.Errorf("Σ hard(i) = %s，want %s", formatRL(s), formatRL(st.wantSumHard))
						}
					}
				})
			}
		})
	}
}

// baseFloors 為 ADR-0011 共用設定的 floor 表。
func baseFloors() map[string]corev1.ResourceList {
	return floorsCPU(nsKeda, "8", nsReloader, "4")
}

func TestADR0011_Scenario1_JoinWithExistingLoad(t *testing.T) {
	runScenarios(t, []scenario{{
		name: "情境 1：帶載加入",
		adr:  "ADR-0011 情境 1 表格（Floor 優先欄）",
		steps: []scenarioStep{
			{
				when: "t0 只有 reloader（used=3）",
				in: allocator.Input{
					Hard:    cpu("20"),
					Members: []allocator.Member{member(nsReloader, "3")},
					Floors:  baseFloors(),
				},
				// ※ 共享池只計成員的 floors：非成員 keda 不預留池空間 → 3+1+16=20
				wantHards:     map[string]corev1.ResourceList{nsReloader: cpu("20")},
				wantTotalUsed: cpu("3"),
				wantExceeded:  false,
			},
			{
				when: "t1 keda 帶著 used=18 加入——totalUsed 21 > 20",
				in: allocator.Input{
					Hard: cpu("20"),
					Members: []allocator.Member{
						member(nsKeda, "18"), member(nsReloader, "3"),
					},
					Floors: baseFloors(),
				},
				wantHards: map[string]corev1.ResourceList{
					nsKeda:     cpu("18"), // 18 + 0 + 0
					nsReloader: cpu("4"),  // 3 + 1 + 0——無辜成員的保底不受肇事者影響
				},
				wantTotalUsed: cpu("21"),
				wantExceeded:  true,
			},
			{
				when: "t2 reloader 的 HPA 由 3 擴到 4——floor 之內成功，總量 22",
				in: allocator.Input{
					Hard: cpu("20"),
					Members: []allocator.Member{
						member(nsKeda, "18"), member(nsReloader, "4"),
					},
					Floors: baseFloors(),
				},
				wantHards: map[string]corev1.ResourceList{
					nsKeda:     cpu("18"),
					nsReloader: cpu("4"),
				},
				wantTotalUsed: cpu("22"),
				wantExceeded:  true,
				wantSumHard:   cpu("22"), // ADR：「成功，總量 22」
			},
		},
	}})
}

func TestADR0011_Scenario2_QuotaLowered(t *testing.T) {
	runScenarios(t, []scenario{{
		name: "情境 2：管理者調降 quota（40 → 20）",
		adr:  "ADR-0011 情境 2 表格：hard(keda)=25、hard(reloader)=4、suite 可長到 29",
		steps: []scenarioStep{
			{
				when: "調降前 hard=40——運作正常",
				in: allocator.Input{
					Hard: cpu("40"),
					Members: []allocator.Member{
						member(nsKeda, "25"), member(nsReloader, "2"),
					},
					Floors: baseFloors(),
				},
				// Σfloors=12、池=28、池內已用=17 → 池剩餘=11
				wantHards: map[string]corev1.ResourceList{
					nsKeda:     cpu("36"), // 25 + 0 + 11
					nsReloader: cpu("15"), // 2 + 2 + 11
				},
				wantTotalUsed: cpu("27"),
				wantExceeded:  false,
			},
			{
				when: "調降後 hard=20——池剩餘 0、totalUsed 27 > 20",
				in: allocator.Input{
					Hard: cpu("20"),
					Members: []allocator.Member{
						member(nsKeda, "25"), member(nsReloader, "2"),
					},
					Floors: baseFloors(),
				},
				wantHards: map[string]corev1.ResourceList{
					nsKeda:     cpu("25"),
					nsReloader: cpu("4"), // 2 + 2 + 0
				},
				wantTotalUsed: cpu("27"),
				wantExceeded:  true,
				wantSumHard:   cpu("29"), // ADR：「suite 可長到 25+4 = 29」
			},
		},
	}})
}

func TestADR0011_Scenario3_RaceAmplification(t *testing.T) {
	// 情境 3 改用 floors 各 4 → 共享池 12。
	floors := floorsCPU(nsKeda, "4", nsReloader, "4")
	floorsWithOperator := floorsCPU(nsKeda, "4", nsReloader, "4", nsOperator, "4")

	runScenarios(t, []scenario{{
		name: "情境 3：race window 的放大",
		adr:  "ADR-0011 情境 3：hard(keda)=14、hard(reloader)=10；超額後兩案行為相同",
		steps: []scenarioStep{
			{
				when: "重算前 keda used=10、reloader used=6——池剩餘 4",
				in: allocator.Input{
					Hard: cpu("20"),
					Members: []allocator.Member{
						member(nsKeda, "10"), member(nsReloader, "6"),
					},
					Floors: floors,
				},
				wantHards: map[string]corev1.ResourceList{
					nsKeda:     cpu("14"), // 10 + 0 + 4
					nsReloader: cpu("10"), // 6 + 0 + 4
				},
				wantTotalUsed: cpu("16"),
				wantExceeded:  false,
			},
			{
				when: "兩 ns 在重算間隙同時各吃 4——totalUsed 24 > 20，兩成員皆已超過 floor",
				in: allocator.Input{
					Hard: cpu("20"),
					Members: []allocator.Member{
						member(nsKeda, "14"), member(nsReloader, "10"),
					},
					Floors: floors,
				},
				// 已超過 floor 的成員 hard 收斂到 used——floor 優先沒有添亂
				wantHards: map[string]corev1.ResourceList{
					nsKeda:     cpu("14"),
					nsReloader: cpu("10"),
				},
				wantTotalUsed: cpu("24"),
				wantExceeded:  true,
				wantSumHard:   cpu("24"),
			},
			{
				when: "另有第三成員 operator（floor=4、used=1）——仍能長到 4",
				in: allocator.Input{
					Hard: cpu("20"),
					Members: []allocator.Member{
						member(nsKeda, "14"),
						member(nsReloader, "10"),
						member(nsOperator, "1"),
					},
					Floors: floorsWithOperator,
				},
				wantHards: map[string]corev1.ResourceList{
					nsKeda:     cpu("14"),
					nsReloader: cpu("10"),
					nsOperator: cpu("4"), // 1 + 3 + 0
				},
				wantTotalUsed: cpu("25"),
				wantExceeded:  true,
				// Σ hard = 14 + 10 + 4 = 28。ADR 原記 27（= 24 + 3，漏算 operator
				// 既有的 used=1），已於 2026-08-25 更正為 28。
				wantSumHard: cpu("28"),
			},
		},
	}})
}

func TestADR0011_Scenario4_RemovedFromExcluded(t *testing.T) {
	floors := floorsCPU(nsSandbox, "8", nsReloader, "4")

	runScenarios(t, []scenario{{
		name: "情境 4：excludedNamespaces 移出",
		adr:  "ADR-0011 情境 4：「效果與情境 1 完全相同」",
		steps: []scenarioStep{
			{
				when: "sandbox 仍在排除清單——used=18 不計入",
				in: allocator.Input{
					Hard:    cpu("20"),
					Members: []allocator.Member{member(nsReloader, "3")},
					Floors:  floors,
				},
				wantHards:     map[string]corev1.ResourceList{nsReloader: cpu("20")},
				wantTotalUsed: cpu("3"),
				wantExceeded:  false,
			},
			{
				when: "sandbox 移出排除清單——18 瞬間計入，floor 於加入時生效",
				in: allocator.Input{
					Hard: cpu("20"),
					Members: []allocator.Member{
						member(nsSandbox, "18"), member(nsReloader, "3"),
					},
					Floors: floors,
				},
				wantHards: map[string]corev1.ResourceList{
					nsSandbox:  cpu("18"),
					nsReloader: cpu("4"),
				},
				wantTotalUsed: cpu("21"),
				wantExceeded:  true,
			},
		},
	}})
}

func TestADR0011_Scenario5_ScaleFromZero(t *testing.T) {
	runScenarios(t, []scenario{{
		name: "情境 5：scale-from-zero 鎖死（凍結優先的最壞案例）",
		adr:  "ADR-0011 情境 5：「Floor 優先下 reloader 保有 4，正常喚醒」",
		steps: []scenarioStep{
			{
				// keda used=21：ADR 原本隱含沿用情境 1 的 18，但 reloader 在 0 時
				// totalUsed=18 < 20 並不 Exceeded，前提不成立；ADR 已於 2026-08-25
				// 依模擬器 walkthrough ③ 明定為 21。
				when: "夜間 reloader 被 KEDA 縮到 0，keda 帶著 used=21 加入觸發 Exceeded",
				in: allocator.Input{
					Hard: cpu("20"),
					Members: []allocator.Member{
						member(nsKeda, "21"), member(nsReloader, "0"),
					},
					Floors: baseFloors(),
				},
				wantHards: map[string]corev1.ResourceList{
					nsKeda:     cpu("21"),
					nsReloader: cpu("4"), // 0 + 4 + 0——不是 0，ns 沒有被鎖死
				},
				wantTotalUsed: cpu("21"),
				wantExceeded:  true,
			},
			{
				when: "清晨 KEDA 把 reloader 從 0 擴到 1——第一個 pod 建得出來",
				in: allocator.Input{
					Hard: cpu("20"),
					Members: []allocator.Member{
						member(nsKeda, "21"), member(nsReloader, "1"),
					},
					Floors: baseFloors(),
				},
				wantHards: map[string]corev1.ResourceList{
					nsKeda:     cpu("21"),
					nsReloader: cpu("4"), // 1 + 3 + 0——仍可續擴到 floor
				},
				wantTotalUsed: cpu("22"),
				wantExceeded:  true,
			},
		},
	}})
}

func TestADR0011_Scenario6_CrossSuiteSpillover(t *testing.T) {
	// 情境 6 的 Team-Alpha suite：ADR 只給 hard=60、Σfloors=20，逐 ns 的數字取自模擬器
	// walkthrough ④：floors keda=10、reloader=10，成員 used keda=50、reloader=2，
	// 之後 team-a-batch（floor=0）帶著 used=10 加入 → totalUsed=62 > 60。
	// 引擎只管單一 suite；鄰居 data suite 被外溢波及的部分屬 cluster 層，不在本模組內。
	floors := floorsCPU(nsKeda, "10", nsReloader, "10")
	in := allocator.Input{
		Hard: cpu("60"),
		Members: []allocator.Member{
			member(nsKeda, "50"),
			member(nsReloader, "2"),
			member(nsBatch, "10"),
		},
		Floors: floors,
	}

	runScenarios(t, []scenario{{
		name: "情境 6：跨 suite 容量保護",
		adr:  "ADR-0011 情境 6（數字取自模擬器 walkthrough ④）與「Floor 優先的超額上界」一節",
		steps: []scenarioStep{
			{
				when: "batch 加入前——池剩餘 0，尚未超額",
				in: allocator.Input{
					Hard:    cpu("60"),
					Members: []allocator.Member{member(nsKeda, "50"), member(nsReloader, "2")},
					Floors:  floors,
				},
				// Σfloors=20、池=40、池內已用=40 → 池剩餘=0
				wantHards: map[string]corev1.ResourceList{
					nsKeda:     cpu("50"),
					nsReloader: cpu("10"), // 2 + 8 + 0——低於 floor，保底仍在
				},
				wantTotalUsed: cpu("52"),
				wantExceeded:  false,
			},
			{
				when: "team-a-batch 帶著 used=10 加入——totalUsed 62 > 60 進入 Exceeded",
				in:   in,
				wantHards: map[string]corev1.ResourceList{
					nsKeda:     cpu("50"),
					nsReloader: cpu("10"), // 2 + 8 + 0——floor 優先，reloader 仍可擴到 5
					nsBatch:    cpu("10"), // floor 0，收斂到 used
				},
				wantTotalUsed: cpu("62"),
				wantExceeded:  true,
				// 上界式：max(totalUsed, hard) + Σ(當下 used < floor 的成員的 floor 缺口)
				//        = 62 + 8 = 70
				wantSumHard: cpu("70"),
			},
		},
	}})

	// 超額上界式（ADR-0011「Floor 優先的超額上界」）：
	//   suite 最大實際消耗 ≤ max(totalUsed, hard) + Σ(當下 used < floor 的成員的 floor 缺口)
	//                     ≤ hard + Σfloors                                 ← 最保守上界
	res := allocator.Allocate(in)
	actual := sumHards(res.HardByNamespace)[cpuKey]

	tight := resource.MustParse("70")
	if actual.Cmp(tight) > 0 {
		t.Errorf("Σ hard = %s 超過緊上界 %s", actual.String(), tight.String())
	}
	conservative := resource.MustParse("80") // hard 60 + Σfloors 20
	if actual.Cmp(conservative) > 0 {
		t.Errorf("Σ hard = %s 超過最保守上界 %s", actual.String(), conservative.String())
	}
}

func TestADR0011_Scenario7_SelfHealing(t *testing.T) {
	runScenarios(t, []scenario{{
		name: "情境 7：凍結／超額的自愈性",
		adr:  "ADR-0011 情境 7：延續情境 1，keda 夜間縮容 18→12，Exceeded 解除",
		steps: []scenarioStep{
			{
				when: "縮容前——延續情境 1 的 t1",
				in: allocator.Input{
					Hard: cpu("20"),
					Members: []allocator.Member{
						member(nsKeda, "18"), member(nsReloader, "3"),
					},
					Floors: baseFloors(),
				},
				wantHards: map[string]corev1.ResourceList{
					nsKeda:     cpu("18"),
					nsReloader: cpu("4"),
				},
				wantTotalUsed: cpu("21"),
				wantExceeded:  true,
			},
			{
				when: "keda 的 HPA 自然縮容 18→12——totalUsed 15 < 20，Exceeded 解除",
				in: allocator.Input{
					Hard: cpu("20"),
					Members: []allocator.Member{
						member(nsKeda, "12"), member(nsReloader, "3"),
					},
					Floors: baseFloors(),
				},
				// Σfloors=12、池=8、池內已用=4 → 池剩餘=4
				wantHards: map[string]corev1.ResourceList{
					nsKeda:     cpu("16"), // 12 + 0 + 4
					nsReloader: cpu("8"),  // 3 + 1 + 4——又能長到 4 以上
				},
				wantTotalUsed: cpu("15"),
				wantExceeded:  false,
			},
			{
				// 模擬器 walkthrough ⑤ 的最後一步：自愈後 reloader 再 +1 仍放行。
				when: "reloader 由 4 再擴到 5——超過 floor 的成長改由共享池支應",
				in: allocator.Input{
					Hard: cpu("20"),
					Members: []allocator.Member{
						member(nsKeda, "12"), member(nsReloader, "5"),
					},
					Floors: baseFloors(),
				},
				// Σfloors=12、池=8、池內已用=4+1=5 → 池剩餘=3
				wantHards: map[string]corev1.ResourceList{
					nsKeda:     cpu("15"), // 12 + 0 + 3
					nsReloader: cpu("8"),  // 5 + 0 + 3
				},
				wantTotalUsed: cpu("17"),
				wantExceeded:  false,
			},
		},
	}})
}
