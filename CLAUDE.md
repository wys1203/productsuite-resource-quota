# productsuite-resource-quota

ProductSuiteResourceQuota (PSRQ) v2 — 以 Go + kubebuilder 重寫的 Kubernetes Custom Resource，將 namespace 層級的 ResourceQuota 延伸到「Product Suite」（共享 `suite` label 的一組 namespaces），提供叢集容量感知的配額治理。

`AGENTS.md` 是指向本檔的 symlink；只編輯 `CLAUDE.md`。

## 文件地圖（權威來源）

| 要查什麼 | 去哪 |
|---|---|
| 設計（公式 §6、reconcile §7、webhook §5、flags §12） | `docs/design.md` |
| 為什麼這樣決定 | `docs/adr/`（0001–0015；衝突時以 ADR 為準並明講） |
| 詞彙定義（沿用，不要發明同義詞） | `docs/glossary.md` |
| 指標、告警、runbook | `docs/observability.md` |
| 提案（給決策者看的敘事版） | `docs/proposal/productsuite-resource-quota-v2.md` |
| 實作進度與任務拆解 | GitHub Issues：spec #6，任務 T1–T11 = #7–#17 |

進度以 GitHub Issues 與程式碼為準，不要在文件裡另記進度。

## 程式碼結構

```
api/v1alpha1/*_types.go        CRD 型別（+kubebuilder markers）
internal/allocator/            發配引擎（純函式，無 client-go；design.md §6）
internal/controller/           Reconciler
internal/webhook/              Validating webhook（尚未建立，T5）
cmd/main.go                    Manager 入口
config/samples/                範例 CR（可編輯）
test/e2e/                      kind e2e
```

## 不可手改（自動產生）

- `config/crd/bases/*.yaml`、`config/rbac/role.yaml`、`config/webhook/manifests.yaml` ← `make manifests`
- `**/zz_generated.*.go` ← `make generate`
- `PROJECT` ← `kubebuilder` CLI

不要刪除 `// +kubebuilder:scaffold:*` 標記，不要搬動檔案；新增 API / webhook 用 `kubebuilder create api|webhook`，不要手建。

## 改完之後

- 改了 `*_types.go` 或 markers：`make manifests generate`
- 改了 `*.go`：`make lint-fix && make test`

## 測試

- `make test` 使用 envtest（真實 API server + etcd）。controller / webhook / e2e 用 **Ginkgo + Gomega**，設定見 `suite_test.go`。
- **例外：純邏輯套件**（無 client-go、無 I/O，例如 `internal/allocator`）用標準 `testing` 搭配 table-driven。設計文件的規則本身就是表格（design.md §6.3、ADR-0011 情境表），Go table 可一對一對應。
- e2e 只能跑在專用 Kind cluster，絕不對真實 dev/prod cluster 執行。

## 實作規則

- Reconcile 必須冪等；更新前先 re-fetch；status 用 `metav1.Condition`、時間用 `metav1.Time`。
- 次要資源用 `.Owns()` / `.Watches()`，不要只靠 `RequeueAfter`。
- 受管 RQ 只增刪改帶 `quota.wys1203.dev/managed-by` label 者，絕不碰人工建立的 RQ（design.md §7）。
- 第三方 CRD（KEDA `ScaledObject`）不可直接放進 informer cache（design.md §7）。
- Log 訊息遵循 [K8s logging style](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-instrumentation/logging.md#message-style-guidelines)：首字大寫、不加句點、過去式、指明物件型別（`"Deleted Pod"`），key-value 成對。
- RBAC 以 `+kubebuilder:rbac` markers 宣告於 controller。

## Agent skills

### Issue tracker

Issues 追蹤於本 repo 的 GitHub Issues（`wys1203/productsuite-resource-quota`），透過 `gh` CLI 操作。See `docs/agents/issue-tracker.md`.

### Triage labels

使用預設的五個 canonical 標籤：`needs-triage`、`needs-info`、`ready-for-agent`、`ready-for-human`、`wontfix`。See `docs/agents/triage-labels.md`.

### Domain docs

Single-context 佈局：詞彙表為 `docs/glossary.md`（無根目錄 `CONTEXT.md`），決策為 `docs/adr/`。See `docs/agents/domain.md`.
