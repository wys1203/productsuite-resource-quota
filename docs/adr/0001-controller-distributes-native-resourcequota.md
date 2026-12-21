# ADR-0001：以 controller 動態發配原生 ResourceQuota 作為執行架構

- 狀態：Accepted（2026-08-04）
- 決策：D1

## Context

PSRQ 要對「namespace 群組」施加共享配額，需要一個 enforcement 機制。候選方案：

- **A. Controller 動態發配原生 RQ（Capsule-style）**：controller 在每個成員 ns 維護受管 ResourceQuota，動態調整 hard；阻擋由 kube-apiserver 內建 quota admission 執行。
- **B. ValidatingWebhook 攔截 pod**：自建 webhook 攔所有 pod/workload 建立，即時加總群組用量後放行或拒絕。
- **C. 靜態切分**：PSRQ 直接宣告每個 ns 分多少，controller 只同步固定值。

## Decision

採方案 A。

## Rationale

- C 失去「群組共享彈性」——ns-a 用不完的額度 ns-b 不能借用，與手動管理多個 RQ 差異不大，不滿足需求。
- B 嚴格不超額且錯誤訊息直接，但在 pod 建立關鍵路徑上多一個單點依賴：webhook 故障時 fail-open 失去保護、fail-closed 阻斷整個 cluster；高頻建 pod 時另有效能壓力與 race。
- A 重用 K8s 原生 quota 的原子性與可靠性；自建元件故障不影響工作負載建立（受管 RQ 仍在，只是 hard 停止更新）。

## Consequences

- (+) pod 路徑零侵入；controller 掛掉時系統 degrade 成「靜態 RQ」而非失去保護。
- (−) 多個 ns 在 controller 重算完成前同時消耗存在毫秒級 race window，可能小幅超過 suite 總額。以 metric 監控，不做強一致補償。量化分析（誤差上界 `(N−1)×池剩餘`、自限性質、API server/etcd 負載評估與自適應同步策略）見 [analysis/recompute-load-and-error.md](../analysis/recompute-load-and-error.md)。
- 受管 RQ 的 hard 會持續變動，運維判讀需以 PSRQ status 為準（design.md §11）。
