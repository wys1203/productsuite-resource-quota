# ADR-0009：以 namespaceFloors 保證底額保障 HPA/KEDA 擴容空間

- 狀態：Accepted（2026-08-04；2026-08-24 依 [ADR-0015](0015-derived-namespace-floors.md) 修訂 floors 的來源與守門人）
- 決策：D10

## Context

共享池先到先得有一個危險場景：某成員 ns 的負載暴衝吃光共享餘額後，**另一個** ns 的 HPA/KEDA 在流量尖峰 scale up 時 pod 被 quota admission 拒絕——被別的 namespace 害的。原生 per-ns RQ 沒有此問題（額度獨佔）；共享池把爆炸半徑從單一 ns 擴大到整個 suite。成員 ns 中就有 `team-a-autoscaler`，autoscaling 是一級公民。候選：

1. **保證底額 + 共享池**：每 ns 有 floor，floor 以下的空間永遠保障，超過 floor 才競爭共享池。
2. **只加監控告警**：不改公式，靠管理者把 quota 設在峰值之上。
3. **回到靜態切分**：完全無互相影響，但推翻 ADR-0001 的共享彈性。

## Decision

採方案 1，同時保留方案 2 的告警作為配套。發配公式（逐資源）：

```
共享池        = spec.hard − Σ floors
池內已用(i)   = max(used(i) − floor(i), 0)
池剩餘        = max(共享池 − Σ 池內已用, 0)
hard(i)       = used(i) + max(floor(i) − used(i), 0) + 池剩餘
```

floor 的**數值來源**於 2026-08-24 由 [ADR-0015](0015-derived-namespace-floors.md) 改寫：原本 `spec.namespaceFloors` 提供 `default`（套用每個成員）與 `overrides`（逐 ns 覆寫），現改為 controller 從 workload 宣告推導，`default` 欄位刪除、`overrides` 保留為人工例外出口；未部署任何持續副本的 ns 推導得 floor=0（純共享池，向後相容）。

**守門人也隨之改變**：`Σfloors ≤ hard` 原由 webhook 在 CR 異動時驗證，但推導值不出現在 spec，webhook 已無從驗起——改由 controller 的 runtime 預算閘門（`Σfloors ≤ hard × floorRatio`，[ADR-0012](0012-floor-grant-budget.md)）恆常 enforce。webhook 只剩驗 `overrides` 的 key 合法性。

**本 ADR 的其餘部分不受影響**：發配公式不變，`hard(i) ≥ floor(i)` 的語意與「保障 HPA/KEDA 擴容空間」的目的完全保留——改的只是那個數字從哪裡來。

## Rationale

- 任何時刻 `hard(i) ≥ floor(i)`：即使共享池耗盡，每個 ns 仍能長到 floor，HPA 空間是硬保障而非運維紀律。
- 超過 floor 的部分仍是共享池，保留 ADR-0001 的核心價值。
- 配套 `psrq_suite_utilization_ratio` 告警（建議 >0.8），讓管理者在撞牆前擴額。

## Consequences

- (+) floor 為 HPA minReplicas～預期峰值的空間提供確定性。
- (−) floors 總和佔掉共享池，設太高會退化成靜態切分——floor 應為「必須保障的量」而非「期望用量」。ADR-0015 之後這條不再靠人的自律：推導基準是宣告的 `minReplicas`，要把 floor 抬高就得真的把副本拉起來、真的付資源，過度宣告因此自限。
- 公式複雜度上升，需完整單元測試覆蓋（design.md §13）。
- 「任何時刻 hard(i) ≥ floor(i)」與 ADR-0005 的凍結語意在退化情境（帶載加入、調降 quota）下曾有衝突——已由 [ADR-0011](0011-floor-vs-freeze-under-exceeded.md) 定案採 **floor 優先**：floor 保證無條件成立，Exceeded 時 suite 總量可能超過 hard（上界 Σfloors），配套為 Exceeded 告警與 cluster 層 headroom。
- ~~⚠️ default floor × 動態成員資格可使 Σfloors 超過 hard（webhook 驗證涵蓋不到貼 label 加入）~~——此缺口已由 [ADR-0015](0015-derived-namespace-floors.md) 消滅：`default` 刪除後，空的 namespace 貼上 label 推導得 floor=0，不影響任何人。Σfloors 的上限改由 [ADR-0012](0012-floor-grant-budget.md) 的 runtime 預算閘門恆常把關。
