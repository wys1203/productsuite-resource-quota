# v2 可觀測性設計（Metrics / Alerts / SLO / Runbook）

> 目標：讓 Day 2 維運能回答四類問題——**配額狀態如何**（業務）、**發配引擎健不健康**（機制）、**守門有沒有在守**（webhook）、**系統有沒有偷偷壞掉**（一致性與程序健康）。
> 關聯：design.md §9（摘要）、analysis/recompute-load-and-error.md（L2 指標的理論依據）、proposal §10 M3（實作里程碑）。
> 2026-08-24 依 [ADR-0015](adr/0015-derived-namespace-floors.md) 新增 floor 推導層的指標與告警，並確立 **event 雙發**規則（§10）。

## 0. 設計原則

1. **前綴統一 `psrq_`**，自訂指標全部掛在此前綴下；controller-runtime / client-go 內建指標照原名使用，不重造。
2. **Cardinality 紀律**：允許的 label 僅 `suite`、`namespace`、`resource`、少量枚舉（`result`、`rule`、`trigger`）。`namespace` label 只出現在成員 ns 相關指標（上限 = 成員數，數十級），絕不掛 pod 級 label。
3. **內建的先用**：controller-runtime 已免費提供 reconcile/workqueue/webhook 指標，自訂指標只補「v2 特有語意」。
4. **每個告警都要有 runbook 動作**——收到告警卻不知道做什麼的告警是噪音（見 §5）。

## 1. L1 配額業務層（管理者與租戶視角）

| 指標 | 型別 | Labels | 用途 |
|------|------|--------|------|
| `psrq_suite_hard` | Gauge | suite, resource | suite 配額上限 |
| `psrq_suite_used` | Gauge | suite, resource | suite 當前用量（Σ 成員 used） |
| `psrq_suite_utilization_ratio` | Gauge | suite, resource | used/hard，核心容量告警來源。**`hard = 0`（禁用資源，design.md §5-2）時不輸出該 label 組合**——禁用資源沒有「使用率」可言；輸出 0 會誤導成很閒，輸出 NaN 會讓 `> 0.8` 的告警規則行為不定 |
| `psrq_suite_pool_remaining` | Gauge | suite, resource | 共享池剩餘——比 utilization 更早的凍結預警（floor 未用不算可用） |
| `psrq_suite_floor_total` | Gauge | suite, resource | Σ 已授予 floors（觀察 floorRatio 消耗） |
| `psrq_suite_floor_budget_ratio` | Gauge | suite, resource | Σ granted /（hard × floorRatio）——預算閘門的餘裕，接近 1 即 suite 該擴額 |
| `psrq_suite_floor_demand_ratio` | Gauge | suite, resource | Σ floor demand / hard——**讓所有成員保底全額授予所需的最小 floorRatio**。上線後觀察各 suite 的分布來決定 floorRatio（Issue #3）：長期遠低於預設 0.8 則 0.8 足夠；逼近 0.8 的 suite 該擴額，而不是調高 floorRatio |
| `psrq_suite_baseline_total` | Gauge | suite, resource | Σ baseline（未含 surge）——`Σbaseline / hard` 即 [Issue #3](https://github.com/wys1203/productsuite-resource-quota/issues/3) 校準 `floorRatio` 所需的實測值 |
| `psrq_suite_overshoot` | Gauge | suite, resource | max(used − hard, 0)——race window 與退化情境的直接觀測 |
| `psrq_suite_member_count` | Gauge | suite | 成員 ns 數 |
| `psrq_suite_excluded_count` | Gauge | suite | 例外 ns 數（可稽核性） |
| `psrq_suite_condition` | Gauge (0/1) | suite, type | Ready / Exceeded / ClusterOvercommitted / FloorBudgetExhausted |
| `psrq_floor_derivation_degraded` | Gauge (0/1) | suite, reason (keda_unavailable\|limitrange_missing) | 推導層降級中——scale-to-zero 服務可能拿到 floor 0，**不得靜默**（ADR-0015 §7） |
| `psrq_namespace_used` | Gauge | suite, namespace, resource | 逐 ns 用量 |
| `psrq_namespace_hard` | Gauge | suite, namespace, resource | 受管 RQ 當前 hard（觀察動態發配行為） |
| `psrq_namespace_floor_demand` | Gauge | suite, namespace, resource | 從 workload 宣告推導出的 floor 需求（ADR-0015 §1） |
| `psrq_namespace_floor_granted` | Gauge | suite, namespace, resource | 實際授予的 floor（＝生效的 floor，取代原 `psrq_namespace_floor`）。**與 demand 背離即為未滿足需求**，可歸因到具體 namespace |
| `psrq_namespace_floor_gate_blocked` | Gauge (0/1) | suite, namespace, gate (pressure\|budget) | 該 ns 的 floor 上調正被哪一道閘門擋住——區分「池子空了要等」與「預算滿了要擴 hard」，兩者處置不同 |
| `psrq_cluster_committed_ratio` | Gauge | resource, kind (requests\|limits) | Σ suite hard / (allocatable × factor)，全域不變量餘裕 |
| `psrq_orphan_namespaces` | Gauge | — | 有 suite label 但無對應 CR 的 ns 數（治理盲區） |

## 2. L2 發配引擎層（controller 機制視角）

**內建（controller-runtime / workqueue，免費）**：`controller_runtime_reconcile_total{result}`、`controller_runtime_reconcile_errors_total`、`controller_runtime_reconcile_time_seconds`、`workqueue_depth`、`workqueue_queue_duration_seconds`、`workqueue_retries_total`。

**自訂（v2 特有語意）**：

| 指標 | 型別 | Labels | 用途 |
|------|------|--------|------|
| `psrq_recompute_total` | Counter | suite, trigger (rq_used\|ns_label\|cr_change\|node\|resync) | 重算頻率與觸發來源分布——驗證 analysis 的負載假設 |
| `psrq_managed_rq_writes_total` | Counter | suite, result (updated\|skipped_noop\|skipped_quantized\|skipped_debounced\|error) | **寫入放大的直接觀測**：updated/(skipped 總和) 比例驗證壓制手法有效性 |
| `psrq_stale_window_seconds` | Histogram | — | **重算間隙的實測**：從觀測到 used 變化 → 對應 hard 寫回完成的耗時。race window 理論上界的現實對照，自適應同步的調校依據 |
| `psrq_sync_mode` | Gauge (0/1) | suite | 自適應同步當前檔位（0 放鬆 / 1 收緊），與 stale_window 對照 |

## 3. L3 Webhook 層（守門視角）

**內建**：`controller_runtime_webhook_latency_seconds`、`controller_runtime_webhook_requests_total{code}`、`controller_runtime_webhook_requests_in_flight`。

**自訂**：

| 指標 | 型別 | Labels | 用途 |
|------|------|--------|------|
| `psrq_webhook_denials_total` | Counter | rule (duplicate_suite\|hard_allowlist\|hard_value\|overrides_keys\|cluster_capacity\|excluded_ns) | 哪條規則在擋人、擋多頻繁——capacity 拒絕率上升 = cluster 快分完的領先指標。（`floors_constraint` → `overrides_keys`：`Σfloors ≤ hard` 的驗證已移交 controller runtime，webhook 只剩驗 `overrides` 的 key，見 design.md §5。新增 `hard_value`：`spec.hard` 有**負值**，2026-08-26，見 design.md §5-2——`hard: 0` 是合法的「禁用該資源」，不在此列） |

## 4. L4 一致性與防禦層（有沒有偷偷壞掉）

| 指標 | 型別 | Labels | 用途 |
|------|------|--------|------|
| `psrq_duplicate_suite_conflicts` | Gauge | — | 防禦性偵測到的重複 suite CR 數（webhook 被繞過的證據，應恆為 0） |
| `psrq_managed_rq_drift_total` | Counter | suite | 受管 RQ 被外部修改而被 controller 修復的次數（RBAC 漏洞或人為誤操作的證據，應趨近 0） |

**程序健康（內建，免費）**：leader election（`leader_election_master_status`）、API client（`rest_client_requests_total{code}`）、webhook 憑證到期（certwatcher metrics）、cache sync、Go runtime（goroutines/GC/memory）。

## 5. 遷移期（report-only 模式專屬）

| 指標 | 型別 | Labels | 用途 |
|------|------|--------|------|
| `psrq_dryrun_simulated_denials_total` | Counter | suite, classification (semantic_diff\|suspected_bug) | 回放比對的量化輸出，Phase 1 驗收（誤擋 = 0）的直接依據 |
| `psrq_dryrun_simulated_hard` | Gauge | suite, namespace, resource | 「若生效 hard 會是多少」，供切換前逐 suite 檢視 |

## 6. 建議告警規則

嚴重度：P1 = 立即介入、P2 = 上班時間處理、P3 = 週會檢視。門檻標 `[待調]` 者於 dry-run 期間校準。

| 告警 | 條件（概念式） | 嚴重度 | Runbook 動作 |
|------|---------------|--------|--------------|
| SuiteUtilizationHigh | utilization_ratio > 0.8 持續 15m | P2 | 通知 suite owner 評估擴額（走 ADR-0013 流程），對照 pool_remaining 判斷急迫性 |
| SuitePoolExhausted | pool_remaining == 0 且未 Exceeded 持續 10m | P2 | 共享成長已凍結、floor 內仍可長；同上評估擴額 |
| SuiteExceeded | condition{type=Exceeded} == 1 持續 5m | P2 | 查 overshoot 來源（帶載加入？調降？race？）；依 ADR-0011 語意決定處置 |
| SuiteOvershootLarge | overshoot > hard × 0.1 [待調] | P1 | 超額顯著——確認是否退化情境誤操作，評估回滾該管理操作 |
| ClusterOvercommitted | condition{type=ClusterOvercommitted} == 1 | P1 | Node 縮水或容量異動；檢查 node 狀態，必要時調降 suite hard 或補容量 |
| FloorBudgetExhausted | condition{type=FloorBudgetExhausted} == 1 | P2 | 預算閘門用罄：`Σ granted` 已達 `hard × floorRatio`。看 `floor_budget_ratio` 與 `baseline_total`——若 `Σbaseline / hard` 已逼近 `floorRatio ÷ (1+surge)`，這是 suite 該擴額的結構性訊號（ADR-0014 定價約束），走 ADR-0013 流程；不要調高 `floorRatio` 了事，那等於挖走共享池。<br>**先分流**：若缺口資源的 `suite_hard` 為 0，這不是擴額訊號而是**禁用資源被宣告使用**（design.md §5-2）——`hard × floorRatio = 0` 使 `granted` 恆為 0。處置是改該 ns 的 workload 宣告，或改 `spec.hard` 解禁，兩者都走 ADR-0013 |
| FloorDemandUnmet | `floor_granted < floor_demand` 對任一 ns 持續 15m [待調] | P2 | **誰被卡住、差多少**（`SuitePoolExhausted` 只說池子空了）。先看 `floor_gate_blocked` 的 gate label：`pressure` = 池子空、等自然收斂或擴 hard；`budget` = 同上一列處置。缺口 ns 的 HPA 在尖峰可能擴不上去 |
| FloorDerivationDegraded | `floor_derivation_degraded == 1` 持續 5m | P1 | 推導層降級：KEDA `ScaledObject` 讀不到（CRD 移除？RBAC？）或成員 ns 缺 LimitRange。**scale-to-zero 服務此時 floor = 0，清晨擴不回來**——查 RBAC 與 CRD 狀態，未解前以 `overrides` 手動兜底 |
| ReconcileErrorsHigh | reconcile error ratio > 5% 持續 10m [待調] | P1 | 看 controller log；常見：API throttling、RQ 寫入衝突 |
| StaleWindowSlow | stale_window p99 > 5s 持續 10m [待調] | P2 | 發配變慢 = race window 變大；查 workqueue depth、API 延遲、自適應檔位是否卡在放鬆 |
| DriftDetected | drift_total 增加 | P3 | 有人在動受管 RQ——查 audit log，收斂 RBAC |
| DuplicateSuiteCR | duplicate_suite_conflicts > 0 | P1 | webhook 被繞過（webhook 掛了？）；查 webhook 可用性，刪除重複 CR |
| WebhookDown / CertExpiring | webhook 5xx 或憑證 < 14d 到期 | P1/P2 | suite 管理操作被阻斷（工作負載不受影響）；修 webhook / 換證 |
| ControllerDown | up == 0 或 leader 遺失 > 5m | P1 | 系統退化為靜態 quota（保護仍在、發配停止）；重啟並確認 leader election |

## 6.1 Event 雙發規則（ADR-0015 §7）

PSRQ 是 cluster-scoped 物件——只把 event 掛在它身上，等於租戶完全看不到。凡與成員 ns 相關的事件一律發兩份：

| 收件對象 | `involvedObject` | 誰在看 |
|----------|------------------|--------|
| 平台 | PSRQ | dashboard、`kubectl describe psrq` |
| 租戶 | 該 ns 的**受管 RQ** | `kubectl get events -n <ns>`，與原生 `FailedCreate`／`exceeded quota` 並排 |

適用事件：`Exceeded`／凍結、floor 需求未滿足（`FloorDemandUnmet` 的個案）、推導層降級、發配失敗。租戶因此不需要知道 PSRQ 的存在就能自我診斷——這是推導式 floors 的必要補償：租戶失去了「自己填一個大數字」的欄位，系統就必須替他把缺口喊出來。

## 7. SLO 建議 [待團隊確認]

| SLI | 目標（初始值，dry-run 後校準） |
|-----|------|
| 發配延遲：`psrq_stale_window_seconds` p99 | 收緊模式 < 1s；放鬆模式 < 30s |
| Reconcile 成功率 | > 99.5%（7 天窗口） |
| Controller 可用性（leader 存在） | > 99.9%——注意故障語意是「退化非失效」，此 SLO 寬鬆度可高於一般服務 |
| Webhook 可用性 | > 99.5%——僅影響低頻管理操作 |

## 8. Dashboard 佈局建議（Grafana）

1. **Fleet Overview**（管理者首頁）：cluster_committed_ratio、各 suite utilization 熱圖、condition 異常清單、orphan_namespaces。
2. **Suite Drill-down**（per-suite，變數選 suite）：hard/used/pool_remaining 時序、逐 ns used vs floor_granted vs hard 堆疊、**floor_demand vs floor_granted 缺口**（未滿足需求的主視覺）、baseline_total vs hard（定價約束的對照）、overshoot、condition 歷史。
3. **Controller Internals**（維運）：reconcile 延遲/錯誤、workqueue depth、writes_total 分項（壓制手法有效性）、stale_window 分位數、sync_mode、webhook 延遲與 denials。
4. **Migration**（Phase 1–2 期間）：dryrun_simulated_denials 分類趨勢、simulated_hard vs 現有 RQ hard 對照。

## 9. 落地備註

- 指標實作屬 proposal §10 **M3** 範圍；`stale_window` 與 `writes_total` 建議 **M2 就進**（公式與寫入路徑成形時埋點最便宜，且 M3 的自適應同步調校依賴它們）。
- 告警規則與 dashboard 以 code 管理（PrometheusRule / dashboard JSON 隨 chart 交付），每座 cluster provision 自帶——呼應「知識產品化」。
- `[待調]` 門檻與 §7 SLO 目標在 Phase 1 dry-run 期間以實測數據定案。
