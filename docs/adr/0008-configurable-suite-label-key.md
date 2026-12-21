# ADR-0008：suite label key 預設 suite、以 flag 可設定

- 狀態：Accepted（2026-08-04）
- 決策：D8

## Context

Namespace 上標記所屬 suite 的 label key 是 controller 選取成員 ns 的依據。不同環境或團隊可能採用不同的標籤命名慣例。候選：寫死固定 key（如 `suite`）；設為可設定；強制規範前綴命名（如 `quota.wys1203.dev/suite` 或 `wys1203.dev/product-suite`）。

## Decision

controller flag `--suite-label-key`，預設 `suite`。

## Rationale

- 提供簡潔通用的預設值 `suite`，開箱即用。
- 透過 flag 提供可設定性，能無縫適配既有部署環境的標籤慣例，不強迫遷移現有 namespaces。
- 未來若調整或標準化 label 命名，改 flag 即可平滑切換，PSRQ CR 本身不受影響（CR 只存 label 值，不存 key）。

## Consequences

- (+) 預設值簡潔通用，開箱即用；保留適配不同環境慣例的演進彈性。
- (−) label key 成為部署設定的一部分，多 cluster 部署時需注意一致性。
