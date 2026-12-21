# ADR-0010：以 spec.excludedNamespaces 支援例外 namespace

- 狀態：Accepted（2026-08-04）
- 決策：D11

## Context

需要支援「有 `suite` label 但不受 quota 管轄」的例外 ns。候選：

1. **PSRQ spec 排除清單**：`spec.excludedNamespaces`，豁免權在管 CR 的人手上。
2. **namespace annotation 豁免**：如 `quota.wys1203.dev/exempt: "true"`，方便但能改 ns metadata 的人即可自我豁免。

另一個子決策：被排除的 ns 用量要不要計入 suite 總量？

## Decision

採方案 1。被排除的 ns **完全置身事外**：不建受管 RQ、用量不計入 suite 總量；`status.excludedNamespaces` 保持可見。

## Rationale

- 豁免是治理決策，權限應與 quota 管理權一致（PSRQ CR 的 RBAC），且集中一處可稽核；annotation 豁免會讓 quota 被 ns 管理者架空。
- 「計入但不受限」比不計入更危險——例外 ns 會默默消耗共享池，把其他守規矩成員的額度榨乾，且難以察覺。完全排除的語意最可預測。

## Consequences

- (+) 例外集中管理、可稽核、status 可見。
- (−) 被排除 ns 的實際用量脫離 suite 視野，其容量佔用回到 ADR-0004 的全域 headroom（requestsFactor）治理範疇。
