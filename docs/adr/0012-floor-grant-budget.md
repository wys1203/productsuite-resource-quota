# ADR-0012：floor 授予預算制（grandfathering + floorRatio）

- 狀態：**Proposed**（2026-08-11 提出；2026-08-24 依 [ADR-0015](0015-derived-namespace-floors.md) 修訂 grandfathering 與 floorRatio 的語意）
  - ⚠️ **機制部分已實質定案**：ADR-0015（Accepted）把本 ADR 的預算閘門列為必要配套，`Σfloors ≤ hard × floorRatio` 已是 controller 的恆常 runtime 規則。仍待團隊表態者只剩兩項：先到先服務的公平性取捨，以及 `floorRatio` 的實際值（[Issue #3](https://github.com/wys1203/productsuite-resource-quota/issues/3) 校準）。
- 相關：ADR-0009（namespaceFloors）、ADR-0011（floor vs 凍結）、ADR-0015（floors 改為推導）

## Context：review 發現的設計缺口

`namespaceFloors.default` 對每個成員 ns 自動套用，而**成員資格是動態的**——貼 label 即加入，不經任何 webhook。但不變量「Σfloors ≤ hard」只在 PSRQ CR 異動時由 webhook 驗證。兩者相加產生缺口：

> default floor = 2、hard = 20 時，第 11 個 ns 貼 label 加入 → Σfloors = 22 > 20，共享池變負數。webhook 全程看不到，設計未定義此狀態。

> **2026-08-24 更新**：[ADR-0015](0015-derived-namespace-floors.md) 刪除了 `default` 欄位，上述那個具體缺口因此消失——空的 namespace 貼 label 加入推導得 floor=0，不影響任何人。**但本 ADR 的必要性不減反增**：推導式之下 floor 隨每個 ns 的 workload 宣告連續變動，Σfloors 超編的壓力從「新成員加入」這一個時點，擴散成「任何成員任何時刻擴編」——一道恆常有效的預算閘門於是從「補洞」變成**結構性必需品**（ADR-0015 §2）。下文的「新 ns 加入時」請一律讀作「任何 ns 的推導需求上升時」。

### 被否決的修法：等比降級

「Σfloors > hard 時所有 floor 等比縮小」曾被提出，review 中被否決，理由成立：**等比降級把 floor 從硬保障偷偷變成軟保障**——新成員加入（一個管理操作）會讓既有成員的 floor 無聲縮水，尖峰來臨時 HPA 擴容失敗，可能引發過載雪崩。這與 ADR-0011 中批評「凍結優先讓保障在最需要時消失」是同一種失效模式。floor 的價值就在於「承諾過就算數」，任何自動縮水都摧毀此語意。

## Decision（Proposed）

**既有承諾不可侵犯，代價由尚未獲得承諾者承擔**：

```
floor 預算餘額 = hard × floorRatio − Σ(已授予的 floors)

任一 ns 的推導需求 demand(i) 上升時：
  授予 floor(i) = min( demand(i), 已授予(i) + 預算餘額 )
  預算不足 → 部分授予（不足的部分退回純共享池競爭）
            ＋ 標 FloorBudgetExhausted condition ＋ event ＋ 告警
```

1. **已授予的 floor 只隨該 ns 自己的宣告變動**——其他成員的任何動作都不會使它縮水。
   （2026-08-24 修訂：原文為「已授予的 floor 永不自動縮水」。推導式之下，一個 ns 自己把 `minReplicas` 調低、floor 隨之下降是**正確行為**，不是縮水——縮編就該把額度還回池子，這正是 ADR-0015 消滅囤積的機制。禁止的是**他人造成的**縮水；既有成員的 HPA 保障絕對、無雪崩路徑這一核心性質完全保留。）
2. **拿不到預算的 ns 永遠能正常運作**——未獲授予的部分只是退回純共享池模式（與未設 floors 的 suite 相同），並非被擋。
   （2026-08-24 修訂：改採**部分授予**，不做全有全無。預算餘 6、需求 10 時授予 6，該 ns 仍可長到 10，只是後 4 個單位不受保障。ADR-0015 §3。）
3. **授予紀錄寫入 CR status**——controller 重啟後承諾不漂移（確定性）；ns 離開 suite 時其 floor 釋回預算。預算因他人縮編而釋出時，未滿足的需求**自動補齊**，不需重新申請（「宣告即申請」，ADR-0015 §3）。
4. **人工例外是允許的**——修改 CR 的 `overrides`/`hard` 是顯式管理決策，走 ADR-0013 的 PR + CODEOWNERS 流程，與自動縮水有本質差別。
5. **floorRatio 為全域 controller flag（預設 0.8）**——controller 的預算閘門為 runtime 的權威 enforcement，恆常有效。
   （2026-08-24 修訂：**語意與預設值都改了**。原語意為「防囤積的上限」，搭配預設 0.5；ADR-0015 之後囤積已由推導規則自限——要抬 floor 就得真的把副本拉起來——本閘門的角色轉為**保證共享池至少占 `1 − floorRatio`**，即確保 burst 與成長永遠有空間。預設值隨之放寬為 0.8：代入 `floor ≈ baseline × (1 + surge)`、`surge = 25%`，得 `Σbaseline ≤ hard × 0.64`；若仍用 0.5，基線只能占 hard 的 40%，對真實 suite 過緊。實際值待 [Issue #3](https://github.com/wys1203/productsuite-resource-quota/issues/3) 以 `Σbaseline / hard` 校準。
   另：**webhook 不再做 best-effort 驗證**——推導值不出現在 spec，webhook 無從驗起，只剩驗 `overrides` 的 key 合法性。此閘門同時使 ADR-0011 floor 優先的最壞暴露從 `hard + Σfloors` 收斂為 `hard × (1 + floorRatio)`。）
6. **（2026-08-24 新增）上調另受壓力閘門節制**——floor 的向上調整還需「池剩餘 > 0 且非 Exceeded」。預算閘門是結構性的、恆常有效，壓力閘門是時間性的、壓力解除即放行；兩道都必要，不能互相取代（攻擊路徑的推演見 ADR-0015 §2）。

## 其他被考慮的方案

| 方案 | 否決原因 |
|------|---------|
| 等比降級 | 既有保障無聲縮水 → HPA 雪崩風險（見 Context） |
| 拒絕新 ns 加入 suite | 未納管的 ns 完全不受限（純 opt-in 語意），「拒絕納管」反而讓它拿到無限額度，比降級更糟 |
| namespace label webhook 攔截 | 在 ns 操作路徑上加 webhook，違反 ADR-0001「自建元件不進關鍵路徑」原則 |

## Consequences

- (+) 既有成員保障絕對；新成員 graceful degradation；狀態可見（condition/event/metric）。
- (+) floor 濫用有硬上限；ADR-0011 的暴露上界收斂。
- (−) 先來後到的公平性：先宣告需求的 ns 先拿到預算，晚來者可能只拿到部分授予——屬治理溝通事項，且缺口在 `floor_demand` / `floor_granted` 兩個 metric 的背離上直接可見（ADR-0015 §7）。飢餓風險有界且可見；若實測為常態再改「缺口最大者優先」。
- (−) status 承載授予紀錄，成為有狀態語意的一部分（備份/升版時需保留）。
- 授予順序（**FIFO 保留**）：首次接管既有 suite 時（一次出現多個成員），以 ns `creationTimestamp` 由舊至新授予（確定性、可重現，避免依 controller 觀察順序的隨機性）；其後依**需求首次出現的時間**排序。皆以 status 紀錄固定。

## Decision

機制部分已隨 [ADR-0015](0015-derived-namespace-floors.md)（Accepted，2026-08-24）定案為必要配套：預算閘門 `Σfloors ≤ hard × floorRatio` 為 controller 的恆常 runtime 規則，搭配部分授予、自動補齊與 FIFO 順序。

仍待團隊表態者兩項：

1. 先到先服務的公平性取捨是否可接受（替代方案為「缺口最大者優先」）。
2. `floorRatio` 的實際值——預設已由 0.5 調為 0.8，待 [Issue #3](https://github.com/wys1203/productsuite-resource-quota/issues/3) 以真實叢集的 `Σbaseline / hard` 校準。
