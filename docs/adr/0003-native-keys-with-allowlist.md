# ADR-0003：spec.hard 沿用原生 RQ key，以白名單限制範圍

- 狀態：Accepted（2026-08-04）
- 決策：D3、D12

## Context

`spec.hard` 的語法候選：

1. **原生 key + 白名單**：沿用 `requests.cpu`、`<sc>.storageclass.storage.k8s.io/requests.storage` 等原生命名，webhook 限制可填的 key。
2. **自定義結構化欄位**：`spec.compute.cpu.requests` 等專屬 schema，CRD 層可驗證但與原生 RQ 需轉換層。
3. **完全開放原生 key**：任何原生 RQ key 都可填。

## Decision

採方案 1。白名單初始為：`requests.cpu`、`limits.cpu`、`requests.memory`、`limits.memory`、任意 `<storageclass>.storageclass.storage.k8s.io/requests.storage`。

## Rationale

- 架構上最終要把值寫進原生 ResourceQuota（ADR-0001），沿用原生 key 零轉換、零歧義。
- 方案 3 超出目前需求，且部分 key（count 類）沒有 allocatable 對應概念，與全域容量檢查（ADR-0004）語意不相容，驗證邏輯反而複雜。
- 未來擴充成本低（見下）。

## 擴充策略（三層）

| 層 | 例子 | 做法 |
|----|------|------|
| 1. Extended resources | `nvidia.com/gpu`、hugepages | 原生 RQ 原生支援，只需放寬白名單，API 不改版 |
| 2. API 物件數量 | `pods`、`count/<resource>.<group>` | 原生 object count quota 支援，只放寬白名單 |
| 3. K8s 外部資源 | NetApp 後端真實容量、license | 原生 RQ 無法承載，需另建 enforcement 點；目前不實作插件框架（YAGNI），僅保留「依 key 分派 enforcement 後端」的設計縫 |

## Consequences

- (+) 未來絕大多數擴充（層 1/2）只是放寬驗證，API 相容。
- (−) 放寬白名單時需同步決定該 key 是否納入全域容量檢查（無 allocatable 概念者需排除，storage 已是先例）。
