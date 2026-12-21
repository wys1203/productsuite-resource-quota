# Glossary — ProductSuiteResourceQuota

| 詞彙 | 定義 |
|------|------|
| **Product Suite** | 一組以 namespace label `suite=<SuiteName>` 關聯的 namespaces 群組，代表一個產品線的部署邊界。例：`team-a-autoscaler`、`team-a-reloader` 同屬 `Team-Alpha`。 |
| **PSRQ（ProductSuiteResourceQuota）** | 本專案的 cluster-scoped Custom Resource（`quota.wys1203.dev/v1alpha1`，shortName `psrq`），對整個 suite 的資源總和施加配額。 |
| **suite label key** | namespace 上標記所屬 suite 的 label key，預設 `suite`，controller flag `--suite-label-key` 可設定。 |
| **成員 namespace** | 帶有 `suite=<spec.productSuite>` label、且不在 `excludedNamespaces` 中的 namespace，受該 PSRQ 管轄。 |
| **例外 namespace** | 列於 `spec.excludedNamespaces` 的 namespace：即使帶有 suite label 也不建受管 RQ、用量不計入 suite 總量。 |
| **受管 RQ（managed ResourceQuota）** | controller 在每個成員 ns 建立並持續調整的原生 ResourceQuota（固定名 `psrq`、label `quota.wys1203.dev/managed-by`、ownerReference 指向 PSRQ）。實際阻擋由 kube-apiserver 內建 quota admission 依它執行。 |
| **動態發配** | controller 依用量變化持續重算並改寫各受管 RQ 的 `hard`，使剩餘額度對所有成員開放（先到先得）的機制。 |
| **保證底額（floor）** | 成員 ns 受保障的下限：任何時刻該 ns 的受管 RQ `hard ≥ floor`，保障 HPA/KEDA 的 scale-up 空間不被其他成員吃掉。**floor 不由人填值**——由 controller 從該 ns 的 workload 宣告推導（ADR-0015），生效值見 `status.floorsByNamespace[ns].granted`。 |
| **推導（derivation）／floor 推導層** | controller 每輪 reconcile 從成員 ns 的 workload 宣告算出 floor 的機制（design.md §6.1）：`floor ≈ Σ workloads (baseline + surge) × pod requests`。取代 v2 早期版本的人工 `spec.namespaceFloors.default`。 |
| **baseline** | 推導的基準副本數：HPA / KEDA `ScaledObject` 的 `minReplicas`；無 autoscaler 則取 `Deployment.replicas`。`minReplicaCount: 0`（scale-to-zero）以 1 計，避免凍結時無法從零擴回。 |
| **demand / granted** | `demand` 為推導出的 floor 需求，`granted` 為通過兩道閘門後實際授予的量；兩者背離即為未滿足需求（`FloorDemandUnmet` 告警）。皆記於 `status.floorsByNamespace`。 |
| **壓力閘門** | floor 向上調整的時間性節制：只在「池剩餘 > 0 且非 Exceeded」時放行。封住「凍結期間抬 `minReplicas` 擴大溢出」的路徑（ADR-0015 §2），是 ADR-0011 權限邊界論證在推導式之下的守門人。 |
| **預算閘門 / floorRatio** | floor 總量的結構性上限：`Σ granted ≤ suite hard × floorRatio`（全域 flag `--floor-ratio`，預設 0.8）。語意是**保證共享池至少占 `1 − floorRatio`**，恆常有效於 controller runtime（webhook 不驗）。 |
| **overrides** | `spec.namespaceFloors.overrides`：推導看不見之需求的人工例外出口（有 deadline 的批次、待上線容量、維護中縮編、推導高估者），可雙向調整，走 ADR-0013 的 PR + CODEOWNERS 流程。 |
| **共享池（shared pool）** | `spec.hard − Σ floors`。成員超過自己 floor 的成長競爭此池，先到先得。 |
| **凍結（freeze）** | 共享池耗盡或用量超過配額時，受管 RQ `hard` 收斂到當前 `used`（+floor 未用部分），新消耗被擋、既有負載不驅逐。 |
| **requestsFactor / limitsFactor** | controller 全域比例（預設 1.0 / 2.0）：Σ(所有 PSRQ 的 requests / limits) 不得超過 cluster allocatable × 對應比例。requestsFactor <1.0 可為未納管部分保留 headroom。 |
| **cluster allocatable** | Σ(所有 node 的 `status.allocatable`)，即扣除系統保留後可供 pod 使用的容量。全域容量檢查僅涵蓋 CPU/memory（storage 無此概念）。 |
| **overcommit** | limits 總量超過實際容量的程度。K8s 中 limits 本可超賣，limitsFactor 控制其不至於誇張。 |
| **race window** | 多個成員 ns 在 controller 重算完成前的毫秒級間隙同時消耗，可能小幅超過 suite 總額的時間窗——動態發配架構的既知取捨（ADR-0001）。 |
| **quota admission** | kube-apiserver 內建的 ResourceQuota admission controller，在物件建立當下依 RQ `hard` 原子性地放行或拒絕。本設計的實際阻擋點。 |
| **純 opt-in** | 沒有 suite label、或有 label 但無對應 PSRQ 的 namespace 完全不受影響的預設策略（ADR-0006）。 |
| **Exceeded / ClusterOvercommitted / Ready / FloorBudgetExhausted** | PSRQ 的 status conditions：用量達標凍結中／全域容量不變量被打破（如 node 縮水）／reconcile 正常／預算閘門用罄致有成員 floor 需求未滿足。 |
| **event 雙發** | 與成員 ns 相關的 event 同時發給 PSRQ（平台判讀）與該 ns 的受管 RQ（租戶在 `kubectl get events -n <ns>` 看得到）。PSRQ 是 cluster-scoped，只發給它等於租戶看不見（ADR-0015 §7）。 |
