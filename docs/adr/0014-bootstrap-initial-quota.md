# ADR-0014：初始配額的推導來源（bootstrap）（未決）

- 狀態：**Proposed**（2026-08-12 提出；2026-08-24 依 [ADR-0015](0015-derived-namespace-floors.md) 縮減範圍並新增 `hard` 定價約束）
- 相關：[Issue #3](https://github.com/wys1203/productsuite-resource-quota/issues/3)（floorRatio 校準）、proposal §9 Phase 0、ADR-0012、[ADR-0015](0015-derived-namespace-floors.md)

## Context

既有部署環境的成員 ns 幾乎都已有 namespace ResourceQuota。v2 首版 suite CR 的 `spec.hard` 與 `namespaceFloors` 必須有初值——「從現狀計算初始化（bootstrap）」的想法由此而來。grilling 過程中浮現一個根本張力：

> **遷移安全與初心不可兼得**：「遷移日零行為變化」要求繼承現有帳面數字，但現有 quota 是已知失真的（痛點 c/i 的囤積）——繼承它等於把囤積合法化進 suite hard，v2 的「配額數字可信」開局即破功。

### 2026-08-24：範圍縮減為「只決定 hard」

[ADR-0015](0015-derived-namespace-floors.md)（Accepted）把 floors 改為 controller 從 workload 宣告推導、`default` 欄位刪除。**floors 因此不再需要 bootstrap**：CR 建立當下 controller 就算得出每個成員 ns 的 floor，沒有初值可填、也沒有人要填。

本 ADR 的待決範圍隨之從「hard 與 floors 兩者」縮減為**只剩 `spec.hard`**——下文 A/B/C 三案中所有關於 floor 初值的敘述皆已作廢，只有 `hard` 的部分仍然有效。唯一新增的是一條定價約束（見下節），它讓 A 案的問題更明確：繼承囤積數字不只是「數字不誠實」，而是會讓 `hard` 相對於真實 `Σbaseline` 過度寬鬆，共享池變成一個誰都用不完的假象。

### `hard` 定價的硬性約束（ADR-0015 帶入）

推導式 floors 對 `spec.hard` 形成一條可計算的下限：

```
floor(ns) ≈ baseline(ns) × (1 + surge)        # ADR-0015 §1 推導規則
Σfloors   ≤ hard × floorRatio                 # ADR-0012 預算閘門
────────────────────────────────────────────
⇒  Σbaseline ≤ hard × floorRatio ÷ (1 + surge)
   代入 floorRatio = 0.8、surge = 25%：
   Σbaseline ≤ hard × 0.64        ⇔  hard ≥ Σbaseline ÷ 0.64 ≈ Σbaseline × 1.56
```

**suite 額度不能只等於基線負載**，必須留出約三分之一給成長與 burst；否則預算閘門會擋住一部分本該被保障的 floor，`FloorDemandUnmet` 從第一天就在響。任何 bootstrap 方案（A/B/C 皆同）算出的 `hard` 都必須通過這道檢查，這是本 ADR 決策之外的硬性後置條件。

## 候選方案

### A. Σ 現有 ns hard 繼承（已被提案人否決）

`suite hard = Σ 成員現有 RQ hard`，搭配 `floor = 現有 hard`（Σfloors = hard、共享池 = 0）可達成遷移日行為與 v1 完全等價、阻力最小。

**否決理由**：v2 上線第一天實質是「換皮的 v1 靜態切分」——囤積數字被合法化（痛點 i 未解）、共享彈性關閉、還需在 ADR-0012 開 floorRatio 豁免；「事後收斂」全靠治理紀律，沒人調降 floors 就永遠停在退化狀態。與 v2 初心直接衝突。

> **ADR-0015 之後**：`floor = 現有 hard` 這半個做法已無從實施（floors 不再可填），A 案退化為單純的「`hard = Σ 現有 RQ hard`」。它不再會關掉共享彈性——推導出的 Σfloors 遠小於 Σ 現有 hard，共享池反而很大——但囤積被合法化進 suite hard 這個核心否決理由完全不變，且 `hard` 相對真實負載嚴重寬鬆會讓「Σ suite hard ≤ allocatable × factor」這道全域不變量提早耗盡。維持否決。

### B. 從實際用量初始化（提案人傾向）

```
suite hard = Σ 成員觀測峰值（如近 30 天 P95）× 安全係數
floor(i)   = 該 ns 的真實需求基準（HPA minReplicas 對應量或觀測峰值）  ← ADR-0015 後作廢，改由 controller 推導
共享池     = hard − Σfloors > 0，第一天即有共享彈性
```

> **ADR-0015 之後**：第二行作廢——floor 由 controller 推導，不需要人算初值。本案簡化為「只用觀測峰值定 `hard`」，且必須通過上文的定價約束 `hard ≥ Σbaseline ÷ 0.64`（`Σbaseline` 可從 workload 宣告直接算出，不需時序資料）。這其實讓 B 案更容易執行：安全係數不再是憑感覺的一個數字，而有了一條可對照的下限。

- (+) 數字第一天就誠實（痛點 i 開局即解）；囤積在遷移日被回收，但租戶失去的只是從未使用的帳面數字，真實需求由 floor 硬保障。
- (+) dry-run 報告可逐 suite 呈現「新額度 vs 實際用量」，佐證溝通；凍結不驅逐兜底（峰值估低只凍結新消耗＋告警，無服務中斷）。
- (−) 遷移阻力大於 A：帳面額度縮水需要溝通；峰值窗口與安全係數的選定需要方法論（併入 Issue #3）。

### C. 不做 bootstrap，逐 suite 人工議定

首版數字由管理者與 suite owner 逐一協商。

- (+) 最有彈性、每個 suite 可個案處理。
- (−) 回到「憑感覺填數字」——正是痛點 i 本身；suite 數量成長後無法規模化，且不同 suite 標準不一。

## 待團隊討論

範圍已縮減為「只決定 `spec.hard`」（floors 由 ADR-0015 推導，不再是本 ADR 的議題）。

1. 選 A / B / C（或混合，如 B 為預設、爭議 suite 走 C）？
2. 若選 B：峰值窗口（30 天？涵蓋業務週期？）與安全係數怎麼定？下限已由定價約束 `hard ≥ Σbaseline ÷ 0.64` 給出，待討論的是要在下限之上留多少。
3. 帳面額度回收的溝通策略要不要納入 §9 Phase 1 的租戶溝通？

## Decision

（待團隊討論——定案後更新狀態，並同步 proposal §9 Phase 0 與 Issue #3。

已定之部分：`spec.hard` 無論採哪一案，都必須滿足 `Σbaseline ≤ hard × floorRatio ÷ (1 + surge)`——此條由 [ADR-0015](0015-derived-namespace-floors.md) 帶入，非本 ADR 的選項。）
