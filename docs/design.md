# ProductSuiteResourceQuota（PSRQ）設計文件

> 2026-08-04 grilling session 定案（決策 D1–D12）；2026-08-24 依 [ADR-0015](adr/0015-derived-namespace-floors.md) 修訂 floors 的來源（人工填值 → controller 推導）。逐項決策的完整脈絡見 [docs/adr/](adr/)，詞彙定義見 [glossary.md](glossary.md)。

## 1. 背景與目標

**Product Suite** 是一個 namespaces 群組：多個 namespace 以 label `suite=<SuiteName>`（例：`suite=Team-Alpha`）關聯成一個群組。例如 `team-a-autoscaler` 與 `team-a-reloader` 皆標記 `suite=Team-Alpha`，即屬於 Team-Alpha 這個 product suite。

`ProductSuiteResourceQuota`（PSRQ）是一個 **cluster-scoped** Custom Resource，對整個 suite 的資源總和施加配額，效果等同於把原生 namespace ResourceQuota 的語意抬升到「namespace 群組」層級。

### 目標

1. 與原生 ResourceQuota 相同的阻擋效果，但額度由同 suite 的所有 namespaces **共享**。
2. 管控範圍：CPU、memory、netapp storageclass 儲存需求（未來可擴充 pod 數量等）。
3. 配額總量受 cluster allocatable 約束：requests 不得超過實際容量，limits 允許受控的 overcommit。
4. 一個 namespace 不得同時受多個 PSRQ 管轄。
5. 保障 HPA/KEDA 的 scale-up 空間，不因共享池被其他成員耗盡而無法擴容。

### 非目標

- 不驅逐、不縮容任何既有工作負載（凍結不驅逐，見 §7）。
- 不管控 K8s API 看不到的外部資源（NetApp 後端真實容量、license 等），僅預留擴充縫（見 §10）。
- 不取代人工建立的原生 ResourceQuota；與其依原生「最嚴者生效」語意共存。

## 2. 架構總覽（D1）

採 **controller 動態發配原生 ResourceQuota** 架構：controller 在每個成員 namespace 維護一個「受管 RQ」，動態調整其 `hard` 值；實際的阻擋由 kube-apiserver 內建的 quota admission 執行。**pod 建立路徑上沒有任何自建 webhook**。

```mermaid
flowchart TB
    CR["PSRQ CR (cluster-scoped)<br/>spec.productSuite: Team-Alpha"]
    WH["Validating Webhook<br/>只攔 PSRQ 的 CREATE/UPDATE"]
    C["PSRQ Controller<br/>watch: PSRQ / Namespace / 受管 RQ / Node<br/>+ Deployment / StatefulSet / HPA / ScaledObject / LimitRange<br/>（floor 推導層，ADR-0015）"]
    RQ1["team-a-autoscaler<br/>受管 RQ (hard 動態調整)"]
    RQ2["team-a-reloader<br/>受管 RQ (hard 動態調整)"]
    API["kube-apiserver 內建 quota admission<br/>(實際阻擋點)"]

    WH -.驗證.-> CR
    CR --> C
    C -->|create/update hard| RQ1
    C -->|create/update hard| RQ2
    RQ1 --> API
    RQ2 --> API
```

選擇理由與取捨（相對於「webhook 攔截 pod」與「靜態切分」兩案）詳見 [ADR-0001](adr/0001-controller-distributes-native-resourcequota.md)。核心取捨：

- **得**：重用 K8s 原生 quota 的原子性與可靠性；自建元件故障不影響工作負載建立（受管 RQ 仍在，只是 hard 不再更新）。
- **失**：多個 ns 在 controller 重算完成前同時消耗，存在毫秒級 race window，可能小幅超過 suite 總額。

## 3. CRD 定義（D2、D3、D7、D10、D11）

- API group/version：`quota.wys1203.dev/v1alpha1`
- Kind：`ProductSuiteResourceQuota`，shortName `psrq`，cluster-scoped
- 技術棧：Go + kubebuilder（controller-runtime）

```yaml
apiVersion: quota.wys1203.dev/v1alpha1
kind: ProductSuiteResourceQuota
metadata:
  name: team-alpha-quota          # CR 名稱自由取（DNS-1123）
spec:
  productSuite: "Team-Alpha"      # 精確比對 suite=Team-Alpha（大小寫敏感）
  hard:                           # 原生 RQ key，白名單驗證
    requests.cpu: "20"
    requests.memory: 64Gi
    limits.cpu: "40"
    limits.memory: 128Gi
    netapp.storageclass.storage.k8s.io/requests.storage: 500Gi
  namespaceFloors:                # 可選：保證底額（HPA buffer，見 §6）
    mode: Derived                 # 唯一模式：floors 由 controller 推導（§6.1）
    overrides:                    # 人工例外出口（推導看不見的需求，ADR-0015 §4）
      team-a-billing:
        requests.cpu: "6"
  excludedNamespaces:             # 可選：例外清單（見 §8）
    - team-a-sandbox
status:
  observedGeneration: 3
  namespaces:                     # 目前納管的成員
    - team-a-autoscaler
    - team-a-reloader
  excludedNamespaces:             # 被排除的成員（可見性）
    - team-a-sandbox
  totalUsed:                      # 全 suite 加總用量
    requests.cpu: "12"
    requests.memory: 40Gi
  usedByNamespace:                # 逐 ns 用量
    team-a-autoscaler:
      requests.cpu: "10"
    team-a-reloader:
      requests.cpu: "2"
  floorsByNamespace:              # 逐 ns 的 floor 授予紀錄（§6.1）
    team-a-autoscaler:
      granted:                    # 目前生效的 floor
        requests.cpu: "6"
      demand:                     # 由 workload 宣告推導出的需求
        requests.cpu: "10"
      reason: FloorBudgetLimited  # 未滿足時的原因
  conditions:
    - type: Ready                 # reconcile 正常
    - type: Exceeded              # 用量已達/超過 hard，新消耗已凍結
    - type: ClusterOvercommitted  # allocatable 縮水導致全域不變量被打破
    - type: FloorBudgetExhausted  # 預算閘門用罄，有 ns 的 floor 需求未被滿足
```

### spec 欄位語意

| 欄位 | 說明 |
|------|------|
| `spec.productSuite` | 必填。與 namespace label `suite` 的值**完全一致**（含大小寫，如 `Core-Infra`）。不採「CR name = suite 名」是因為 K8s 物件名稱受 DNS-1123 限制（不允許大寫），與叢集中既有的 label 值不相容（[ADR-0002](adr/0002-suite-binding-via-spec-field.md)）。 |
| `spec.hard` | 必填。`map[string]Quantity`，key 沿用原生 RQ 命名，webhook 以白名單驗證（§5）。 |
| `spec.namespaceFloors` | 可選。`mode` 固定為 `Derived`——floor 由 controller 從 workload 宣告推導，**不由人填值**（[ADR-0015](adr/0015-derived-namespace-floors.md)）。`overrides` 為人工例外出口，逐 ns 指定推導看不見的需求（可雙向調整），走 ADR-0013 的 PR 流程。未部署任何持續副本的 ns 推導得 0（純共享池）。`overrides` 的 key 必須是 `hard` 中存在的 key。**`default` 欄位已刪除**。 |
| `spec.excludedNamespaces` | 可選。列名的 ns 即使帶有 suite label 也完全置身事外：不建受管 RQ、用量不計入 suite 總量。 |

## 4. 不變量

1. **一個 suite 只有一個 PSRQ**：webhook 拒絕 `spec.productSuite` 重複的第二個 CR（D2）。controller 另做防禦性偵測（webhook 被繞過時最舊者生效、其餘標記 condition）。
2. **一個 namespace 只屬一個 suite**：由「`suite` 是單一 label key、一個 ns 只能有一個值」天然保證，不需額外機制。
3. **全域容量不變量**（D4，僅 CPU/memory）：
   - Σ(所有 PSRQ 的 `requests.*`) ≤ cluster allocatable × `requestsFactor`（預設 1.0）
   - Σ(所有 PSRQ 的 `limits.*`) ≤ cluster allocatable × `limitsFactor`（預設 2.0）
   - 兩比例為 controller 全域設定（不放在 CR 內，避免寫 CR 的人自行放寬而架空總量控制）。`requestsFactor` 可設 <1.0 為未納管的 ns 與系統元件保留 headroom。
   - storage 不做此檢查：NetApp 後端容量不在 K8s API 內，node allocatable 無對應概念（[ADR-0004](adr/0004-global-overcommit-factors.md)）。
4. **Σ floors ≤ hard × floorRatio**（逐資源），保證共享池至少保有 `1 − floorRatio` 的比例。
   - **守門人是 controller，不是 webhook**：floors 由推導而來、不出現在 spec，webhook 無從驗起。改由 reconcile 每一輪套用的**預算閘門**恆常 enforce（§6.1）——這比 webhook 的時點式驗證更強，涵蓋「貼 label 加入」與「既有成員擴編」兩種動態超編路徑（[ADR-0012](adr/0012-floor-grant-budget.md)、[ADR-0015](adr/0015-derived-namespace-floors.md)）。
   - `floorRatio` 為全域 controller flag（預設 0.8，§12）。

## 5. Validating Webhook（僅攔 PSRQ）

只註冊 `ProductSuiteResourceQuota` 的 CREATE/UPDATE，`failurePolicy: Fail`（管理操作低頻，寧可擋住也不放行非法配置）。驗證項目：

1. `spec.productSuite` 全 cluster 唯一。
2. `spec.hard` key 落在白名單：`requests.cpu`、`limits.cpu`、`requests.memory`、`limits.memory`、`<storageclass>.storageclass.storage.k8s.io/requests.storage`；且**每個值必須 ≥ 0**（負值無語意，一律拒絕）。
   （**`hard: 0` 是合法且刻意的設定**，2026-08-26 定案：`hard: <r>: 0` 沿用原生 ResourceQuota 的慣例，表示「本 suite **完全禁用**資源 r」。套 §6.2 公式：Σfloors 受預算閘門壓為 0 → 共享池 0 → 池剩餘 0 → `hard(i) = used(i)`；全新 suite 得 0（任何消耗被 quota admission 擋下），帶載加入者凍結在當下用量、既有負載不驅逐（[ADR-0005](adr/0005-freeze-not-evict.md)）。**不列該 key 則語意相反**：不納管、完全不設限。兩者不可互相取代。配套見 §6.1 的禁用資源不變量與 §9 的 `Exceeded` 定義。）
3. `namespaceFloors.overrides` 的 key ⊆ `hard` 的 key。
   （**範圍已縮小**：`Σfloors ≤ hard` 的驗證移交 controller runtime——floors 由推導而來、不在 spec 內，webhook 看不到。見 §4-4、[ADR-0015](adr/0015-derived-namespace-floors.md)。）
4. 全域容量不變量（§4-3）：以「本次異動後的全體 PSRQ 總和」對照當前 Σ(node allocatable)。
5. `excludedNamespaces` 為合法 namespace 名稱（不要求存在）。

## 6. 動態發配演算法（D1 + D10 + [ADR-0015](adr/0015-derived-namespace-floors.md)）

### 6.1 floor 的來源：推導層（ADR-0015）

floor 不是人填的數字，而是 controller 每一輪 reconcile 從成員 ns 的 workload 宣告算出來的。推導層產出 `demand(i)`，經兩道閘門後成為 `granted(i)`，才餵進 §6.2 的發配公式。

**第一步：推導需求**（逐 ns、逐資源）

```
baseline(workload) = HPA / ScaledObject 的 minReplicas
                     無 autoscaler 則取 Deployment.replicas
demand(ns)         = Σ workloads: (baseline + ceil(baseline × maxSurge)) × pod requests
```

| 情況 | 處理 |
|------|------|
| pod template 未宣告 requests | 取該 ns 的 LimitRange 預設值——否則推導值與 quota admission 的實際扣減語意不一致（§11-1） |
| StatefulSet | rolling update 逐一替換、無 surge，`maxSurge` 項為 0 |
| Job / CronJob | 沒有持續副本數 → `demand = 0`。serving 受保護、batch 可延後是刻意保留的優先序；deadline-critical 的批次走 `overrides`（ADR-0015 §5） |
| `ScaledObject` 的 `minReplicaCount: 0` | `baseline` 以 **1** 計。否則凍結時 `hard = max(0,0) + 0 = 0`，服務無法從零擴回——[ADR-0011](adr/0011-floor-vs-freeze-under-exceeded.md) 情境 5 的鎖死會從後門被放回來 |
| `ScaledObject` 不可讀（KEDA CRD 不存在 / RBAC 不足） | 降級為 `Deployment.replicas`，並**發 event + 告警，不得靜默**——scale-to-zero 服務在此情況下會拿到 floor 0 |
| `spec.namespaceFloors.overrides` 有該 ns | 以 override 值取代推導值（可雙向調整，不限於加碼） |

推導基準採**宣告量**不採觀測量：觀測量需要時序資料庫（把 Prometheus 帶回 enforcement 路徑）、滾動百分位持續飄動會打破 §7 的穩態零寫入前提、且漂移無法歸因到具體動作。

**第二步：兩道閘門**

`granted` 的**向下調整隨時生效**（縮編就把額度還回池子，這正是囤積無法在 floor 層生根的原因）；**向上調整需同時通過**：

| 閘門 | 條件 | 擋什麼 | 性質 |
|------|------|--------|------|
| 壓力閘門 | 池剩餘 > 0 且非 `Exceeded` | 凍結時抬 `minReplicas` 自救、單方面擴大 ADR-0011 的溢出上界 | 時間性——壓力解除即放行 |
| 預算閘門 | `Σ granted ≤ hard × floorRatio` | floors 啃光共享池 | 結構性——恆常有效 |

兩道都必要，不能互相取代（攻擊路徑的推演見 [ADR-0015](adr/0015-derived-namespace-floors.md) §2）。

**第三步：授予**

```
granted(i)   = min( demand(i), 已授予(i) + 預算餘額 )
預算餘額     = hard × floorRatio − Σ 已授予
```

- **部分授予**：預算給不滿也要給，不做全有全無。floor 是保證線不是天花板——授予 6、池剩餘 4 時該 ns 仍可長到 10，只是後 4 個單位不受保障。
- **自動補齊**：預算因他人縮編而釋出時，未滿足的需求自動補上，不需重新申請（「宣告即申請」）。
- **釋出時先到先服務**，依需求首次出現時間排序；首次接管既有 suite 時以 ns `creationTimestamp` 由舊至新（確定性、可重現）。順序記於 status。
- **已授予的 floor 只隨該 ns 自己的宣告變動**——其他成員的任何動作都不會使它縮水（[ADR-0012](adr/0012-floor-grant-budget.md)）。
- `demand > granted` 時寫入 `status.floorsByNamespace[ns].reason`，並標 `FloorBudgetExhausted` condition。
- **禁用資源不變量**（2026-08-26 新增）：`hard(r) = 0` ⟹ 所有成員的 `granted(r) = 0`。預算閘門（`Σgranted ≤ hard × floorRatio`）在 `hard = 0` 時自動保證這點，**但它是唯一的守門人**——發配引擎不驗 floor 的合法性。理由：floor 優先（ADR-0011）下 `hard(i) ≥ floor(i)` 無條件成立，禁用資源一旦被授予非零 floor，§6.2 公式就會在它上面開出等於 floor 的洞（`hard(i) = 0 + max(floor − 0, 0) + 0 = floor`），禁用形同失效。推導層須有測試釘住此不變量。

### 6.2 發配公式

逐資源計算（`requests.cpu`、`limits.memory`、storage… 各自獨立套用同一公式）。式中 `floor(i)` 即 §6.1 的 `granted(i)`：

```
共享池        = spec.hard − Σ floors(所有成員)
池內已用(i)   = max(used(i) − floor(i), 0)
池剩餘        = max(共享池 − Σ 池內已用, 0)
受管RQ hard(i) = used(i) + max(floor(i) − used(i), 0) + 池剩餘
```

性質：

- **保證底額**：任何時刻 `hard(i) ≥ floor(i)`，即使共享池耗盡，每個 ns 仍能長到自己的 floor——這是 HPA/KEDA scale-up 空間的硬保障（[ADR-0009](adr/0009-namespace-floors-for-hpa-buffer.md)）。
  - **Floor 優先語意（[ADR-0011](adr/0011-floor-vs-freeze-under-exceeded.md) 定案）**：此保證無條件成立，Exceeded 狀態下公式不變。代價是退化情境（帶載加入、調降 quota 等管理操作）下 suite 總量可能超過 `hard`，上界為當下低於 floor 成員的 floor 缺口總和（最保守 Σfloors）——`spec.hard` 在退化情境下是「帳面目標」而非絕對上限。配套：`Exceeded` 告警必須可見；cluster 層餘裕應 ≥ 最大 suite 的 Σfloors。
  - 共享池只計**成員**的 floors：`overrides` 中列名但尚未加入的 ns 不預留池空間，floor 於加入時才生效。
- **共享彈性**：超過 floor 的成長競爭共享池，先到先得；某 ns 用不完的池額度其他成員隨時可用。
- **自然凍結**：池剩餘歸零時 `hard(i)` 收斂到 `used(i) + floor 未用部分`，新消耗被 quota admission 擋下，無需額外凍結邏輯。
- 所有 floors 為 0（或未設定 `namespaceFloors`）時退化為純共享池。
- **`hard = 0`（禁用資源）**：Σfloors 受預算閘門壓為 0 → 共享池 0 → 池剩餘 0 → `hard(i) = used(i)`。全新 suite 得 0（完全禁止），帶載加入者凍結在當下用量。公式本身即涵蓋此語意，不需特例（§5-2、§6.1 禁用資源不變量）。

### 6.3 數值示例

Suite 總額 `requests.cpu: 20`，已授予 floors：autoscaler=8、reloader=4 → 共享池 = 8。

| 事件 | autoscaler used | reloader used | autoscaler hard | reloader hard |
|------|-----------|---------------|-----------|---------------|
| 初始 | 0 | 0 | 16 (0+8+8) | 12 (0+4+8) |
| autoscaler 用掉 12 | 12 | 0 | 16 (12+0+4) | 8 (0+4+4) |
| reloader 用掉 6 | 12 | 6 | 14 (12+0+2) | 8 (6+0+2) |
| 池耗盡 | 14 | 6 | 14（凍結） | 6（凍結） |

池耗盡後：autoscaler 已超過 floor 無法再長；若 reloader 當時 used < 4，仍可長到 4。

## 7. Reconcile 流程與邊界行為

### Watch 來源與觸發

| 事件 | 反應 |
|------|------|
| PSRQ CREATE/UPDATE/DELETE | reconcile 該 suite；DELETE 時受管 RQ 隨 ownerReference GC 移除 |
| Namespace label 變更 | 舊 suite 移除受管 RQ 並重算；新 suite 建立受管 RQ 並重算 |
| 受管 RQ `status.used` 變更 | 重算該 suite 全體成員的 hard（動態發配的主迴圈） |
| Node 增減 | 重新評估所有 PSRQ 的 `ClusterOvercommitted` condition |
| **Deployment / StatefulSet 變更** | 重推該 ns 的 `demand`（§6.1），需求變動才重算發配 |
| **HPA 變更** | 同上（`minReplicas` 是推導的主要輸入） |
| **ScaledObject 變更**（KEDA，第三方 CRD） | 同上；CRD 不存在時降級，見下方「推導層的 watch 取捨」 |
| **LimitRange 變更** | 同上（pod template 未宣告 requests 時的預設值來源） |

#### 推導層的 watch 取捨

- Deployment / StatefulSet / HPA / LimitRange 為內建型別，以 **cluster-wide watch** 取得。cluster-wide cache Deployment 有記憶體成本，實作時以 label selector 或 namespace selector 縮小範圍。
- `ScaledObject` 是第三方 CRD，**不可直接放進 informer cache**——CRD 不存在時 cache sync 會逾時，controller 進入 `CrashLoopBackOff`。做法：啟動時偵測 CRD 是否存在，存在才建 informer；或以 flag（`--enable-keda`，§12）控制，關閉時走 uncached list。無論哪一種，降級都必須發 event + 告警（§6.1）。
- RBAC 需新增：`apps`（deployments、statefulsets）、`autoscaling`（horizontalpodautoscalers）、`keda.sh`（scaledobjects）、core（limitranges）的 `get;list;watch`。

### 單次 reconcile 步驟

1. 以 label `<labelKey>=<spec.productSuite>` 列出成員 ns，剔除 `excludedNamespaces`。
2. 對已離開/被排除的 ns：刪除受管 RQ，並將其 floor 釋回預算。
3. 從各受管 RQ 的 `status.used` 加總 suite 用量。
4. **推導 floors**（§6.1）：逐 ns 算 `demand` → 套壓力閘門與預算閘門 → 得 `granted`。
5. 依 §6.2 公式逐資源計算每個成員的 hard（以 `granted` 為 floor）。
6. Create/update 各成員 ns 的受管 RQ。
7. 更新 status（namespaces、totalUsed、usedByNamespace、**floorsByNamespace**、conditions）、發 event、更新 metrics。

步驟 4 與 5 有順序相依：壓力閘門要看「池剩餘 > 0 且非 Exceeded」，用的是**上一輪**的池狀態——本輪的池剩餘尚未算出，且以本輪結果當閘門條件會產生自我參照。實作上以 status 中上一輪的觀測值為準。

### 同步策略與負載控制

重算迴圈存在寫入放大（1 個 pod 事件 → 更新全 suite N 個 RQ），實作必須套用四項壓制手法：workqueue 事件合併、no-op 跳過、量化更新（變化小於門檻不寫）、以自身 spec 寫入不觸發 reconcile 的 predicate 過濾。重算間隙的誤差上界為 `(N−1) × 池剩餘`，具自限性質（suite 越滿、上界越小），並採**自適應同步**：利用率低時放鬆（debounce + 量化）、池剩餘低於門檻時收緊（逐事件立即寫回）。完整量化分析見 [analysis/recompute-load-and-error.md](analysis/recompute-load-and-error.md)。

### 受管 RQ 規格

- 每個成員 ns 一個，固定名稱 `psrq`。
- Label `quota.wys1203.dev/managed-by: <PSRQ name>`；controller 只增刪改帶此 label 的 RQ，**絕不碰人工建立的 RQ**。
- `ownerReference` 指向 PSRQ（cluster-scoped owner 可擁有 namespaced 物件），CR 刪除時由 GC 連帶清除。

### 超額情境：凍結不驅逐（D5）

以下情境皆**不驅逐、不縮容**任何既有工作負載，只凍結**超過 floor 的**新消耗——低於 floor 的成員仍可長到自己的 floor（floor 優先，[ADR-0011](adr/0011-floor-vs-freeze-under-exceeded.md)；與原生 RQ「hard < used 不驅逐」的行為一致）：

| 情境 | 行為 |
|------|------|
| 管理者把 hard 調降到低於當前用量 | 各 ns hard 收斂到 used（+floor 未用部分），標 `Exceeded`、發 event、metric 亮燈 |
| Node 故障/移除使 allocatable 縮水，打破全域不變量 | 不回溯拒絕既有 PSRQ，標 `ClusterOvercommitted` 告警，由管理者處置 |
| 帶著既有大量負載的 ns 貼 label 加入 suite | 立即計入總量；若因此超額，標 `Exceeded`、發 event——已達 floor 的成員 hard 收斂到 used，低於 floor 的成員仍可長到 floor（總量可能暫時超過 hard，上界見 §6） |

### 預設行為：純 opt-in（D6）

- 沒有 `suite` label 的 ns：完全不受影響。
- 有 label 但無對應 PSRQ 的 ns：同樣不受影響；controller 匯出 metric 列出這類 ns 供盤點。
- 治理上搭配 `requestsFactor < 1.0` 為未納管部分保留 headroom。

## 8. 例外 namespace（D11）

`spec.excludedNamespaces` 列名的 ns 完全置身事外：不建受管 RQ、用量**不計入** suite 總量（若計入而不受限，會默默榨乾其他成員的共享池，比不計入更危險）。豁免權集中在 PSRQ CR（平台管理者），刻意不採 namespace annotation 豁免——能改 ns metadata 的人不應能自我豁免。`status.excludedNamespaces` 保持可見性。

## 9. 可觀測性

> 本節為業務層摘要。完整的可觀測性設計——controller 內部指標（發配引擎、webhook、一致性防禦）、告警規則與 runbook 對應、SLO、dashboard 佈局——見 [observability.md](observability.md)。

### Conditions

| type | 意義 |
|------|------|
| `Ready` | reconcile 正常、受管 RQ 已同步 |
| `Exceeded` | 至少一項資源 `totalUsed > 0` 且 `totalUsed ≥ hard`——超過 floor 的新消耗已凍結；低於 floor 的成員仍可長到 floor（floor 優先，ADR-0011）。<br>`totalUsed > 0` 一項排除的是「`hard: 0` 禁用資源且無人使用」這**唯一**一種「條件成立但無事可處置」的組合；`hard: 0` 而**有**用量（帶載加入、移出排除清單）照常標記——那正是最該告警的情況。對 `hard > 0` 的所有情況此項不改變任何結果（`used = 0` 時 `0 ≥ hard` 本就為偽）。2026-08-26 補 |
| `ClusterOvercommitted` | 全域容量不變量目前被打破（通常因 node 縮水） |
| `FloorBudgetExhausted` | 預算閘門用罄：至少一個成員 ns 的 `demand > granted`，逐 ns 的缺口見 `status.floorsByNamespace` |

### Metrics（Prometheus）

| metric | 說明 |
|--------|------|
| `psrq_suite_hard{suite,resource}` | suite 配額上限 |
| `psrq_suite_used{suite,resource}` | suite 當前用量 |
| `psrq_suite_utilization_ratio{suite,resource}` | used/hard，**建議設 >0.8 告警**，在 HPA 撞牆前擴額 |
| `psrq_cluster_committed_ratio{resource,kind}` | Σ PSRQ hard / allocatable（kind=requests\|limits） |
| `psrq_orphan_namespaces` | 有 suite label 但無對應 PSRQ 的 ns 數 |
| `psrq_namespace_floor_demand{suite,namespace,resource}` | 推導出的 floor 需求 |
| `psrq_namespace_floor_granted{suite,namespace,resource}` | 實際授予的 floor——與 demand 背離即為未滿足需求，**建議設 `FloorDemandUnmet` 告警** |

### Events

凍結發生、成員加入/離開、發配失敗（如 ns 正在 Terminating）、floor 需求未滿足、KEDA 降級等皆發 event。

**event 雙發**（[ADR-0015](adr/0015-derived-namespace-floors.md) §7）：PSRQ 是 cluster-scoped，租戶看不到掛在它身上的 event。因此凡與成員 ns 相關的事件都發兩份——

1. 一份 `involvedObject` 指向 PSRQ，供平台判讀；
2. 一份 `involvedObject` 指向**該 ns 的受管 RQ**，會出現在 `kubectl get events -n <ns>`，與原生的 `FailedCreate`／`exceeded quota` 並排。

租戶因此不需要知道 PSRQ 的存在，就能在自己的 namespace 裡看到「為什麼擴不上去」。此規則不限於 floor：`Exceeded`、凍結、發配失敗皆適用。

## 10. 擴充策略（D3 + D12）

`spec.hard` 為 `map[string]Quantity` + 白名單，未來擴充分三層：

| 層 | 例子 | 做法 |
|----|------|------|
| 1. Extended resources | `nvidia.com/gpu`、hugepages | 原生 RQ 原生支援（`requests.nvidia.com/gpu`），**只需放寬白名單**，零架構改動 |
| 2. API 物件數量 | `pods`、`count/deployments.apps`、任意 CRD 個數 | 原生 RQ object count quota 支援，同樣只放寬白名單 |
| 3. K8s 看不到的外部資源 | NetApp 後端真實容量、license 數 | 原生 RQ 無法承載，需另建 enforcement 點；目前無需求，**不預先實作插件框架**，僅保留「依 key 分派到不同 enforcement 後端」的設計縫 |

注意：層 1/2 的部分 key（如 `pods`）沒有 allocatable 對應概念，放寬白名單時需同步把它們排除在全域容量檢查之外（storage 已是先例）。

## 11. 運維注意事項

1. **成員 ns 內的 pod 必須宣告 resource requests/limits**：原生 RQ 語意——當 quota 追蹤 `requests.cpu` 等 compute 資源時，未宣告該資源的 pod 會被 quota admission 直接拒絕。應在成員 ns 配置 LimitRange 提供預設值（本專案不代管 LimitRange，留給 ns 治理流程）。
   **[ADR-0015](adr/0015-derived-namespace-floors.md) 之後 LimitRange 從建議升格為前置條件**：它同時是推導層的輸入（§6.1）。缺 LimitRange 又未宣告 requests 的 workload，推導不出 floor（得 0），該 ns 的保底會靜默消失——不只是 pod 被拒的問題。Phase 0 的 LimitRange 盤點因此是推導層上線的硬性前置（proposal §9）。
2. **受管 RQ 的 hard 會持續變動**：`kubectl describe quota -n <ns>` 看到 hard 隨用量浮動是預期行為。判讀配額請看 PSRQ 的 status，而非單一 ns 的 RQ。
3. **與人工 RQ 共存**：同 ns 多個 RQ 依原生語意取交集（最嚴者生效）。人工建立的更嚴 RQ 仍然有效，controller 不干預。注意遷移含意：v1 時代租戶申請的 ns RQ 若殘留，會依此語意繼續限制租戶、抵銷共享彈性——由遷移工具在切換時一次性備份並移除（見 proposal §9 Phase 2），controller 本身永不刪除人工 RQ。
4. **race window**：多個 ns 在重算間隙同時消耗可能小幅超過 suite 總額，屬架構取捨（[ADR-0001](adr/0001-controller-distributes-native-resourcequota.md)），監控 `psrq_suite_used` 可觀察。
5. **label key 可設定**：controller flag `--suite-label-key`（預設 `suite`），未來標準化命名（如 `wys1203.dev/product-suite`）可平滑遷移。
6. **floor 是算出來的，不是設定出來的**：`kubectl get psrq -o yaml` 的 `spec` 裡看不到任何 floor 數值——要看 floor 請讀 `status.floorsByNamespace`（`granted` 為目前生效值、`demand` 為推導需求）。租戶想提高自己的 floor，正途是調整 workload 的 `minReplicas`（那會真的拉起副本、真的付資源）；推導看不見的需求（有 deadline 的批次、待上線容量）走 `spec.namespaceFloors.overrides` 的 PR 流程。
7. **namespace label 的 RBAC 是實質安全邊界**：純 opt-in（§7）意味著「誰能建 ns / 改 ns label」就等於「誰能決定 quota 是否適用」——不貼 label 的 ns 完全不受限，貼 label 帶載加入則觸發退化情境（[ADR-0011](adr/0011-floor-vs-freeze-under-exceeded.md) 權限邊界分析）。若 label 管理是自助式的，PSRQ 的管控形同可繞過；部署本系統時應同步確認 namespace metadata 的修改權限收斂在平台管理者手上。

## 12. Controller 設定（flags）

| flag | 預設 | 說明 |
|------|------|------|
| `--suite-label-key` | `suite` | namespace 上的 suite label key |
| `--requests-factor` | `1.0` | Σ requests ≤ allocatable × 此值 |
| `--limits-factor` | `2.0` | Σ limits ≤ allocatable × 此值 |
| `--floor-ratio` | `0.8` | 預算閘門：Σ 已授予 floors ≤ suite hard × 此值（§6.1、[ADR-0012](adr/0012-floor-grant-budget.md)）。實際值待 [Issue #3](https://github.com/wys1203/productsuite-resource-quota/issues/3) 以真實資料校準 |
| `--enable-keda` | 自動偵測 | 是否讀取 `ScaledObject` 推導 baseline。CRD 不存在時自動關閉並降級（§7），降級必發 event + 告警 |

## 13. 測試策略（實作階段依此展開）

- **單元測試**
  - 發配公式（§6.2）的邊界——floors 全 0、池耗盡、used > hard、成員增減、excluded 變動。
  - 推導層（§6.1）——無 autoscaler／HPA／ScaledObject 三種 baseline 來源、`minReplicaCount: 0` 的 +1、StatefulSet 無 surge、Job/CronJob 得 0、pod template 缺 requests 時回落 LimitRange、`overrides` 雙向覆寫。
  - 兩道閘門與授予——壓力閘門在 Exceeded 時擋上調／放行下調、預算閘門的部分授予、他人縮編後的自動補齊、FIFO 順序的可重現性、已授予不因他人動作縮水。
- **envtest**：reconcile 全流程（label 變更、RQ used 變更、workload/HPA 變更觸發重推、CR 刪除 GC）；webhook 五項驗證；KEDA CRD 不存在時的降級路徑不得 crash。
- **e2e（kind）**：真實 quota admission 阻擋行為、凍結語意、HPA scale-up 在 floor 保障下成功/在池耗盡時被擋；調高 `minReplicas` 後 floor 隨之上升、調低後額度釋回共享池。
