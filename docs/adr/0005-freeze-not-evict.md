# ADR-0005：超額情境凍結不驅逐

- 狀態：Accepted（2026-08-04）
- 決策：D5

## Context

三種情境會讓現實用量跑到配額前面：quota 調降至低於用量、node 縮水、帶既有負載的 ns 加入 suite。候選反應：

1. **凍結不驅逐**：既有負載不動，hard 收斂到 used 以凍結新消耗，status/event/metric 通報。
2. **凍結 + 自動回收**：controller 主動刪除/縮容超額負載。

## Decision

採方案 1，與原生 ResourceQuota「hard < used 不驅逐、只擋新消耗」的行為一致。

## Rationale

- 自動刪 pod 在生產環境風險極大（刪誰？什麼順序？有狀態服務怎麼辦），不適合作為第一版行為。
- 凍結語意可預測、不造成線上服務中斷，且由發配公式自然達成（池剩餘歸零時 hard 收斂到 used），無需額外機制。

## Consequences

- (+) 任何配額操作都不會弄掛既有服務；管理者保有處置權。
- (−) 超額狀態需要人介入解除（擴額或縮負載）；靠 `Exceeded` condition、event 與 `psrq_suite_utilization_ratio` 告警驅動。
- 未來若需自動回收，可作為 opt-in 功能另行設計，不影響本決策。
