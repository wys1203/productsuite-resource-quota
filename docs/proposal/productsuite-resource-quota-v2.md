# ProductSuiteResourceQuota v2 提案

> 狀態：草稿（撰寫中）
> 作者：wys1203
> 讀者：平台團隊（含決策主管）
> 相關文件：[設計文件](../design.md)、[ADR 0001–0015](../adr/)、[重算負載與誤差分析](../analysis/recompute-load-and-error.md)、[Glossary](../glossary.md)（領域詞彙表）

## 1. 摘要

在既有的發放制中，租戶開 PR 申請、由平台維運人員人工審核。這個模型帶來兩個結構性問題：審核人力被沒有盡頭的 namespace quota PR 消耗；而發出去的 quota 因「先搶先贏、佔著不用」與實際用量嚴重失真，容量規劃失去可信參照。完整的痛點盤點共九項，見 §2。

本提案以 Go + kubebuilder 重寫 ProductSuiteResourceQuota 為 v2。核心改變一句話：**ns 的 quota 從「租戶申請、人工審核發放的資產」變成「controller 依即時用量動態計算的結果」**——用不完的額度自動回到 suite 共享池，每個 ns 有搶不走的保證底額，所有 suite 的總額加總受 cluster 真實容量約束，用量數據改讀 K8s 原生統計（不再依賴 Prometheus）。**連保證底額本身也是算出來的**：controller 從各 ns 的 workload 宣告（`minReplicas` × pod requests）推導，沒有任何一個數字需要人填（[ADR-0015](../adr/0015-derived-namespace-floors.md)）。

改變之後最直接的效果：審核工作從「每一個 ns quota PR」收斂為「每一個 suite 總額異動」，數量級下降；quota 數字也重新成為容量規劃可信的參照。代價是對租戶的 breaking change（不再自行申請 ns quota，§4.3）與一組已量化的風險（§7）；遷移採 dry-run → 逐 suite 切換，切換完成（v1 退役）前任何時點可回退（§9）。

**請團隊給三件事**：

1. 方向 buy-in；
2. 對 §8 的開放決策表態——目前只剩**初始配額推導來源**（§8.3，範圍已縮減為「只決定 suite `hard`」）與 §8.2 殘留的兩個小項（公平性取捨、`floorRatio` 的值）。另兩項已由提案人定案：「floor 優先 vs 凍結優先」（§8.1，ADR-0011 Accepted）與「floors 改為從 workload 宣告推導」（§8.4，ADR-0015 Accepted），review 時仍歡迎挑戰；
3. 核准以 1 人 + AI 協作模式投入開發（里程碑見 §10）。

**全文導覽**：§2 痛點與 why now → §3 目標與非目標 → §4 提案內容（只讀一節的話請讀這節）→ §5 架構設計 → §6 為什麼重寫 → §7 權衡與風險 → §8 徵求決策 → §9 遷移計畫 → §10 開發計畫與成本。本文的領域詞彙（allocatable、共享池、凍結、quota admission…）集中定義於 [Glossary](../glossary.md)，首次閱讀建議先掃一遍。

## 2. 背景與痛點

### 2.1 現況

**Product Suite** 是本提案的治理單位：以 namespace label `suite=<SuiteName>` 將多個 namespace 關聯成的群組，代表一條產品線的部署邊界——例如 `team-a-autoscaler` 與 `team-a-reloader` 皆標記 `suite=Team-Alpha`。`suite` 是單一 label key，一個 ns 天然只屬於一個 suite。

既有架構目前以兩層機制管理資源配額：**ProductSuiteResourceQuota v1**（Python 實作的 admission webhook，以 Prometheus 數據驗證 suite 層級的額度）加上**原生 namespace ResourceQuota**（租戶自行開 PR 申請、由平台維運人員人工審核）。

[placeholder: v1 架構與審核流程圖、webhook 驗證邏輯細節——待確認後補上]

### 2.2 痛點

共九項，依性質分四組（編號 1–9 為本文重排；各項末尾括注內部原始盤點清單的原編號，ADR 文件引用的是原編號）。

**機制缺陷**

- **1. 數據斷點**：v1 的驗證數據來自 Prometheus，存在延遲與缺數據的斷點，驗證結果不可靠。（原編號 a）
- **2. 與真實容量脫鉤**：v1 的 suite 額度與 **cluster allocatable**（各 node `status.allocatable` 的總和，即扣掉系統保留後真正能給 pod 用的容量）沒有任何關聯，資源被過度 **overcommit**（承諾出去的額度總和超過實際容量）——圈得出去，給不起。（原編號 b）
- **3. 先搶先贏、難以回收**：ns quota 是租戶申請制，只要 suite 還有額度就先搶先贏；發出去的 quota 利用率再低也佔著，真正需要的人只能不斷排隊申請擴充。（原編號 c）

**人力與流程**

- **4. 審核人力消耗**：平台維運人員忙於審核 suite 額度與 ns quota 擴充的 PR。（原編號 e）[placeholder: 每月審核量數據佐證]
- **5. 經驗無法 scale**：審核仰賴個人經驗判斷（dashboard 只是輔助），loading 集中在少數資深成員，無法分散、無法規模化。（原編號 g）
- **6. dedicated cluster 學習成本**：dedicated cluster 的 operational owner 必須向平台維運人員學習「怎麼分配 ns quota」，知識轉移成本高，資源管理不易。（原編號 h）

**工程債**

- **7. 程式碼老舊**：v1 程式碼難以維護、功能不足、難以擴充。（原編號 f）

**資訊與決策**

- **8. 容量估算無可信參照**：因為痛點 3 的囤積，quota 數字與實際使用嚴重失真——init 新 cluster 時無法從既有 quota 推估該預備多少資源，只能憑感覺。（原編號 i）
- **9. 資訊分散、缺乏預警**：suite 額度、ns 額度、實際用量三者關聯性弱，散在不同 dashboard 需人工拼湊；「快不足」沒有預防性告警，調額也沒有系統參照值，全靠租戶喊價與審核者經驗。（原編號 j）

### 2.3 Why now

直接的觸發點是**痛點 4（審核人力消耗）**：消耗已經到了必須結構性解決的程度——而痛點 3、5、9 說明了為什麼「加人」或「優化流程」都不是解：只要 ns quota 還是「人工發放的資產」，審核就永遠追著申請跑。要拆的是發放模型本身。

## 3. 目標與非目標

### 目標

1. **以 suite 為治理單位**：管理者只維護每個 suite 的總額；ns 層級的分配、回收、平衡由系統自動處理。
2. **終結 ns quota 人工審核**：審核者的審核對象收斂為「suite 總額異動」一項。
3. **配額與真實容量掛鉤**：所有 suite 的 requests 總和受 cluster allocatable 約束，limits 的 overcommit 受全域比例控制。
4. **配額數字可信**：quota 重新成為容量規劃可引用的統計。
5. **共享不踩踏**：HPA/KEDA 的擴容空間以保證底額提供硬保障。
6. **知識產品化**：每座 cluster provision 內建 v2，dedicated cluster 的 operational owner 自助管理。
7. **可擴充**：未來納管 pods、GPU 等資源只需放寬白名單，API 不改版。

### 非目標

- **不驅逐、不縮容**任何既有工作負載——超額只凍結新消耗（與原生 ResourceQuota 行為一致）。
- **不與 v1 模式並存**——租戶自行申請 ns quota 的模式明確終結，不做雙軌（見 §4.3、§9）。
- **不管控 K8s 看不到的外部資源**（NetApp 後端真實容量、license 數等）——僅預留擴充縫。
- **MVP 不含調額建議值**——列為 roadmap（§10）。
- **不干預人工建立的原生 ResourceQuota**——依 K8s 原生「最嚴者生效」語意共存（同一 ns 內若有多個 ResourceQuota，K8s 逐一檢查、任一不足即拒絕，等效於最嚴的那個生效）。
- **不做跨 cluster 的 quota 聯邦**——每座 cluster 各自獨立治理。

## 4. 提案內容

ProductSuiteResourceQuota v2 是一個 cluster-scoped 的 CRD 與 controller，把資源配額的**治理單位從 namespace 抬升到 product suite**：管理者只決定每個 suite 的總額度，suite 內各 namespace 的 quota 由系統即時計算、自動發配。

### 4.1 核心概念

**Suite 總額，一個數字。** 每個 product suite 一個 v2 CR，管理者只維護 `spec.hard`（suite 的 CPU/memory/storage 總額）。不再有人需要決定「某個 ns 該分多少」——那是系統的工作。

**ns quota 從「資產」變成「計算結果」。** v1 世界裡，ns 的 quota 是租戶申請、人工審核後「發放的資產」——發出去就佔著，利用率再低也難回收，真正需要的人只能排隊申請擴充。v2 世界裡，controller 依各 ns 的即時用量動態調整每個 ns 的 ResourceQuota：用不完的額度自動回到共享池，誰需要誰取用。「先搶先贏、佔著不用、難回收」這個結構性問題不是被緩解，而是**不再存在**——因為沒有「發放」這個動作了。

**保證底額（floor），共享不踩踏。** 共享池先到先得，那我的服務要擴容時額度被別人吃光怎麼辦？每個 ns 都有 floor：無論其他成員怎麼用，這個 ns 永遠保有至少 floor 的空間——HPA/KEDA 的擴容需求有硬保障。超過 floor 的成長才競爭共享池。

**floor 也不是人填的。** 它由 controller 從該 ns 的 workload 宣告推導：`Σ workloads (minReplicas + 滾動更新 surge) × pod requests`（[ADR-0015](../adr/0015-derived-namespace-floors.md)）。這一條把「發放制」的最後一塊也拆掉了——原本 `spec` 裡還留著一個人手填的 floor 數字，那是被推翻的舊模型在 v2 裡唯一還站著的部分。改為推導之後：

- **虛報要付真實成本**：想要更大的 floor，就得真的把 `minReplicas` 調高，那些 pod 會真的被拉起來、真的吃資源。「圈著不用」在 floor 這一層無法生根——痛點 3 不會換個地方重演。
- **縮編自動釋放**：服務縮編時 floor 隨之下降，額度自動回到共享池，不需要任何人記得回收。
- **平台有了客觀基準**：租戶申請時，推導值就是對話的起點——他宣告的規模值得多少、他要的是多少、差距在哪。原本 floor 是「對未來的主張」，在資料上不可證偽，那個審核關卡是形式上的。

推導看不見的需求（有 deadline 的批次、尚未部署的待上線容量、維護中暫時縮編的服務）走 `spec.namespaceFloors.overrides` 的 PR 例外流程。floor 逐資源獨立生效，推導會覆蓋 pod template 宣告過的每一項資源；未宣告者取該 ns 的 LimitRange 預設值——**這讓 LimitRange 從建議升格為前置條件**（§9 Phase 0）。

（suite 超額等邊界情境下 floor 的最終語意已定案採「floor 優先」，見 §8.1；floors 改為推導見 §8.4；預算閘門的公平性取捨與 `floorRatio` 的值仍待表態，見 §8.2。）

**先講清楚「擋」發生在哪裡：quota admission。** Kubernetes 在物件（如 pod）被建立的那一瞬間，由 kube-apiserver 內建的 quota admission 檢查該 ns 的 ResourceQuota：額度不足就當場拒絕建立，放行時同步把用量記進 RQ 的 `status.used`。v2 完全沿用這個原生擋點，pod 路徑上不做任何自建攔截（詳見 §4.8、§5.1）。後文說的「admission 層」都指這裡。

**總額與真實容量掛鉤。** 所有 suite 的 requests 總和不得超過 cluster allocatable × 全域比例（全域設定 `requestsFactor`，預設 1.0）；limits 本來就允許超賣，比例較寬（Σ limits ≤ allocatable × `limitsFactor`，預設 2.0）。「圈了但給不起」的過度超賣在寫入 CR 時就被 webhook 直接擋下，比例由平台全域治理，寫 CR 的人無法自行放寬。`requestsFactor` 也可設 <1.0，為未納管 ns、系統元件與例外 ns 預留 headroom（[ADR-0004](../adr/0004-global-overcommit-factors.md)）——§7、§8.1 所稱的「cluster 層餘裕」即由此留出。另注意此不變量約束的是**總量承諾**，不保證個別 pod 的可排程性：即使額度足夠，pod 仍可能因節點資源碎片化而 Pending，那是排程議題、非 quota 議題。

**資料來源改為 K8s 原生。** v1 依賴 Prometheus 數據做驗證，存在斷點；v2 的用量直接來自各 ns ResourceQuota 的 `status.used`——由 kube-apiserver 在 admission 當下同步更新，數據來源本身無斷點、無外部依賴（controller 的重算仍有毫秒級間隙，影響已量化，見 §5.4）。

### 4.2 一眼看懂

```yaml
apiVersion: quota.wys1203.dev/v1alpha1
kind: ProductSuiteResourceQuota
metadata:
  name: team-alpha-quota
spec:
  productSuite: "Team-Alpha"      # 圈住所有 suite=Team-Alpha 的 ns
  hard:
    requests.cpu: "20"            # suite 總額
    requests.memory: 64Gi
    limits.cpu: "40"
    limits.memory: 128Gi
    netapp.storageclass.storage.k8s.io/requests.storage: 500Gi
  namespaceFloors:
    mode: Derived                   # floor 由 controller 從 workload 宣告推導，
                                    # 沒有人要填數字（§4.1、ADR-0015）
    overrides:                      # 只有推導看不見的需求才列在這裡
      team-a-billing: { requests.cpu: "6" } # 月結批次，有 deadline
```

floor 的實際值讀 status，不在 spec 裡：

```yaml
status:
  floorsByNamespace:
    team-a-autoscaler:
      granted: { requests.cpu: "6" }   # 目前生效
      demand:  { requests.cpu: "10" }  # 宣告推導出的需求
      reason:  FloorBudgetLimited      # 未滿足時的原因（會告警）
```

### 4.3 對租戶：breaking change，也是體驗升級

v2 **終結租戶自行申請 ns quota 的模式**，不保留兩種模式並存：

| | v1（現況） | v2 |
|---|---|---|
| 要更多資源時 | 開 PR 申請調自己 ns 的 quota，等審核者審核 | **什麼都不用做**——suite 內有剩餘額度就自動可用 |
| suite 額度不夠時 | 同上，且審核更嚴 | 申請調 suite 總額（唯一需要人審的操作） |
| 額度的可預期性 | 申請多少佔多少，與鄰居無關 | 保底（floor）保證可用；超過保底的部分共享 |
| 保底怎麼來 | —（v1 無此概念） | 由 workload 宣告自動推導，**不需申請**；調高 `minReplicas` 就是調高保底 |
| 等待時間 | PR 審核週期 | 即時 |

**用一個平常日情境感受差異**：`team-a-autoscaler`（HPA `minReplicas` 推導出 floor `requests.cpu: 8`）流量尖峰來了，HPA 要擴容、需要再多 6 CPU 的 requests：

- **v1**：ns quota 餘裕不足 → 開 PR 申請調高自己的 quota → 等審核者審核 → merge 後才擴得上去——尖峰早就過了。
- **v2**：controller 已把共享池的剩餘額度算進 `team-a-autoscaler` 的受管 RQ hard——suite 內還有剩就**直接擴上去**，不申請、不等人。就算共享池恰好被其他成員用光，floor 也保證它至少有 8 CPU 的空間可擴（正是 §5.2 算例二的情境）。

對租戶的直接效益：不再排隊等審核、額度即時彈性、保底可預期。需要溝通的行為改變與過渡安排見 §9。

**申請 suite 總額的具體流程**（[ADR-0013](../adr/0013-suite-quota-request-flow.md)）：任何人可對 GitOps repo 中該 cluster 的 v2 CR 開 PR（template 強制附利用率、理由與需求依據），CODEOWNERS 依 per-cluster 路徑指定批准者，merge 後由 ArgoCD/Flux 同步生效。緊急擴額走加速 PR（任一 CODEOWNER approve 即 merge），不設 kubectl 後門。

### 4.4 對平台維運人員：審核工作數量級下降

審核對象從「每一個 ns quota 的每一次調整」收斂為「每一個 suite 總額的異動」。ns 層級的分配、回收、平衡全部由 controller 自動處理，不再依賴工程師的經驗判斷——經驗被編碼進發配演算法，loading 不再集中在少數資深成員身上。

審核本身也變簡單：「給不給得起」由 webhook 把關（超過 allocatable × 比例直接拒），人工只審「值不值得給」，且 PR template 強制申請者附上利用率與需求依據——舉證責任在申請者，審核有一致性基準（[ADR-0013](../adr/0013-suite-quota-request-flow.md)）。shared cluster 由平台維運人員批准；dedicated cluster 的批准權以 CODEOWNERS 隨 provision 交付給 operational owner。

[placeholder: 以審核量數據佐證——目前每月 ns quota 擴充 PR 數 vs 預期 suite 異動數]

### 4.5 對 dedicated cluster：分配知識產品化

每座 cluster provision 即內建 v2。dedicated cluster 的 operational owner 不再需要向平台團隊學習「怎麼分配 ns quota」——他們只需審核 suite 總額申請，ns 層級的一切由系統代勞。平台團隊的資源治理知識從「口傳經驗」變成「隨 cluster 交付的產品」。

### 4.6 配額數字重新可信

v1 的 quota 數字因囤積而失真——有人圈很多但實際沒用——導致 init 新 cluster 時沒有可信的容量參照，只能憑感覺預備資源。v2 讓配額重新成為可被引用的統計：

- **失真源頭消失**：ns 的 quota 貼著實際用量動態調整，「圈著不用」在結構上不存在；
- **誠實的即時數字**：suite 的 `totalUsed` 來自 admission 層的原生統計，`hard − totalUsed` 第一次成為 suite 內真實的剩餘空間，利用率 metrics 留存歷史峰值；
- **新 cluster 估算有公式**：以既有 cluster 各 suite 的「觀測峰值 + Σfloors」估算需求；而「Σ suite hard ≤ allocatable × 比例」的不變量，讓「這座 cluster 總共承諾了多少資源」成為有意義、可規劃的數字。推導式 floors 又多給一條：`Σbaseline`（各 suite 宣告的基線負載）可直接從 workload 算出，不需時序資料，且 `hard ≥ Σbaseline ÷ 0.64` 是可檢查的定價下限（[ADR-0014](../adr/0014-bootstrap-initial-quota.md)）。

### 4.7 單一事實來源與預防性告警

v1 世界裡，「suite 額度、ns 額度、實際使用率」三個數字散在不同 dashboard，要人工拼湊才能判斷一個 suite 夠不夠用——這正是審核只能靠經驗的原因之一。v2 讓三個數字第一次住在同一個物件裡：

```
kubectl get psrq team-alpha-quota -o yaml
  spec.hard               ← suite 額度
  status.totalUsed        ← 實際用量（admission 層原生統計）
  status.usedByNamespace  ← 逐 ns 分布
```

一個 CR 就是完整答案。搭配內建的利用率 metric（`used/hard`）與告警門檻（建議 >0.8），「快不足」在撞牆前主動通知，而非事後救火。

進階一步：基於用量趨勢自動**估算建議調額值**，讓審核 suite 申請的人有系統參照基準、而非仰賴租戶喊價——此項規劃為 MVP 後的 roadmap（見 §10），實作為 metrics 之上的獨立分析層，不會把外部依賴帶回 enforcement 路徑。

### 4.8 不變的東西

v2 的實際阻擋不是自建機制：底層仍是**原生 ResourceQuota + kube-apiserver 內建 quota admission**。v2 controller 只負責計算與寫入各 ns RQ 的 `hard` 值，pod 建立路徑上沒有任何自建 webhook——controller 即使故障，各 ns 的 RQ 依然存在並持續生效，系統退化為靜態 quota 而非失去保護（退化期間的暴露上界見 §7 風險 3）。阻擋語意 100% K8s 原生。

### 4.9 邊界與擴充性

- **純 opt-in**：沒有 `suite` label 的 ns 完全不受影響——對未納管的部分導入零影響（納管的 ns 有 §7 所列風險需管理）；特殊 ns 可列入例外清單（`excludedNamespaces`）完全豁免——不建受管 RQ、用量也不計入 suite 總量（「計入但不受限」會默默榨乾其他成員的共享池，故採完全排除，[ADR-0010](../adr/0010-excluded-namespaces.md)）。
- **擴充性**：未來要納管 pod 數量、GPU 等資源，只需放寬驗證白名單——API 與架構不動（詳見 §5）。

### 4.10 痛點對照

| 痛點（§2.2） | v2 的解法 | 依據 |
|------|-----------|------|
| 1. Prometheus 數據斷點 | 用量改讀 K8s 原生 RQ status，同步無斷點 | §4.1 |
| 2. 與 allocatable 脫鉤、過度 overcommit | 總額受 allocatable × 全域比例約束 | §4.1、§5 |
| 3. 先搶先贏、佔著難回收 | ns quota 改為動態計算結果，額度自動回流共享池；**保底也由 workload 宣告推導**，囤積無法在 floor 層重演（虛報要付真實成本、縮編自動釋放） | §4.1、[ADR-0015](../adr/0015-derived-namespace-floors.md) |
| 4. 審核 ns quota PR 的人力消耗 | ns 層級審核不復存在，只審 suite 總額 | §4.4 |
| 5. 經驗審核無法 scale | 分配邏輯編碼進演算法，不依賴個人經驗 | §4.4 |
| 6. dedicated cluster 學習成本 | provision 內建 + 只審 suite 申請 | §4.5 |
| 7. 程式碼舊、難維護擴充 | Go + kubebuilder 重寫 | §6 |
| 8. 新 cluster 容量估算無可信參照 | 囤積消失 + 誠實統計，quota 重新可被引用 | §4.6 |
| 9. 額度/用量/容量資訊分散、缺預防性告警與調額參照 | 單一 CR 事實來源 + 內建利用率告警；調額建議值列 roadmap | §4.7、§10 |

## 5. 架構設計

完整設計見[設計文件](../design.md)（含 CRD 完整 schema、reconcile 流程、webhook 驗證、可觀測性），本節摘述關鍵機制與 v1 對照。

### 5.1 架構總覽

採「**controller 動態發配原生 ResourceQuota**」架構：controller 在每個成員 ns 維護一個受管 ResourceQuota、依即時用量動態調整其 `hard`；實際阻擋由 kube-apiserver 內建的 quota admission 執行。**pod 建立路徑上沒有任何自建元件**，唯一的 webhook 只攔 v2 CR 本身的 CREATE/UPDATE（低頻管理操作），驗證五項：`spec.productSuite` 全 cluster 唯一、`hard` key 白名單、floors 約束（key ⊆ hard、總和上限）、全域容量不變量、`excludedNamespaces` 名稱合法性。

Controller 的觸發迴圈：**受管 RQ 的 `status.used` 變更 → 重算該 suite 全體成員的 hard → 寫回**，這是動態發配的主迴圈；此外 Namespace 的 suite label 變更觸發成員增減，Node 增減觸發全域容量不變量重評（打破時標 `ClusterOvercommitted` condition，見 §7 風險 10）。受管 RQ 以固定名稱 `psrq` 與 label `quota.wys1203.dev/managed-by` 標識，controller 只增刪改帶此 label 的 RQ——§3 非目標「不干預人工 RQ」的承諾正是建立在這個標識上，同 ns 內的人工 RQ 依「最嚴者生效」語意共存。

```mermaid
flowchart TB
    CR["v2 CR (cluster-scoped)<br/>spec.productSuite: Team-Alpha"]
    WH["Validating Webhook<br/>只攔 v2 CR 的 CREATE/UPDATE"]
    C["Controller<br/>watch: CR / Namespace / 受管 RQ / Node"]
    RQ1["team-a-autoscaler<br/>受管 RQ（hard 動態調整）"]
    RQ2["team-a-reloader<br/>受管 RQ（hard 動態調整）"]
    API["kube-apiserver 內建 quota admission<br/>（實際阻擋點）"]

    WH -.驗證.-> CR
    CR --> C
    C -->|create/update hard| RQ1
    C -->|create/update hard| RQ2
    RQ1 -. "status.used 變更（主迴圈觸發）" .-> C
    RQ1 --> API
    RQ2 --> API
```

### 5.2 動態發配公式

逐資源計算。符號：i 為成員 ns；used(i) 即該 ns 受管 RQ 的 `status.used`；floor(i) 為該 ns **目前已授予**的保證底額——由 controller 從 workload 宣告推導、經壓力閘門與預算閘門後得出（§4.1、[ADR-0015](../adr/0015-derived-namespace-floors.md)），沒有持續副本的 ns 得 0；Σ floors 只計當下已納管的成員（`overrides` 列名但尚未貼 label 的 ns 不預留池空間）：

```
共享池        = suite 總額 − Σ floors
池內已用(i)   = max(used(i) − floor(i), 0)       # 超出自己 floor 的部分才算用到池子
池剩餘        = max(共享池 − Σ 池內已用, 0)
受管RQ hard(i) = max(used(i), floor(i)) + 池剩餘   # 「已用量或地板取大者」＋「池子還剩的」
```

**算例**（以 requests.cpu 為例）：suite hard = 20，成員 A（floor 8）、B（floor 2）。Σfloors = 10，共享池 = 20 − 10 = 10。當下 used(A) = 6、used(B) = 3：

- 池內已用：A = max(6−8, 0) = 0（還在自己 floor 內，不算用池子）；B = max(3−2, 0) = 1
- 池剩餘 = max(10 − 1, 0) = 9
- hard(A) = max(6, 8) + 9 = 17；hard(B) = max(3, 2) + 9 = 12

**算例二（接續）——B 把池子吃光時會發生什麼**：B 持續成長到 used(B) = 12：

- 池內已用：A = 0；B = max(12−2, 0) = 10 → 池剩餘 = max(10 − 10, 0) = 0
- hard(B) = max(12, 2) + 0 = 12 = used(B)——B 被**凍結**：既有 pod 照跑，但再要新資源會被 quota admission 拒絕
- hard(A) = max(6, 8) + 0 = 8——池子沒了，A 仍保有長到自己 floor（8）的空間，HPA 擴容不受 B 影響

三個性質（算例二逐一驗證）：每個 ns 任何時刻都能長到自己的 floor（HPA 保障，如 A）；超過 floor 的成長競爭共享池、先到先得（如 B）；池耗盡時 hard 自然收斂到 used，凍結由公式自帶、無需額外機制（如 B 的 hard = used）。

注意算例中 Σhard = 17 + 12 = 29 > suite hard 20——這是刻意設計：**每個成員各自看到完整的池剩餘**，才有「誰需要誰取用」的共享彈性。代價是 A、B 的 hard 各自都含了同一份「池剩餘 9」：若兩者恰好在 controller 重算完成前同時把池子吃掉，這 9 就被重複兌現。推廣到 N 個成員 ns（N = 該 suite 的成員 ns 數），池剩餘最壞被重複兌現 N−1 次——這正是 §5.4 誤差上界 `(N−1) × 池剩餘` 的由來，共享彈性與重算誤差是同一件事的兩面。

### 5.3 v1 vs v2

| | v1（現況） | v2（提案） |
|---|---|---|
| 用量數據來源 | Prometheus（非同步、有斷點） | RQ `status.used`（admission 同步更新，無外部依賴） |
| 阻擋執行點 | 自建 admission webhook | kube-apiserver 原生 quota admission |
| ns quota 決定者 | 租戶申請 + 人工審核 | controller 依公式即時計算 |
| 與 allocatable 關聯 | 無 | webhook 驗證 Σ ≤ allocatable × 全域比例 |
| 自建元件故障時 | [placeholder: v1 webhook 故障行為待確認] | 退化為靜態 RQ，**保護仍在**，僅 hard 停止更新 |
| HPA 擴容保障 | 各 ns 額度獨佔（但取得靠申請） | 保證底額 + 共享池 |
| 實作 | Python（自建框架） | Go + kubebuilder（社群標準工具鏈） |

### 5.4 負載與誤差

動態發配存在寫入放大與重算間隙，皆已量化分析（[完整分析](../analysis/recompute-load-and-error.md)）：

- **負載**：三道機制壓低寫入量——同一 suite 短時間內的多次事件由 workqueue 合併成一次重算；重算後各 ns 的 hard 若與現值相同就不發 API 寫入（no-op 跳過）；hard 變動小於設定粒度時也不寫（量化更新）。結果是用量穩定時完全不產生寫入（穩態寫入為零），整體寫入量與 K8s 原生 resourcequota controller 同數量級。
- **誤差**：重算間隙的超額上界為 `(N−1) × 池剩餘`，具自限性質——suite 越接近上限、上界越小，凍結後為零。配合自適應同步（利用率低時放鬆、池剩餘低時收緊），現實誤差多半為 0。

## 6. 為什麼重寫、為什麼不用現成方案

### 6.1 為什麼重寫，而不是修 v1

預期這是最會被挑戰的決策，論證分三層：

**架構層：v1 的問題是前提，不是 bug。** Prometheus 依賴（痛點 1）、與 allocatable 脫鉤（痛點 2）、「租戶申請＋人工審核」的發放模型（痛點 3/4/5）——這些不是可以修補的缺陷，而是 v1 的架構前提。v2 的 enforcement 模型（controller 動態發配原生 RQ）與 v1（webhook 審核申請）**沒有可共用的路徑**：資料來源不同、執行點不同、ns quota 的產生方式不同。「大改 v1」實質上就是在舊代碼庫裡寫一個新系統，承擔兩邊的複雜度。

**工程層：** v1 為 Python 自建框架，老舊難維護（痛點 7）。CRD + controller + webhook 這個組合在 Go 生態有業界標準工具鏈（kubebuilder / controller-runtime / envtest），scaffold、憑證管理、測試框架都是現成的；同時這是 AI 輔助開發最成熟的路徑之一——本提案的開發模式（1 人 + AI）在這條路上效率最高。

**風險層：重寫的傳統風險已被遷移策略中和。** v1 完全不動，v2 平行部署先跑 dry-run，逐 suite 漸進切換，任何時點可回退（§9）。這不是 big-bang 重寫。

### 6.2 為什麼不用現成方案

| 方案 | 不採用的原因 |
|------|------------|
| **Capsule** | 完整的多租戶框架，引入整套 Tenant 抽象與其 label/權限模型——我們只需要 quota 這一塊，且其模型與既有 `suite` label 慣例不合。不過其「tenant 層級動態 quota」的核心機制已在社群驗證多年，**v2 的發配架構正是借鑑此模式**——我們不採用它的框架，但站在它驗證過的機制上。 |
| **Kueue** | 面向 batch job 的排隊與配額模型，與「常駐服務的 namespace 配額治理」場景不合。 |
| **自建（本提案）** | 需求語意高度客製（`suite` 慣例、保證底額、excludedNamespaces、與既有 provision 流程整合）；自主掌控 source code，輕量、無框架綁定；核心機制借鑑已驗證模式，非從零發明。 |

## 7. 權衡與風險

v2 的效益已見 §4；本節誠實列出代價與風險，及對應緩解。

| # | 風險 | 影響 | 緩解 |
|---|------|------|------|
| 1 | **重算間隙的小幅超額**：多 ns 同時消耗時可能短暫超過 suite 總額 | 上界 `(N−1)×池剩餘`，具自限性質（越接近上限越小）；現實多半為 0。注意已發生的超額是**持久的**（已 admit 的 pod 跑到自行終止為止），凍結只擋增量 | 自適應同步；metric 可觀測（[分析](../analysis/recompute-load-and-error.md)） |
| 2 | **退化情境下 floor 溢出**：「退化情境」指用量非經 quota admission 累積而來的狀態——帶載加入（已有運行中負載的 ns 貼 label 加入 suite）、調降 quota 等管理操作，可使總量超過 hard | 最保守上界 Σfloors，實際為「已承諾但未兌現的 floor 缺口」——推導式 floors 讓 floor 貼著實際運行規模，缺口收斂到滾動更新的 surge 量級。進入 Exceeded 的權限仍全在管理者，溢出的**量**則由壓力閘門封住（[ADR-0011 權限邊界分析](../adr/0011-floor-vs-freeze-under-exceeded.md)，2026-08-24 重寫） | §8.1 已定案採 floor 優先（ADR-0011 Accepted）；壓力閘門為必要配套；cluster 層餘裕 ≥ Σfloors |
| ~~2b~~ | ~~**Σfloors 動態超編**：新 ns 貼 label 加入自動套用 default floor~~ | **已消滅**（2026-08-24）：`default` 欄位隨 [ADR-0015](../adr/0015-derived-namespace-floors.md) 刪除，空的 ns 貼 label 推導得 floor=0，不影響任何人 | Σfloors 的上限改由 controller runtime 的預算閘門恆常把關（`Σfloors ≤ hard × floorRatio`），涵蓋「加入」與「既有成員擴編」兩種路徑 |
| 2c | **推導層的新依賴面**：controller 需 watch Deployment / StatefulSet / HPA / ScaledObject / LimitRange 才算得出 floor | watch 面與 RBAC 擴張、cluster-wide cache 有記憶體成本；KEDA CRD 不存在時若貿然建 informer 會 CrashLoopBackOff；成員 ns 缺 LimitRange 時推導不出 floor | CRD 存在性偵測 + `--enable-keda` flag，降級走 uncached list 並**發 event + 告警不得靜默**；LimitRange 列為 Phase 0 硬性前置（§9）；`FloorDerivationDegraded` 告警（[observability.md](../observability.md)） |
| 3 | **controller 故障** | 各 ns hard 凍在最後狀態，停止動態調整。暴露上限是**凍結時刻的 Σhard**（每個成員的 hard 各含一份池剩餘，§5.2）——與風險 1 同形式，但故障期間不再隨重算收斂 | 退化為靜態 RQ，**阻擋保護仍在**；controller 存活與 reconcile 延遲納入告警（[observability.md](../observability.md)） |
| 4 | **pod 未宣告 requests 會被拒**（原生 RQ 語意） | 租戶初期困惑 | 成員 ns 配置 LimitRange 預設值；遷移前置檢查（§9） |
| 5 | **label RBAC 是實質安全邊界**：不貼 label 的 ns 不受任何限制 | 若 ns metadata 權限下放，quota 可被繞過 | 部署前確認 ns label 修改權收斂於平台（此風險 v1 同樣存在） |
| 6 | **受管 RQ 的 hard 持續浮動** | 運維直接看 ns RQ 會困惑 | 教育：以 v2 CR 的 status 與 dashboard（[observability.md](../observability.md)）為判讀來源，不直接解讀 ns RQ |
| 7 | **對租戶的 breaking change** | 流程改變需要適應 | §9 溝通計畫與漸進切換 |
| 8 | **webhook fail-closed**（僅 v2 CR 操作）：webhook 無法回應時，一律拒絕該次請求而非放行（相對於 fail-open）。這是刻意的設計選擇——寧可暫停低頻管理操作，也不允許未驗證的 CR 寫入 | webhook 故障時 suite 管理操作暫停 | 影響面僅低頻管理操作，工作負載完全不受影響 |
| 9 | **單人 + AI 開發的 bus factor** | 維護知識集中於一人 | 完整設計文件庫與 15 篇 ADR 作為知識底座（本提案附錄）；kubebuilder 標準工具鏈降低接手成本；長期維護 ownership 安排列入評審討論 |
| 10 | **cluster allocatable 縮水**：node 故障/移除後，既有 Σ suite hard 可能回溯性打破全域不變量（webhook 只在 CR 異動時驗證） | cluster 處於已知超賣狀態，靠告警而非機制收斂 | 不回溯拒絕既有 CR；標 `ClusterOvercommitted` condition 並告警，由管理者調整 suite 總額或補容量（[ADR-0004](../adr/0004-global-overcommit-factors.md)） |

## 8. 徵求決策

§8.1 與 §8.4 已由提案人定案（ADR-0011、ADR-0015 皆 Accepted），列於此供 review 時挑戰；§8.2 只剩兩個小項、§8.3 範圍已縮減，請團隊表態。

### 8.1 floor 優先 vs 凍結優先（已定案：A）

**問題**：當退化情境（帶載加入、調降 quota）使 suite 用量超過總額（Exceeded）時，保證底額（floor）還算不算數？具體例子：suite hard = 20、已用 12，一個已在跑 15 CPU 工作負載的 ns 貼上 label 加入——suite 用量瞬間變成 27、超過總額，而這不經過任何 admission，quota 擋不住存量。此時其他成員的 floor 是否仍應兌現？完整情境推演見 [ADR-0011](../adr/0011-floor-vs-freeze-under-exceeded.md)，另有兩種語意的互動模擬器（`prototype/adr-0011-floor-vs-freeze` 分支，單一 HTML 檔）可重演全部情境。摘要：

| | **選項 A：Floor 優先**（已定案） | **選項 B：凍結優先** |
|---|---|---|
| 語意 | floor 無條件成立，總量最壞可到 `hard + Σfloors` | Exceeded 時 floor 失效，全 suite 凍結新消耗 |
| HPA 保底 | 永遠有效 | 恰在最擁擠時消失 |
| scale-from-zero | 安全 | 縮到 0 的服務可能鎖死（hard=0），需人工救援 |
| 配額絕對性 | 退化情境下非絕對（有明確上界） | 守住不再惡化 |
| 跨 suite 外溢 | cluster 極滿時可能傷及鄰居 suite | 無 |
| 實作 | 公式單一 | 需模式切換 + 抖動處理 |

表格中三個壓縮詞的展開：

- **scale-from-zero 鎖死**：KEDA 把服務縮到 0 副本後 used = 0。若此時 floor 失效（選項 B），§5.2 公式算出 hard = 0，該 ns 連一個 pod 都建不了——服務再也擴不回來，只能人工救援。
- **跨 suite 外溢**：選項 A 允許總量暫時超過 hard，多出來的 pod 消耗的是 cluster 實體容量——cluster 很滿時，鄰居 suite 帳面還有 quota，pod 卻可能因節點無資源而排不上。
- **配額絕對性**：`spec.hard` 是否為任何情況都不會被突破的硬上限。

**推薦 A 的理由**：(0) 環境前提——現況為單一 suite 起步、cluster 仍有餘裕，外溢風險當下沒有實際受害者；(1) 觸發路徑全是管理操作，可控可告警，租戶無法利用；(2) 超額有上界，floors 設保守即可壓低；(3) 我們的 suite 內就有 KEDA，scale-from-zero 是常態，選項 B 的鎖死風險在此環境比外溢風險重。

**若未來演變為多 suite 分光整座 cluster 的格局**（即前提 (0) 不再成立），屆時應重新評估改採 B，或維持 A 但強制 cluster 層餘裕（allocatable × 比例 − Σ suite hard）≥ 最大 suite 的 Σfloors。（若 §8.2 預算制通過，A 的最壞暴露收斂為 `hard × (1 + floorRatio)`，此顧慮進一步縮小。）

> **已定案（2026-08-12）**：採 **A（Floor 優先）**，[ADR-0011](../adr/0011-floor-vs-freeze-under-exceeded.md) 已更新為 Accepted，design.md §6/§7/§9 已同步。review 時仍歡迎挑戰——若有異議，請以具體情境對照 ADR-0011 的決策矩陣（或直接用模擬器重演）提出。

### 8.2 floor 預算閘門（範圍已縮減）

**問題**：floors 總額需要一道硬上限，否則 floors 會啃光共享池。原本的提問是「動態成員資格造成 Σfloors 超編怎麼辦」；`default` 欄位隨 §8.4 刪除後，那個具體缺口消失，但**閘門本身反而更必要**——推導式之下 floor 隨每個 ns 的宣告連續變動，超編壓力從「新成員加入」一個時點，擴散成「任何成員任何時刻擴編」。機制因此已隨 ADR-0015 定案為必要配套：

```
預算餘額 = hard × floorRatio − Σ(已授予的 floors)     # floorRatio 全域 flag，預設 0.8

任一 ns 的推導需求上升：授予 = min(demand, 已授予 + 預算餘額)   # 部分授予，不做全有全無
預算耗盡：未滿足的部分退回共享池競爭 ＋ FloorBudgetExhausted / FloorDemandUnmet 告警
```

核心原則：**已授予的 floor 只隨該 ns 自己的宣告變動**——他人的任何動作都不會使它縮水（自己縮編而下降是正確行為，不是縮水）。「等比降級」（Σfloors 超過預算時把全體 floor 按比例下調）已被否決：既有保障無聲縮水，尖峰時 HPA 擴不上去有系統雪崩風險。預算釋出時先到先服務，依需求首次出現時間排序，記錄於 status；未滿足的需求在預算釋出時**自動補齊**，不需重新申請。完整脈絡見 [ADR-0012](../adr/0012-floor-grant-budget.md)。

**`floorRatio` 的語意也變了**：原本是「防囤積的上限」（預設 0.5）；囤積既已由推導規則自限，它的角色轉為**保證共享池至少占 `1 − floorRatio`**，確保 burst 與成長永遠有空間。預設值隨之放寬為 0.8——代入 `floor ≈ baseline × (1+surge)`、`surge = 25%`，得 `Σbaseline ≤ hard × 0.64`；若仍用 0.5，基線只能占 hard 的 40%，對真實 suite 過緊。

> **請表態**（只剩兩項）：(1) 先到先服務的公平性是否可接受（替代方案為「缺口最大者優先」）；(2) `floorRatio` 預設 0.8 是否合理——實際值待 [Issue #3](https://github.com/wys1203/productsuite-resource-quota/issues/3) 以真實叢集的 `Σbaseline / hard` 校準。

### 8.3 初始配額的推導來源（bootstrap）

**問題**：既有部署環境的成員 ns 幾乎都已有 quota，首版 suite CR 的 hard 從哪裡來？核心張力——「遷移日零行為變化」要求繼承現有帳面數字，但現有數字是已知失真的（囤積），繼承等於合法化囤積、共享彈性開局關閉，與 v2 初心衝突。完整分析見 [ADR-0014](../adr/0014-bootstrap-initial-quota.md)。

**範圍已縮減為「只決定 `hard`」**：floors 隨 §8.4 改為推導，CR 建立當下 controller 就算得出來，沒有初值要填。且無論選哪一案，算出的 `hard` 都必須通過一條硬性後置檢查——`hard ≥ Σbaseline ÷ 0.64`（由 `Σfloors ≤ hard × floorRatio` 與 `floor ≈ baseline × (1+surge)` 推得），否則預算閘門從第一天就在擋人。`Σbaseline` 可直接從 workload 宣告算出，不需時序資料。

| | A. 繼承 Σ 現有 hard | B. 從實際用量初始化 | C. 逐 suite 人工議定 |
|---|---|---|---|
| 遷移日行為 | 與 v1 完全等價、阻力最小 | 帳面額度回收（真實需求由 floor 保障） | 視個案 |
| 初心（數字可信、共享彈性） | **開局即破功** | 第一天就成立 | 不確定、無法規模化 |
| 提案人立場 | 已否決 | **傾向** | 備援 |

> **請表態**：A / B / C / 混合（如 B 為預設、爭議 suite 走 C）；若 B，峰值窗口與安全係數的定法一併討論（下限已由 `hard ≥ Σbaseline ÷ 0.64` 給出，待討論的是要在下限之上留多少）。

### 8.4 floors 改為從 workload 宣告推導（已定案）

**問題**：`spec.namespaceFloors` 一直是人手填的數字——它是「發放制」在 v2 裡唯一還站著的部分。三個結構性問題由此而來：平台無法判斷 floor 主張（floor 是對未來的主張，資料上不可證偽，審核關卡形同虛設）；floor 是一張免費的選擇權（寫 `floor: 20` 就拿到受保護額度，不必真跑任何 pod——痛點 3 在 floor 層原封不動重演）；`default` × 動態成員資格造成 Σfloors 可動態超編。

**決策**（[ADR-0015](../adr/0015-derived-namespace-floors.md)，2026-08-24 Accepted）：`spec.namespaceFloors.default` 刪除，floor 改由 controller 從 workload 宣告連續推導——

```
baseline(workload) = HPA / ScaledObject 的 minReplicas；無 autoscaler 則取 Deployment.replicas
floor(ns)          = Σ workloads: (baseline + ceil(baseline × maxSurge)) × pod requests
```

上調受兩道閘門節制（壓力閘門：池剩餘 > 0 且非 Exceeded；預算閘門：§8.2），向下調整隨時生效。推導基準採**宣告量不採觀測量**——觀測量需要時序資料庫，會把 Prometheus 帶回 enforcement 路徑（痛點 1）。`overrides` 保留為人工例外出口。

**為什麼這樣做**：虛報要付真實成本（要抬 floor 就得真的把副本拉起來），過度宣告因此自限；溢出的意義從治理爭議變成容量事實（Σfloors 超編＝此 suite 的基線負載已超過總額，是明確的擴額信號）；平台終於有客觀基準與租戶對話。

**代價**：watch 面與 RBAC 擴張（§7 風險 2c）；`spec.hard` 定價受硬性約束（§8.3）；宣告值低估真實需求的 workload 保障變少，需走 `overrides`。

> **已定案（2026-08-24）**：採推導式，ADR-0015 為 Accepted。此決策連帶重寫了 ADR-0011 的權限邊界論證（原論證「floor 由管理者設定、租戶改不了」不再成立，改由壓力閘門承擔），review 時最值得挑戰的就是這一段。

## 9. 遷移計畫

原則：**v1 不動、v2 平行、逐 suite 切換；Phase 1–2 任何時點可回退**（Phase 3 v1 退役後即為單向）。

### Phase 0：前置盤點

- 成員 ns 的 **LimitRange 盤點（硬性前置）**：受管 RQ 生效後，未宣告 requests 的 pod 會被拒（§7-4）；且 LimitRange 同時是 floor 推導層的輸入——缺它又未宣告 requests 的 workload 推導不出 floor（得 0），該 ns 的保底會**靜默消失**。這不再只是租戶困惑的問題，需先確保各成員 ns 都有 LimitRange 預設值。
- **suite `hard` 初值**：bootstrap 策略為 §8.3 / [ADR-0014](../adr/0014-bootstrap-initial-quota.md) 待團隊討論的決策。floors 不需要初值（由 controller 推導，§8.4）。定案後的 `hard` 須通過 `hard ≥ Σbaseline ÷ 0.64` 的檢查。[placeholder: 逐 suite Σbaseline 實測]
- **`floorRatio` 校準**：以真實叢集的 `Σbaseline / hard` 反推，檢驗預設 0.8 是否足夠（[Issue #3](https://github.com/wys1203/productsuite-resource-quota/issues/3)）。同一批資料可順帶驗證推導規則產出的 floor 分布是否合理。
- **deadline-critical 的 CronJob 盤點**：批次工作沒有持續副本數，推導得 floor = 0（serving 受保護、batch 可延後是刻意保留的優先序）。但批次的失敗最不可見——CronJob 錯過排程悄無聲息，因此不依賴事後發現：預先識別有 deadline 者並建立 `overrides`（sizing 為 `parallelism × pod requests`，無 surge 項）。[placeholder: CronJob 清單]
- **label 現況盤點**：確認 `suite` label 覆蓋率與正確性。[placeholder: 現況數據]

### Phase 1：Dry-run（只算不擋）

v2 以 **report-only 模式**部署：controller 完整計算但不寫入受管 RQ，輸出「若生效，各 ns 的 hard 會是多少、哪些 admission 會被擋」的報告與 metrics。

- **數據來源與生效後一致**：report-only 模式下沒有受管 RQ 可讀，用量計算沿用原生 RQ `status.used` 的定義——compute 資源加總成員 ns 內非終態 pod（phase 非 Succeeded/Failed）的 requests，storage 加總 ns 內 PVC 的 `requests.storage`。dry-run 驗證的即是與生效後相同的數據語意，非另一條 pipeline。
- **「誤擋」的操作型定義（回放比對）**：dry-run 期間記錄每一次實際發生的 pod admission（時間、ns、requests），事後離線以 v2 公式重算「當下那一刻該 ns 的 hard 會是多少」，得出 v2 的模擬判定，與實際結果比對：

  | 實際結果 | v2 模擬判定 | 歸類與處置 |
  |---|---|---|
  | 放行 | 放行 | 一致，無需處理 |
  | 放行 | 擋 | 逐案歸類：可用 v2 設計語意解釋者（如共享池耗盡而凍結）記為**語意差異**，列入租戶溝通揭露；無法解釋者記為**誤擋**（＝實作 bug），修復後重跑 |
  | 被擋 | （任一） | 不在「誤擋」定義內——v2 相對現況至多放得更寬，對租戶無害 |

  比對刻意**不以 v1 的審核判斷為 ground truth（正確答案基準）**——v1 判斷的不可靠正是本提案的前提（痛點 1）。
- **驗收**：連續 [placeholder: X 週] 覆蓋所有 suite，誤擋案例為零、語意差異案例全數歸類並揭露。
- 此階段同步進行**租戶溝通**：公告 breaking change（不再申請 ns quota）、行為對照表（§4.3）、語意差異案例、FAQ。

### Phase 2：逐 suite 切換

選定 pilot suite（建議由平台自有的 suite 開始）。「接管」的明確定義（依序執行）：

1. **清理舊租戶 RQ**：遷移工具（一次性 job，**非 controller 行為**——controller 依設計永不刪除人工建立的 RQ）備份並移除該 suite 成員 ns 中 v1 時代租戶申請的 ResourceQuota。此步驟不可省略：依 K8s「最嚴者生效」語意，殘留的舊小額 RQ 會繼續卡住租戶，v2 的共享彈性形同失效。備份保留供回退。
2. **v2 生效**：controller 對該 suite 開始寫入受管 RQ。
3. **v1 停用**：v1 對該 suite 停用驗證。[placeholder: v1 停用機制待確認 v1 細節後補上]

- 驗收：pilot 運行 [placeholder: X 週] 無事故後，分批擴大到其餘 suite。

### Phase 3：全面切換與 v1 退役

所有 suite 切換完成、穩定運行 [placeholder: X 週] 後，v1 下線、代碼庫封存。

### 回退方案

- Phase 1–2 期間：刪除 v2 CR 即可——每個受管 RQ 建立時都帶有指向該 CR 的 `ownerReference`，CR 一被刪除，Kubernetes 內建的 garbage collector 會自動連帶刪除所有受管 RQ（cascading delete，不需要 controller 參與、controller 掛了也照樣生效）；v1 尚未退役、隨時恢復原流程。
- 已執行「接管」步驟 1 的 suite：回退時由遷移工具自備份還原舊租戶 RQ。
- 回退不影響工作負載：受管 RQ 移除後 ns 回到原有 quota 狀態，不會凍結或驅逐任何東西。

## 10. 開發計畫與成本

### 開發模式

1 位工程師 + AI 協作（本提案與其背後的完整設計文件、15 篇 ADR 即以此模式產出）。以里程碑與驗收條件管理進度，不以人天估算。

### 里程碑

| 里程碑 | 內容 | 驗收條件 |
|--------|------|----------|
| M1 | kubebuilder 專案骨架、CRD、基本 reconcile（建立/清除受管 RQ） | envtest：CR 建立後成員 ns 出現受管 RQ、CR 刪除後 GC 清除 |
| M2 | 動態發配公式、**floor 推導層**（推導規則＋壓力/預算兩道閘門＋部分授予）、webhook 驗證（§5.1 所列五項） | 單元測試覆蓋公式全邊界（池耗盡、used>hard、成員增減）與推導層全邊界（三種 baseline 來源、scale-to-zero +1、Job 得 0、LimitRange 回落、閘門與授予順序）；KEDA CRD 不存在時不 crash；envtest 全綠 |
| M3 | 可觀測性（status/conditions/metrics/events）、**report-only 模式**、e2e | kind e2e：凍結與 floor 場景實測；dry-run 報告正確產出 |
| M4 | 遷移工具與 pilot 切換支援 | pilot suite 完成 Phase 2 驗收 |

[placeholder: 各里程碑時程估計]

### 維運成本

單一輕量 controller + 一個低頻 webhook；監控整合現有 Prometheus/Grafana；負載與原生 resourcequota controller 同數量級（§5.4）。

### Roadmap（MVP 之後）

- **調額建議值**：基於趨勢的建議調額量——metrics 之上的獨立分析層（可依賴 Prometheus，因不在 enforcement 路徑上），advisory 定位，供 suite 申請審核參照（§4.7）。
- **擴充資源類型**：pods 數量、GPU 等 extended resources——僅需放寬白名單。

## 11. 附錄

本提案背後有完整的設計文件庫（15 項決策經逐一訪談確立，其中 2 項——ADR-0012、ADR-0014——為 Proposed 狀態、即 §8 徵求團隊表態的開放決策；ADR-0012 的機制部分已隨 ADR-0015 定案，只剩公平性取捨與 `floorRatio` 的值待表態）：

- [設計文件](../design.md)——CRD 完整 schema、reconcile 流程、webhook 驗證、可觀測性、運維注意事項、測試策略
- [ADR 0001–0010](../adr/)——逐決策記錄（Accepted）
- [ADR-0011](../adr/0011-floor-vs-freeze-under-exceeded.md)——floor vs 凍結的完整情境推演（**Accepted：floor 優先**，即 §8.1 之定案）
- [ADR-0012](../adr/0012-floor-grant-budget.md)——floor 授予預算制（Proposed，即 §8.2 之決策）
- [ADR-0013](../adr/0013-suite-quota-request-flow.md)——suite 總額申請流程（GitOps PR + CODEOWNERS）
- [ADR-0014](../adr/0014-bootstrap-initial-quota.md)——初始配額的推導來源（Proposed，即 §8.3 之決策；範圍已縮減為只決定 `hard`）
- [ADR-0015](../adr/0015-derived-namespace-floors.md)——floors 改為從 workload 宣告推導（**Accepted**，即 §8.4 之定案；連帶重寫 ADR-0011 的權限邊界論證）
- [重算負載與誤差分析](../analysis/recompute-load-and-error.md)——§5.4 的量化依據
- [可觀測性設計](../observability.md)——四層指標分類、14 條告警規則與 runbook 對應、event 雙發規則、SLO、dashboard 佈局（§10 M3 的實作依據）
- [Glossary](../glossary.md)——領域詞彙表（Product Suite、受管 RQ、共享池、保證底額、推導層、壓力/預算閘門、凍結…）
