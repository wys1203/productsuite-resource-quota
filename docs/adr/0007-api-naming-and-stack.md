# ADR-0007：API 命名 quota.wys1203.dev/v1alpha1 與 Go + kubebuilder 技術棧

- 狀態：Accepted（2026-08-04）
- 決策：D7

## Context

CRD 的 API group 會永久出現在每個 CR 的 `apiVersion`，事後難改。候選：`quota.wys1203.dev`（個人網域，簡短且所有權明確）vs `quota.productsuite.io`（功能導向名稱）。技術棧方面，CRD + controller + webhook 的組合有既定業界標準。

## Decision

- API group/version：`quota.wys1203.dev/v1alpha1`
- Kind：`ProductSuiteResourceQuota`，shortName：`psrq`，scope：Cluster
- 技術棧：Go + kubebuilder（controller-runtime）

## Rationale

- `quota.wys1203.dev` 作為個人開源專案網域，簡短、語意明確且所有權完全在作者掌控之下。相較於獨立功能網域（如 `quota.productsuite.io`），個人網域維護成本低、所有權清晰，適合開源專案。
- kubebuilder 是 CRD/controller/webhook 的社群標準腳手架，scaffold 出的專案結構、webhook 憑證管理、envtest 整合最成熟。
- `v1alpha1` 保留 schema 演進空間。

## Consequences

- (+) `kubectl get psrq` 簡潔可用。
- (+) API group 明確且所有權清晰，無跨網域依賴或額外網域維護負擔。
