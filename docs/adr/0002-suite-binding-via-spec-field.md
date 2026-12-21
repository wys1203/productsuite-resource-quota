# ADR-0002：以 spec.productSuite 欄位綁定 suite，webhook 保證唯一性

- 狀態：Accepted（2026-08-04）
- 決策：D2

## Context

PSRQ 需要指定它管轄哪些 namespaces。候選：

1. **CR name = suite 名**：K8s 保證 name 唯一，天然免查重。
2. **spec.productSuite 欄位**：CR 名自由，spec 存 label 值，需 webhook 查重。
3. **任意 namespaceSelector**：完整 labelSelector 語法，需複雜的 selector 重疊偵測。

叢集中既有的 label 值含大寫（`Team-Alpha`、`Core-Infra`），而 K8s 物件名稱受 DNS-1123 限制（僅小寫），方案 1 無法直接表達；小寫對映又因 label selector 只支援精確比對而迫使 controller 全量列舉過濾，且 `Team-Alpha`/`TEAM-ALPHA` 會撞名。

## Decision

採方案 2：`spec.productSuite` 精確存放 label 值（大小寫敏感），validating webhook 拒絕同 suite 的第二個 CR。

## Rationale

- 與既有部署環境的 label 值完全相容，selector 直接精確比對。
- 方案 3 的重疊偵測複雜且與「一個 ns 只屬一個 suite」的現實不符——單一 label key 已天然保證 ns 不會同屬多個 suite，不需要 selector 彈性。
- webhook 只攔 PSRQ CR 的低頻管理操作，fail-closed 無工作負載風險。

## Consequences

- (+) 「一個 suite 一個 PSRQ」+「一個 ns 一個 suite」兩條不變量分別由 webhook 與 label 機制保證。
- (−) 引入 webhook 依賴（本就因容量檢查需要，見 ADR-0004，邊際成本為零）。
- controller 另做防禦性重複偵測（webhook 被繞過時最舊 CR 生效），縱深防禦。
