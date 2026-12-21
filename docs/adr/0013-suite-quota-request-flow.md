# ADR-0013：suite 總額申請流程（GitOps PR + CODEOWNERS）

- 狀態：Accepted（2026-08-11）
- 相關：[Issue #4](https://github.com/wys1203/productsuite-resource-quota/issues/4)、ADR-0007（API 命名）、proposal §4.3/§4.4

## Context

「申請調 suite 總額」是 v2 唯一保留的人工流程（讀者測試指出全文未描述）。需決定：發起者、管道、批准者對應、審核依據、緊急路徑。

## Decision

**管道：GitOps PR。** v2 CR 的 YAML 存於 GitOps repo（ArgoCD/Flux 同步到 cluster），申請 = 對 CR 開 PR 改 `spec.hard`（floors、excludedNamespaces 等 spec 變更同此流程）。審核、audit trail、回溯由 git 免費提供；cluster 內只有 GitOps controller 的 service account 持有 v2 CR 寫入權，人類一律走 git。

**發起者：任何人可開 PR。** GitOps 下「能開 PR」與「能 merge」是兩件事，控制點完全放在批准；不限制發起者，租戶、SRE、未來的調額建議工具都能發起。

**批准者：per-cluster 路徑 + CODEOWNERS。** CR 依 cluster 分目錄（如 `clusters/<cluster>/quota/*.yaml`），CODEOWNERS 逐路徑指定：shared cluster 路徑 → 平台團隊；dedicated cluster 路徑 → 該 cluster 的 operational owner 團隊。GitHub 原生強制 required review，零自建機制；operational owner 的批准權隨 cluster provision 一起交付（一行 CODEOWNERS），呼應「知識產品化」（痛點 h）。

**審核依據：PR template 嵌 checklist。** 申請 PR 強制附：當前利用率（metric 連結，used/hard）、申請理由（新業務？成長趨勢？）、需求量依據。職責劃分——「**給不給得起**」由 webhook 把關（Σ ≤ allocatable × factor，超過直接拒），人工只審「**值不值得給**」；舉證責任在申請者，審核有一致性基準（回應痛點 g）。roadmap 的調額建議值（proposal §10）未來直接填入同一 template，流程不變。

**緊急路徑：加速 PR，不開後門。** 緊急時仍走 PR，但 CODEOWNERS 任一成員 approve 即 merge（on-call 輪值覆蓋），Argo/Flux 同步後秒級生效，事後補完整資訊。不設 kubectl break-glass——GitOps self-heal 下直接改 CR 會被 revert，後門機制本來就不成立；且 floor 已為尖峰擴容提供第一道預先保障，需要緊急擴 suite 總額的情境應屬罕見，不值得為它破壞 git 單一事實來源。

## 其他被考慮的方案

| 方案 | 否決原因 |
|------|---------|
| 工單系統 | 多一層系統、audit 與實際變更分離；租戶本就熟悉 PR 流程 |
| kubectl + RBAC 直改 | 失去人工審核環節；cluster-scoped 資源的 per-object RBAC 需額外機制（OPA 等） |
| 限 suite 代表發起 | 需維護 suite→代表對照表，GitHub 難硬性強制，實質只能靠慣例 |
| 單一審核群組（不分 cluster） | dedicated cluster 審核未下放，平台團隊仍是瓶頸，違背痛點 h 解法 |
| 硬規則自動判（利用率門檻等） | MVP 階段規則定錯會擋正當需求（新業務零利用率）；等建議值 roadmap 有數據後再演進 |
| break-glass kubectl | 為罕見情境引入特權帳號、self-heal 暫停、git 分歧三個新風險點 |

## Consequences

- (+) 全流程零自建元件（GitHub + GitOps 原生能力）；批准權交付 = 一行 CODEOWNERS。
- (+) 審核量的「數量級下降」有了具體流程承載：從每 ns 每次調整的 PR 收斂為每 suite 總額異動的 PR。
- (−) 依賴 GitOps repo 的目錄紀律（CR 放錯路徑 = 批准權錯位），provision 自動化需保證佈局正確。
- (−) 緊急路徑的下限是「一位 CODEOWNER 的回應時間」——on-call 輪值需涵蓋此職責。
