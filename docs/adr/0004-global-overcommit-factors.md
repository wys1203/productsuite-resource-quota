# ADR-0004：全域容量不變量與 controller 層級的 overcommit 比例

- 狀態：Accepted（2026-08-04）
- 決策：D4

## Context

需求：配額不能「隨便圈隨便給」——requests 總量受 cluster 實際容量限制，limits 允許 overcommit 但不能誇張。候選：

1. **全域比例設定**：controller 統一設定 requestsFactor / limitsFactor，webhook 依此驗證。
2. **比例寫在各 PSRQ**：每個 CR 自帶 overcommit 比例。
3. **只告警不阻擋**：webhook 不拒絕，僅 status/event 標記。

## Decision

採方案 1。不變量（僅 CPU/memory）：

- Σ(所有 PSRQ 的 `requests.*`) ≤ Σ(node allocatable) × `requestsFactor`（預設 1.0）
- Σ(所有 PSRQ 的 `limits.*`) ≤ Σ(node allocatable) × `limitsFactor`（預設 2.0）

由 validating webhook 在 PSRQ CREATE/UPDATE 時驗證（以異動後的全體總和對照當前 allocatable）。storage 不做此檢查。

## Rationale

- 方案 2 治理意義蕩然——能寫 CR 的人就能放寬比例，等於沒有總量控制。
- 方案 3 違反需求本意（阻止超賣，而非事後通知）。
- `requestsFactor` 可設 <1.0，為未納管的 ns 與系統元件保留 headroom（與 ADR-0006 的純 opt-in 配套）。
- storage 排除的原因：NetApp 後端容量不在 K8s API 內，node allocatable 無對應概念；storage 上限只能是管理者輸入的治理數字。

## Consequences

- (+) 總量控制集中、可稽核；比例調整是一次 controller 設定變更。
- (−) node 縮水時既有 PSRQ 可能回溯性違反不變量——不回溯拒絕，改以 `ClusterOvercommitted` condition 告警（ADR-0005 的凍結哲學一致）。
- webhook 需查詢 node allocatable（cache 即可，精度要求不高）。
