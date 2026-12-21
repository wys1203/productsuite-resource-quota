# ADR-0006：未涵蓋的 namespace 純 opt-in、不受任何限制

- 狀態：Accepted（2026-08-04）
- 決策：D6

## Context

兩類 namespace 不在任何 PSRQ 管轄下：完全沒有 `suite` label 的，以及有 label 但尚無對應 PSRQ CR 的。候選：

1. **兩者都不限制**（純 opt-in）。
2. **有 label 無 CR → 凍結**（塗 hard=0 的 RQ 直到有人建 CR）。
3. **強制所有 ns 都要入 suite**（連沒 label 的都視為違規）。

## Decision

採方案 1。PSRQ 只管「有 label 且有 CR」的 ns，其餘完全不碰。

## Rationale

- 方案 2 引入順序耦合：「先貼 label 後建 CR」的正常導入順序會直接凍結現有環境，風險高。
- 方案 3 要為 kube-system 等系統 ns 維護豁免名單，超出目前需求。
- 未納管部分的容量失控風險由 ADR-0004 的 `requestsFactor < 1.0` headroom 處理，屬容量治理而非逐 ns 阻擋。

## Consequences

- (+) 導入安全，行為單純，逐 suite 漸進上線。
- (−)「有 label 但無 CR」的 ns 是治理盲區——以 `psrq_orphan_namespaces` metric 曝光供盤點。
