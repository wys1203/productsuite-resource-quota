# ADR-0015：floors 改為從 workload 宣告推導，取代人工填值

- 狀態：**Accepted**（2026-08-24 定案；同日提出，於 [Issue #3](https://github.com/wys1203/productsuite-resource-quota/issues/3) 徵求 review 後由提案人拍板）
- 相關：ADR-0009（namespaceFloors）、ADR-0011（floor vs 凍結）、ADR-0012（floor 授予預算制）、ADR-0013（suite 總額申請流程）、ADR-0014（bootstrap 初值）
- 影響範圍：修訂兩篇 Accepted ADR（0009、0011）與兩篇 Proposed ADR（0012、0014），並同步 design.md／observability.md／glossary.md／提案與 CRD 型別——見文末「連帶修訂」

## Context：floors 是 v1 發放模型殘存的最後一塊

v2 的核心主張是「ns 的 quota 從人工發放的資產，變成 controller 算出來的結果」（proposal §4.1）。但 `spec.namespaceFloors` 一直是人手填的數字——**它是那個被推翻的模型在 v2 裡唯一還站著的部分**。

檢視 ADR-0009 會發現一件事：它論證的是「要不要有 floor 機制」（被否決的替代方案是「只加監控告警」與「回到靜態切分」），**至於數值從哪裡來，全篇沒有討論**。「人工宣告」不是被評估後選中的方案，而是從未被檢驗的隱含前提。

這個前提帶來三個結構性問題：

**一、平台無法判斷 floor 主張。** ADR-0013 把審核拆成「給不給得起」（webhook 算）與「值不值得給」（人判）。對 suite 總額，人還有利用率可看；對 floor 則沒有——floor 是對未來的主張（「我需要餘裕以備尖峰」），在資料上不可證偽。租戶說要 20，平台講不出反駁的理由就只能簽。那個關卡是形式上的。

**二、floor 是一張免費的選擇權。** 在 CR 裡寫 `floor: 20`，就拿到 20 CPU 的受保護額度，**而且不必真的跑任何 pod**。圈著不用、別人搶不走、沒有回收機制——這正是痛點 c（先搶先贏、佔著難回收）在 floor 這一層原封不動地重演。

**三、`default` × 動態成員資格 = 已知缺口。** 貼 label 即加入、不經 webhook，新成員自動套用 `default` floor，Σfloors 可動態超過 hard（ADR-0012 Context、design.md §4 的「⚠️ 未決事項」、proposal §7 風險 2b）。

而 floor 的語意本來就對應可觀測量。ADR-0009 自己寫「floor 為 HPA minReplicas～預期峰值的空間提供確定性」；ADR-0014 的 B 案寫「floor(i) = HPA minReplicas 對應量或觀測峰值」；Issue #3 直接把「HPA minReplicas × pod requests」列為候選規則。**共識已經存在，只差把它從「人填值時的參考」變成「系統算的規則」。**

## Decision

### 1. 推導規則

```
baseline(workload) = HPA / ScaledObject 的 minReplicas；無 autoscaler 則取 Deployment.replicas
floor(ns)          = Σ workloads: (baseline + ceil(baseline × maxSurge)) × pod requests
```

- `pod requests` 取自 pod template；未宣告時取該 ns 的 LimitRange 預設值（否則推導值會與 quota admission 的實際扣減語意不一致）。
- StatefulSet 的 rolling update 逐一替換、無 surge，`maxSurge` 項為 0。
- **不含尖峰餘量**：floor 保障的是「宣告的最低規模跑得起來，而且滾得動」。超過 baseline 的成長競爭共享池。
- Job / CronJob 沒有持續副本數，自然得 floor = 0（見 §5）。
- **scale-to-zero 特例**：偵測到 `minReplicaCount: 0` 的 ScaledObject 時，`baseline` 以 1 計。否則凍結狀態下 `hard = max(0,0) + 0 = 0`，服務無法從零擴回——正是 ADR-0011 選 floor 優先要避免的鎖死，會被推導規則從後門放回來。

**推導基準採宣告量，不採觀測量。** 觀測量（近 N 天峰值）需要時序資料庫，會把 Prometheus 帶回 enforcement 路徑（痛點 a）；滾動百分位持續飄動會打破 design.md §7 的穩態零寫入前提；而且用量漂移無法歸因到具體動作，壓力閘門（§2）將失去意義。觀測量改任 `overrides` 申請時的舉證依據——那是人在審核時看的資料，符合 proposal §4.7/§10 既有的「advisory 分析層不進 enforcement 路徑」原則。

### 2. 連續推導，但上調受兩道閘門節制

floor 等於當下的推導值，隨宣告變動，沒有取樣時點。**向下調整隨時生效；向上調整需同時通過兩道閘門**：

| 閘門 | 條件 | 擋什麼 | 性質 |
|------|------|--------|------|
| 壓力閘門 | 池剩餘 > 0 且非 Exceeded | 凍結時抬 `minReplicas` 自救 | 時間性——壓力解除即放行 |
| 預算閘門 | `Σfloors ≤ hard × floorRatio` | floors 啃光共享池 | 結構性——恆常有效 |

兩道都必要，不能互相取代。僅有預算閘門時攻擊仍成立：`hard=20`、`floorRatio=0.8`（預算 16），autoscaler floor 3 / used 2、reloader floor 3 / used 17，池剩餘 0；autoscaler 宣告 12 副本（推導需求 15），預算 clamp 到 13，`hard(autoscaler)=max(2,13)+0=13`——suite 總量達 30。壓力閘門封住的正是這一刻。

### 3. 部分授予，先到先服務，已授予不受他人影響

```
granted(i)  = min( demand(i), 已授予(i) + 剩餘預算 )
剩餘預算    = hard × floorRatio − Σ已授予
```

- **部分授予**：預算給不滿也要給，不做全有全無。floor 是保證線不是天花板——授予 6、池剩餘 4 時，該 ns 仍可長到 10，只是後 4 個單位不受保障。
- **自動補齊**：預算因他人縮編而釋出時，未滿足的需求自動補上，不需重新申請。「宣告即申請」——申請不會過期，額度一出現就兌現。
- **釋出時先到先服務**，依需求首次出現時間排序，順序記於 status（延續 ADR-0012「確定性、可重現」原則）。飢餓風險有界且可見；若實測為常態再改「缺口最大者優先」。
- **已授予的 floor 只隨該 ns 自己的宣告變動。** 其他成員的任何動作都不會使它縮水——這是與 ADR-0012 相容的關鍵性質，不得為公平性犧牲。

### 4. `overrides` 保留為人工例外出口

推導只看得見宣告出來的持續副本數。四類需求它看不到：有 deadline 的批次、尚未部署的待上線容量、維護中暫時縮編的服務、推導高估的測試型 workload（`overrides` 可雙向調整，不限於加碼）。

`overrides` 留在 spec，走 ADR-0013 的 PR + CODEOWNERS 流程，以觀測數據舉證。**沒有出口，人就會去改推導的輸入**——為了拿 floor 而虛報 `minReplicas`，那同時扭曲真實擴縮設定並花真錢，比一個誠實的例外更糟。

### 5. 批次工作：floor = 0，deadline-critical 者預先盤點

Job / CronJob 沒有 baseline，公式自然給出 0——這不是特例，是推導規則本來就會產出的答案。由此得到的優先序（**serving 受保護、batch 可延後**）是刻意保留的效果：池耗盡時先被擠掉的是批次。

但批次的失敗最不可見——Deployment 擴不上去會有 `ReplicaFailure`，CronJob 錯過排程則悄無聲息。因此**不依賴事後發現**：Phase 0 盤點成員 ns 的 CronJob，識別有 deadline 者並預先建立 `overrides`（sizing 為 `parallelism × pod requests`，無 surge 項）。

慣例上**批次應置於獨立 namespace**。此舉在本 ADR 下零成本（行為完全相同），但保留了一個廉價的升級選擇權：日後若批次與 serving 的尖峰在時間上重疊、週期性壓縮 serving 的 burst 空間，切換成獨立 suite 只需改一個 label 值加建一個 CR，而非重構租戶的部署結構。**觸發條件是尖峰重疊，不是批次量體**——兩者時段錯開時，批次能整碗端走 serving 閒置的池子，獨立 suite 反而會讓批次拿得更少。

### 6. Schema

```yaml
spec:
  namespaceFloors:
    mode: Derived                     # default 欄位刪除
    overrides:
      team-a-billing: { requests.cpu: "6" }
status:
  floorsByNamespace:
    team-a-autoscaler:
      granted: { requests.cpu: "6" }  # 目前生效
      demand:  { requests.cpu: "10" } # 宣告推導值
      reason:  FloorBudgetLimited     # 未滿足時的原因
```

`spec.namespaceFloors.default` **刪除**。推導值是系統計算的結果，依 K8s 慣例置於 status。此舉同時消滅 proposal §7 風險 2b：空的 namespace 貼上 label 時 `baseline = 0`，floor 就是 0，不再影響任何人。

`status.floorsByNamespace` 一併補上 design review 指出的缺口（status 只有用量、無逐 ns 授予值），並承載 ADR-0012 要求的授予紀錄。

### 7. 可觀測性

- **event 雙發**：一份給 PSRQ（平台判讀），一份 `involvedObject` 指向成員 ns 的受管 RQ。後者會出現在 `kubectl get events -n <ns>`，與原生的 `FailedCreate` 配額錯誤並排——租戶不需要知道 PSRQ 存在。此改動不限於 floor，`Exceeded`、凍結、發配失敗皆適用（現行 design.md §9 規定「皆對 PSRQ 物件發 event」，而 PSRQ 是 cluster-scoped，租戶看不到）。
- **新增 metrics**：逐 ns 的 `floor_demand` 與 `floor_granted`。兩者背離即為未滿足需求，可歸因到具體 namespace。
- **新增告警 `FloorDemandUnmet`**：任一成員 ns 的需求未被滿足並持續 N 分鐘。既有的 `SuitePoolExhausted` 只說「池子空了」，本告警補上「誰被卡住、差多少」。
- **KEDA 降級行為必須可見**：`ScaledObject` 不可讀時 scale-to-zero 服務會拿到 floor 0，此情況須發 event 與告警，不得靜默。

## Rationale

**虛報要付真實成本。** 宣告式 floor 是免費選擇權；推導式之下要把 floor 抬到 20，就得真的把 `minReplicas` 設到對應副本數，那些 pod 會真的被拉起來、真的吃資源。**過度宣告因此自限**——一旦真的跑起來，那就不叫「預備」，那叫用量。

**溢出的意義從治理爭議變成容量事實。** 宣告式的 Σfloors > hard 是紙面超編：一個看不見的負債，等到有人兌現才爆，而管理者無從判斷誰的主張較正當。推導式的 Σfloors 由真實運行負載撐起，超編即意味「此 suite 的基線負載加上滾動餘裕已超過總額」——那是明確的擴額信號，走 ADR-0013 即可，不需要爭論。

**ADR-0011 的最壞暴露反而縮小。** 其溢出上界實為 `Σ max(floor(i) − used(i), 0)`——已承諾但未兌現的 floor 缺口總和。宣告式之下缺口可以很大（floor 20 / used 2 → 18）。推導式之下 floor 貼著實際運行規模，缺口只剩 surge 那一小塊。**權限論證需要重寫，但數值後果變好。**

**平台終於有客觀基準。** 租戶申請時，推導值就是對話的起點：他宣告的規模值得多少、他要的是多少、差距在哪。這直接回應 Context 的問題一。

**治理仍是拉式。** controller 不開 PR、不碰 git、不主動要求租戶調整。它只做兩件事：算，以及把算出來的數字放進 status 與 metrics。租戶撞牆後循既有管道申請，平台此時已有數據在手。

## 其他被考慮的方案

| 方案 | 否決原因 |
|------|---------|
| **維持人工宣告** | Context 的三個問題全部保留；且「為何人工」從未被論證過 |
| **runtime 持續推導、無閘門** | 租戶可單方面抬高 suite 的溢出上界，ADR-0011「扣扳機的權限全在管理者」的論證失效——治理負擔變成攻擊面 |
| **取樣式（ns 加入時算一次後固定）** | 取樣時機無解：新 ns 加入時正是它最空的時刻，而「產品上線完成、workload 增減平緩」沒有可觀測判準 |
| **週期重推、由 controller 開 PR 給人核可** | controller 需具備 git 憑證與 repo 結構知識，大幅擴張維運邊界，違背「無外部依賴」；且平台主動開 PR 詢問租戶，與「租戶不足才申請」的實際治理方向相反 |
| **純離線工具（僅 bootstrap 推導）** | 失去自限性質——開局誠實、之後凍結，囤積在 floor 層重演；且系統不知道 demand，告警無法指出誰被卡住 |
| **觀測量作為推導基準** | Prometheus 回到 enforcement 路徑（痛點 a）；滾動百分位持續飄動造成寫入風暴；漂移無法歸因 |
| **controller 自記用量高水位** | 高水位是棘輪（只升不降＝囤積）；加衰減等於自建簡陋時序資料庫；且 floor 追 used 在數學上等同無 floor |
| **floor 追當前實際副本數** | 代入公式後 `hard(i) = used(i) + hard − Σused`，與「完全不設 floor」的結果**完全相同**——不提供任何保護 |
| **`maxReplicas` 預留** | Σfloors 立即且永久超過 hard，共享池歸零 |
| **等比降級（Σfloors 超編時全體按比例下調）** | ADR-0012 已否決：既有保障無聲縮水，尖峰時 HPA 擴不上去有雪崩風險 |
| **在 HPA / Deployment 加 validating webhook 攔截** | 工作負載路徑上的自建元件，違反 ADR-0001；且會讓租戶因鄰居擁擠而無法部署 |
| **全域 floor 最小值（每個成員 ns 都保底一個 pod）** | 空的 namespace 也會拿到 floor，等於把風險 2b 請回來 |

## Consequences

- (+) 痛點 c 的囤積在 floor 層無法生根：租戶縮編時 floor 自動釋放回共享池，無需任何人記得回收。
- (+) proposal §7 風險 2b 消失（`default` 刪除 + 空 ns 推導為 0）。
- (+) ADR-0011 的最壞暴露收斂至 surge 量級。
- (+) 服務優先序（serving 受保護、batch 可延後）由 workload 型態自動決定，不由談判決定。
- (+) 未滿足需求可歸因到具體 namespace 與具體動作，成為 suite 擴額的早期信號。
- (−) **watch 面擴張**：需讀取 Deployment / StatefulSet / HPA（內建型別，以 watch 取得）與 ScaledObject（第三方 CRD，以 uncached list 或 flag 控制，避免 CRD 不存在時 informer cache sync 逾時導致 CrashLoopBackOff）。RBAC 需新增 `apps`、`autoscaling`、`keda.sh`、core/limitranges 的 `get;list;watch`。cluster-wide cache Deployment 有記憶體成本。
- (−) **對 `spec.hard` 定價形成硬性約束**：`floor ≈ baseline × (1+surge)` 且 `Σfloors ≤ hard × floorRatio`，代入 `floorRatio=0.8`、`surge=25%` 得 `Σbaseline ≤ hard × 0.64`。suite 額度必須留出約三分之一給成長與 burst，不能只等於基線——此條需寫入 ADR-0014。
- (−) 宣告值低估真實需求的 workload（如 `minReplicas: 1` 但常態跑 10 副本）保障變少，需走 `overrides`。此為 Q2「不含尖峰」取捨的既定代價。
- (−) 租戶端仍需人工介入：撞牆後得循管道申請。設計能保證的是「失敗不沉默」，不是「失敗不存在」——資源有限時總有人要等，那是 suite 額度問題，非通知機制能解。
- (−) `status` 承載授予紀錄與排序，成為有狀態語意的一部分（ADR-0012 已列此代價，本 ADR 加深之）。

## 連帶修訂

| 文件 | 修訂內容 |
|------|---------|
| **ADR-0009**（Accepted） | floors 來源從宣告改為推導；webhook 驗證 `Σfloors ≤ hard` 的前提失效（守門人改為 controller runtime 規則）。其目的與 `hard(i) ≥ floor(i)` 語意不受影響 |
| **ADR-0011**（Accepted） | 權限邊界論證重寫：「floor 由管理者設定、租戶改不了」不再成立，改由壓力閘門封住攻擊路徑；同時記錄最壞暴露因推導而收斂 |
| **ADR-0012**（Proposed） | grandfathering 語意由「已授予不縮水」改為「只隨自己的宣告變動、不受他人影響」；`floorRatio` 語意由防囤積上限改為**保證共享池比例**，預設 0.5 → 0.8；FIFO 授予順序保留 |
| **ADR-0014**（Proposed） | 新增 `hard` 定價硬性條件（見 Consequences）；floors 初值不再需要人工推導，bootstrap 只需決定 `hard` ——本 ADR 簡化了 0014 的範圍 |
| **design.md** | §3 CRD schema、§4 不變量守門人、§5 webhook 驗證範圍、§6 新增推導層、§7 watch 來源、§9 event 雙發 |
| **observability.md** | 新增 `floor_demand` / `floor_granted` metrics 與 `FloorDemandUnmet` 告警；event 雙發 |
| **glossary.md** | floor 定義目前綁定「`spec.namespaceFloors` 為成員 ns 宣告的下限」，需改寫 |
| **`api/v1alpha1`（T1 已落地）** | `NamespaceFloors.Default` 刪除、新增 `Mode`；status 新增 `floorsByNamespace`（granted / demand / reason）與 `FloorBudgetExhausted` condition 常數；CRD manifest 與 sample 同步重生 |
| **proposal** | §4.1 floor 段、§4.2 範例、§7 風險 2b 刪除、§8.2 改寫 |
| **Issue #3** | 第一項待答（反推 default floor）已過時——`default` 將刪除，改為「驗證推導規則產出的 floor 分布」 |
| **T2（#8）** | 引擎介面**不變**——ticket 原本就將 floor 表定義為外部輸入並刻意預留解析層的縫，推導層插入的正是該縫 |
| **T3（#9）** | 接上推導層 |
| **T5（#11）** | 驗證項 (3) 範圍縮小至僅驗 `overrides` |
| **新增 ticket** | 推導層本身（含 RBAC、KEDA 降級處理、status 欄位、兩道閘門與授予邏輯） |

## 待資料驗證（[Issue #3](https://github.com/wys1203/productsuite-resource-quota/issues/3)）

- `floorRatio` 實際值：以真實叢集的 `Σbaseline / hard` 反推，檢驗 0.8 是否足夠。校準公式 `Σbaseline ≤ hard × floorRatio ÷ (1 + surge)`。
- 推導規則產出的 floor 分布是否合理（取代原本「反推 default floor」一項）。
- cluster 層餘裕是否仍滿足 ADR-0011 的配套條件——因缺口收斂，此條件應較原先寬鬆。

## 定案紀錄

**2026-08-24 定案**：採本 ADR 的推導式 floors——`spec.namespaceFloors.default` 刪除，floor 改由 controller 從 workload 宣告連續推導，上調受壓力閘門與預算閘門雙重節制，`overrides` 保留為人工例外出口。

配套要求（缺一則本 ADR 的論證不成立）：

1. **壓力閘門不可省略**。僅有預算閘門時 §2 的攻擊路徑仍然成立；它是 ADR-0011 權限邊界論證的替代守門人，不是最佳化。
2. **未滿足需求必須可見**。`floor_demand` / `floor_granted` metrics 與 `FloorDemandUnmet` 告警屬本 ADR 的必要條件——推導把「租戶自己填一個大數字」換成「系統算出來的數字」，代價是租戶失去表達需求的欄位，唯一的補償是系統替他把缺口喊出來。
3. **KEDA 降級不得靜默**。`ScaledObject` 不可讀時 scale-to-zero 服務會拿到 floor 0，須發 event 與告警。
4. **`floorRatio` 預設改為 0.8**，實際值待 [Issue #3](https://github.com/wys1203/productsuite-resource-quota/issues/3) 以真實資料校準。
5. **Phase 0 需盤點 deadline-critical 的 CronJob** 並預建 `overrides`（§5）。

已依「連帶修訂」表同步：ADR-0009、ADR-0011、ADR-0012、ADR-0014、design.md、observability.md、glossary.md、提案 §4/§7/§8/§9/§11，以及 `api/v1alpha1` 的 CRD 型別與 sample。
