# ADR-0011：Exceeded 狀態下 floor 保證與全面凍結的取捨

- 狀態：**Accepted**（2026-08-12 定案採 **Floor 優先**；2026-08-05 提出；2026-08-24 依 [ADR-0015](0015-derived-namespace-floors.md) 重寫「權限邊界分析」一節；2026-08-25 依實作 T2 的逐案驗算更正三處數字敘述，**決策不變**）
- 相關：ADR-0005（凍結不驅逐）、ADR-0009（namespaceFloors）、ADR-0012（floor 授予預算制）、ADR-0015（floors 改為推導）
- 決策輔助：兩種語意的平行世界模擬器（單一 HTML，可互動重演本文全部情境）保存於 `prototype/adr-0011-floor-vs-freeze` 分支

## Context：設計審查發現的矛盾

design.md 同時宣告了兩條在特定情境下無法同時成立的性質：

- §6（保證底額）：「**任何時刻** `hard(i) ≥ floor(i)`，即使共享池耗盡，每個 ns 仍能長到自己的 floor」
- §7/§9（超額行為）：「totalUsed ≥ hard（Exceeded）時，**全 suite 凍結新消耗**」

反例：`hard=20`，floors autoscaler=8、reloader=4。autoscaler 帶著 used=18 加入 suite，reloader used=0。套發配公式：池剩餘=0，`hard(autoscaler)=18`，但 `hard(reloader)=0+4+0=4`——reloader 仍能長 4，suite 總量可到 22 > 20。「floor 永遠保證」成立時，「超額即全面凍結」就不成立。

> **矛盾發生在哪一步**（2026-08-25 補述）：autoscaler 剛加入的當下 `totalUsed=18 < 20`，**尚未** Exceeded。reloader 長到第 2 個單位時 `totalUsed=20 ≥ 20` 進入 Exceeded，而它此刻仍在自己的 floor（4）之內、`hard(reloader)=4` 仍放行第 3、4 個單位——兩條性質正是在這一步同時被要求、卻無法同時成立。下文各情境沿用這組數字時，請以「潛在總量」而非「加入當下的 totalUsed」判讀 Exceeded。

### 矛盾的觸發邊界

**正常路徑不會觸發**：suite 從空的開始、負載逐步長出來時，每個 ns 的消耗都被當下的 `hard(i)` 擋住，`totalUsed` 逼近 `hard` 時池剩餘同步歸零，floor 保證與總額上限同時成立。

矛盾只在 **`used` 不是經過 quota admission 一路擋出來**時出現，共四條路徑，全部源自管理操作（或已接受的 race）：

1. 帶著既有負載的 ns 貼 label 加入 suite
2. 管理者調降 `spec.hard` 至低於當前用量
3. race window 超額後（僅在有成員低於 floor 時放大）
4. ns 從 `excludedNamespaces` 移出（效果等同路徑 1）

## 兩種候選語意

| | 定義 |
|---|---|
| **Floor 優先** | floor 是無條件硬保障：Exceeded 狀態下公式不變，低於 floor 的成員仍可長到 floor；總量可能超過 `hard`，最壞上界見下文 |
| **凍結優先** | `totalUsed ≥ hard` 時 floor 失效，所有成員 `hard(i) = used(i)`，整個 suite 不准再長；Exceeded 解除後 floor 恢復 |

---

## 情境推演

以下所有情境使用同一 suite 設定（除非另註明）：

```
hard = requests.cpu: 20
floors：team-a-autoscaler = 8、team-a-reloader = 4
共享池 = 20 − 12 = 8
```

### 情境 1：帶載加入

reloader 原為唯一成員（used=3）；autoscaler 帶著 used=18 貼上 label 加入。

| 時刻 | 事件 | autoscaler used | reloader used | totalUsed | Floor 優先 | 凍結優先 |
|------|------|-----------------|---------------|-----------|-----------|---------|
| t0 | 只有 reloader | — | 3 | 3 | hard(reloader)=20 ※ | 同左 |
| t1 | autoscaler 加入 | 18 | 3 | **21 > 20** | hard(reloader)=4 | hard(reloader)=**3**（=used） |
| t2 | reloader HPA 想 3→4 | 18 | 3→? | | **成功**，總量 22 | **被拒**（exceeded quota） |
| t3 | 管理者處理前 | | | | 服務正常 | reloader 尖峰期間持續擴容失敗 |

※ t0 只有 reloader 一個成員：依 design.md §6 公式，共享池只計**成員**的 floors（Σfloors=4、池=16），非成員 autoscaler 在 overrides 列名不預留池空間，故 hard(reloader)=3+1+16=20（唯一成員可用全額）。

- Floor 優先：無辜成員的保底不受肇事者影響；代價是總量 22 > 20。
- 凍結優先：守住「不再惡化」（凍在 21，**注意並非「不超過 20」**——21 已成事實）；代價是無辜的 reloader 在自己 floor 之內被凍，重演了 D10 想防止的事故模式（肇因從「搶共享池」換成「帶載加入」）。

### 情境 2：管理者調降 quota

原 `hard=40`（floors 同上）。autoscaler used=25、reloader used=2，運作正常。管理者調降 hard 至 20（webhook 不擋：Σfloors=12 ≤ 20）。調降後池剩餘=0，totalUsed=27 > 20。

| | hard(autoscaler) | hard(reloader) | suite 可長到 |
|---|---|---|---|
| Floor 優先 | 25 | 2+2+0 = **4** | 25+4 = 29 |
| 凍結優先 | 25 | **2** | 27（凍結在當下） |

兩案的 totalUsed 本來就是 27，差別只在 reloader 那 2 CPU 的 floor 尾巴——凍結優先在此「守住」的量極小，卻讓 reloader 連保底空間都沒了。

### 情境 3：race window 的放大

改用 floors 各 4（共享池 12）。autoscaler used=10、reloader used=6：池內已用 = 6+2 = 8，池剩餘 = 4，hard(autoscaler)=14、hard(reloader)=10。

兩個 ns 在 controller 重算前的間隙**同時**各吃 4：autoscaler→14、reloader→10，totalUsed=24 > 20（ADR-0001 已接受的 race 超額）。超額之後：

- 兩成員都已超過各自 floor → **兩案行為完全相同**（hard 皆收斂到 used），floor 優先沒有添亂。
- 若另有第三成員 `team-a-operator`（floor=4、used=1）：floor 優先讓它仍能長到 4（總量最高 **28** = autoscaler 14 + reloader 10 + operator 4）；凍結優先把它凍在 1。

  > **更正（2026-08-25）**：本文原記「總量最高 27」，係以 24 + 3 計——只加了 operator 從 1 長到 4 的**增量** 3，漏算它既有的 `used=1`。依 design.md §6.2 公式 `Σ hard = 14 + 10 + 4 = 28`。實作 T2（`internal/allocator`）逐案驗算時發現，該處已有對應測試釘住 28。結論（矛盾的放大量只來自低於 floor 的成員）不受影響。

結論：**矛盾的放大量只來自「當下低於自己 floor 的成員」**；已超過 floor 的成員兩案無差。

### 情境 4：excludedNamespaces 移出

`team-a-sandbox` 原在 `excludedNamespaces`（used=6 不計入）。管理者將其移出排除清單 → 6 瞬間計入 totalUsed，若它適用 default floor 則 floor 立即生效。效果與情境 1 完全相同。此路徑容易被忽略，因為操作對象是 PSRQ spec 而非 namespace label。

### 情境 5：scale-from-zero 鎖死（凍結優先最壞案例）

KEDA 的典型用法是閒時縮到 0。reloader 夜間被 KEDA 縮到 **used=0**，此時 autoscaler 帶著 `used=21` 加入，`totalUsed=21 ≥ 20` 觸發 Exceeded：

```
凍結優先：hard(reloader) = used(reloader) = 0
```

清晨流量進來，KEDA 要把 reloader 從 0 擴到 1——**連第一個 pod 都建不出來**，該 ns 被完全鎖死，直到擴 quota 或 autoscaler 縮容。Floor 優先下 reloader 保有 4，正常喚醒。

本專案的 suite 內就有 KEDA（`team-a-autoscaler`），scale-from-zero 是常態——這是凍結優先在此環境最致命的邊界。

> **更正（2026-08-25）**：本節原寫「autoscaler 帶載加入」並隱含沿用情境 1 的 `used=18`，但 reloader 在 0 時 `totalUsed=18 < 20`，依 §9 的 `totalUsed ≥ hard` 並不 Exceeded，前提不成立。決策模擬器的 walkthrough ③ 用的即是 `used=21`，此處據以補明（20 為觸發門檻，21 另可同時呈現帳面超額）。鎖死結論本身不受影響——凍結優先下 `hard(reloader)=used=0` 與 autoscaler 的確切用量無關。

### 情境 6：跨 suite 容量保護（凍結優先最有利案例）

cluster allocatable = 100 CPU，`requestsFactor=1.0`，兩個 suite 分完：

```
Team-Alpha suite: hard = 60（Σfloors = 20）
Data suite:       hard = 40
```

Team-Alpha 因帶載加入進入 Exceeded：

- **Floor 優先**：Team-Alpha 最壞長到 60+20=80，多吃的 20 CPU 是**真實 node 容量**。Data suite 明明額度內（35 < 40），新 pod 卻因 node 塞滿而 Pending。超額外溢傷到守規矩的鄰居，且故障訊息從清楚的「exceeded quota」變成難查的「0/N nodes available」。
- **凍結優先**：Team-Alpha 凍在超額當下，Data 的 40 完好。全域不變量 Σhard ≤ allocatable 的**實質意義**被守住。

cluster 越滿、`requestsFactor` 越接近 1.0，此論點越重。若 factor 留了 headroom，floor 優先的最壞超額仍可能吃穿它——**headroom 需 ≥ 最大 suite 的 Σfloors 才真正安全**。

### 情境 7：凍結的自愈性（對凍結優先公平的一點）

凍結不是永久懲罰。延續情境 1：夜間 autoscaler 的 HPA 自然縮容 18→12，totalUsed 21→15 < 20，Exceeded 解除，floor 恢復，reloader 又能長到 4。**負載有日夜週期時，凍結期可能只有幾小時**，無需人工介入。（Floor 優先在同情境則是：超額暴露幾小時後自然收斂。）

---

## Floor 優先的超額上界

```
suite 最大實際消耗 ≤ max(totalUsed_進入超額當下, hard) + Σ(當下 used < floor 的成員的 floor 缺口)
                  ≤ …… + Σfloors        ← 最保守上界
```

尺度感：hard=20、Σfloors=12 → 最壞超額 12（60%）；Σfloors=4 → 最壞超額 4（20%）。**floors 設得越保守，floor 優先的風險越小**（呼應 ADR-0009：「floor 應設為必須保障的量，而非期望用量」）。且超額只影響 suite 帳面，pod 仍需 scheduler 放得下才能運行。

### ADR-0015 之後：缺口收斂到 surge 量級

上界式的第二項是 `Σ max(floor(i) − used(i), 0)`——**已承諾但尚未兌現的 floor 缺口**，`Σfloors` 只是它最保守的放大。宣告式 floors 之下這個缺口可以很大（floor 20 / used 2 → 缺口 18）；[ADR-0015](0015-derived-namespace-floors.md) 把 floor 改為從 workload 宣告推導之後，floor 貼著實際運行規模，缺口只剩滾動更新的 surge 那一小塊。

也就是說：本節的上界式不變，代入的數值變小。**floor 優先在推導式之下的實際風險，低於本 ADR 定案時所評估的水準**——情境 6（跨 suite 外溢）的嚴重度隨之下降，但配套要求（cluster 層餘裕）仍照舊保留，因為 `Σfloors` 作為最保守上界的地位沒有改變。

## 權限邊界分析：溢出是不是可利用的漏洞？

審查中被提出的疑問：「floor 有機會溢出，人們是否可以利用溢出漏洞拿到更多資源？」答案是**否**——關鍵在誰能扣扳機：

| 觸發路徑 | 需要的權限 |
|----------|-----------|
| 帶載加入（貼 label） | 改 namespace metadata 的權限 |
| 調降 quota | 改 PSRQ spec 的權限 |
| 移出 excludedNamespaces | 改 PSRQ spec 的權限 |
| race window | 無特權，但兩種語意下同樣存在（ADR-0001 既有取捨），與 floor 無關 |

只在成員 ns 裡跑工作負載的租戶，一條觸發路徑都碰不到。**進入 Exceeded 的權限，全在管理者手上**——這一半的論證與 ADR-0015 無關，至今不變。

### 溢出的「量」：論證於 2026-08-24 重寫

本節原本的第二半論證是：即使 Exceeded 被觸發，每個 ns 能多拿的量封頂在自己的 floor，而**「floor 由管理者在 PSRQ spec 設定，租戶改不了」**。

[ADR-0015](0015-derived-namespace-floors.md) 把 floor 改為從 workload 宣告推導之後，**這句話不再成立**：floor 隨租戶的 `minReplicas` 走，抬高 `minReplicas` 就是抬高自己的 floor，也就是抬高 Exceeded 時的溢出上界。原論證的守門人（spec 的 RBAC）消失了，必須換一個。

換上的守門人是 ADR-0015 §2 的**壓力閘門**：`floor` 的向上調整只在「池剩餘 > 0 且非 Exceeded」時才生效；向下調整隨時生效。代入本 ADR 的情境：

- **平時抬高 `minReplicas`**：floor 隨之上升，但那些副本會真的被拉起來、真的吃 `used`——抬 floor 與抬用量同步發生，池子照樣被扣，不存在「圈而不用」的免費額度。抬到池子見底時，壓力閘門關上，再抬也不再轉成 floor。
- **Exceeded 期間抬高 `minReplicas` 想擴大溢出**：正是壓力閘門封住的那一刻。floor 停在進入壓力前的授予值，溢出上界不會因租戶的任何動作而擴大。

因此結論不變、理由換了：**Exceeded 的觸發權在管理者、溢出的量在壓力閘門手上**，租戶兩邊都碰不到。溢出的本質仍然不是「租戶偷到額外資源」，而是「**系統承諾過的保底被如實兌現，即使帳面已不平衡**」——差別只在承諾的來源從管理者的填值，換成了推導規則。

另有一項數值上的改善：推導式讓 `floor − used` 的缺口收斂到 surge 量級（見上節），最壞暴露實質變小。

### 治理負擔的部分不變

Floor 優先真正考驗的仍是**設定紀律**：`spec.hard` 不再是絕對上限，最保守的最壞暴露是 `hard + Σfloors`，等於同時簽了兩張都要兌現的支票。這是治理負擔，不是攻擊面——且「能濫用 label 的人」在凍結優先下同樣能作亂（帶載加入照樣把無辜成員凍住）。ADR-0015 之後，這份紀律的施力點從「把 floors 填保守一點」轉為「把 `spec.hard` 訂在 `Σbaseline ÷ 0.64` 之上」（ADR-0015 Consequences 的定價約束）。

整個設計中真正與「拿到更多資源」相關的洞有兩個，皆與 floor 無關：

1. **純 opt-in（ADR-0006）**：沒有 `suite` label 的 ns 完全不受限。若建 ns / 改 label 的權限下放給各團隊，想多拿資源的人不需要鑽 floor 的洞——不貼 label 即可。守門機制在 namespace label 的 RBAC，不在 PSRQ（見 design.md §11-6）。
2. **race window 可被刻意放大**：有多個成員 ns 部署權者可同時灌 pod 搶重算間隙，但兩種語意下相同，且超額量受重算延遲限制。

## 優缺點總比較

| 面向 | Floor 優先 | 凍結優先 |
|------|-----------|---------|
| 配額上限語意 | `hard` 非絕對，最壞 `hard + Σfloors` | 超額當下即凍結，不再惡化（注意：已發生的超額不會消失） |
| HPA/KEDA 保底 | **無條件成立** | Exceeded 期間失效——保障恰在最擁擠時消失 |
| scale-from-zero | 安全，縮到 0 的服務隨時能醒 | **可能鎖死**（used=0 → hard=0），需人工救援 |
| 無辜成員 | 保底不受肇事者影響 | 被連坐凍結 |
| 跨 suite 影響 | 溢出吃真實 node 容量，**可能傷及鄰居 suite** | 無外溢，全域不變量實質被守住 |
| 故障可診斷性 | 受害的鄰居 suite 看到難查的 scheduler Pending | 被凍成員看到清楚的 exceeded quota |
| 管理者負擔 | 需紀律：floors 設保守 + headroom ≥ 最大 suite 的 Σfloors | 較輕，但要隨時準備救援被凍的無辜服務 |
| 對管理失誤的寬容度 | 寬容——失誤造成帳面超額，服務不中斷 | 嚴苛——失誤立即波及無辜成員 |
| 租戶可利用性 | 兩者相同（Exceeded 的扳機在管理者、溢出的量由壓力閘門封住，見上節） | 同左 |
| 自愈性 | 超額隨負載週期自然收斂 | 凍結隨負載週期自然解除 |
| 實作複雜度 | 公式單一，無模式切換 | 需 Exceeded 偵測 → 切換發配模式；totalUsed 在 hard 附近徘徊時有**凍結/解凍抖動**風險，需遲滯（hysteresis）處理 |

## 決策矩陣

| 情境 | 觸發者 | Floor 優先的代價 | 凍結優先的代價 |
|------|--------|------------------|----------------|
| 1. 帶載加入 | 貼 label 的人 | 超額 ≤ 未達 floor 者的缺口 | 無辜成員 HPA 保底消失 |
| 2. 調降 quota | 管 PSRQ 的人 | 同上（量極小） | 同上 |
| 3. race 放大 | 系統時序 | 與凍結優先幾乎無差 | — |
| 4. 移出排除清單 | 管 PSRQ 的人 | 同情境 1 | 同情境 1 |
| 5. scale-from-zero | 縮到 0 + Exceeded | 無此問題 | **ns 完全鎖死直到人工介入** |
| 6. 跨 suite 外溢 | 帶載加入 + cluster 滿 | **傷及無辜 suite、故障難查** | 無此問題 |
| 7. 自愈性 | 負載週期 | 超額自然收斂 | 凍結自然解除 |

### 環境適用條件

| 環境特徵 | 適合 |
|----------|------|
| Cluster 容量緊繃、requestsFactor≈1.0、多 suite 互不信任、超賣一分都嫌多 | 凍結優先 |
| 有 headroom、suite 內是自己人、KEDA scale-from-zero 是常態、擴容失敗比帳面超額更痛 | Floor 優先 |

## 建議

推薦 **Floor 優先**，理由：

1. 四條觸發路徑全是管理操作或已接受的 race，可控、可告警（`Exceeded` condition + metric）。
2. 超額有明確上界（Σfloors），可透過保守設定 floors 與 `requestsFactor` headroom（≥ 最大 suite 的 Σfloors）壓低風險。
3. 本環境 suite 內有 KEDA、scale-from-zero 是常態，情境 5 的鎖死風險重於情境 6 的外溢風險（現況為單一 suite 起步，外溢無受害者）。

若未來演變為多 suite 分光整個 cluster 的格局，應重新評估改採凍結優先，或維持 floor 優先但強制 `requestsFactor` 留足 headroom。

## Decision

採 **Floor 優先**（2026-08-12 定案，理由如上節）：floor 是無條件硬保障——Exceeded 狀態下發配公式不變，低於 floor 的成員仍可長到自己的 floor；suite 總量在退化情境下可能超過 `hard`，上界見「Floor 優先的超額上界」一節（最保守 `hard + Σfloors`；ADR-0012 預算制通過後收斂為 `hard × (1 + floorRatio)`）。

配套要求：

1. **可觀測性**：`Exceeded` condition + event + metric 告警必須實作——四條觸發路徑全是管理操作，超額必須立即可見（observability.md 的 SuiteExceeded 告警）。
2. **設定紀律**：floors 依 ADR-0009 為「必須保障的量」（ADR-0015 之後由推導規則保證，不再依賴人的自律）；cluster 層餘裕（`requestsFactor` headroom）應 ≥ 最大 suite 的 Σfloors，堵住情境 6 的外溢通道。
   **2a.（2026-08-24 新增）壓力閘門不可省略**：floors 改為推導後，本 ADR 的權限邊界論證改由 ADR-0015 §2 的壓力閘門承擔——沒有它，租戶可在 Exceeded 期間抬高 `minReplicas` 單方面擴大溢出上界。此為 floor 優先在推導式之下成立的前提條件，不是最佳化。
3. **重新評估條款**：若未來演變為多 suite 分光整座 cluster 的格局，重新評估改採凍結優先，或維持 floor 優先但強制上述 headroom。
4. **語意澄清**（模擬器實作時發現）：共享池公式只計**成員**的 floors——`overrides` 中列名但尚未加入的 ns 不預留池空間，floor 於加入時才生效（與 ADR-0012「加入時授予」的時點一致）。

同步修正：design.md §6（移除未決警語）／§7（帶載加入行為）／§9（Exceeded 語意）、ADR-0009 Consequences、提案文件 §8.1。

2026-08-24 補充修正（[ADR-0015](0015-derived-namespace-floors.md)）：「權限邊界分析」一節的溢出量論證重寫、超額上界一節補上缺口收斂、配套要求新增 2a。**決策本身（採 floor 優先）不變**——情境推演、決策矩陣與環境適用條件全部照舊成立。

2026-08-25 數字更正（實作 T2 `internal/allocator` 時逐案驗算發現）：Context 反例補上「矛盾發生在哪一步」、情境 3 第三成員的總量 27 → **28**、情境 5 的 autoscaler `used` 明定為 **21**。三處皆為敘述與算術的更正，**決策、情境結論、決策矩陣與環境適用條件全部不變**。三個情境現由 `internal/allocator/adr0011_scenarios_test.go` 的表格驅動測試釘住，日後改本文的數字會讓測試變紅。
