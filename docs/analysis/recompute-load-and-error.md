# 重算間隙分析：API server/etcd 負載與誤差影響

> 2026-08-05 設計審查的量化分析，回答兩個問題：(1) 動態發配的重算迴圈對 API server 與 etcd 會不會造成過多 loading？(2) 重算間隙產生的誤差有多大影響？兩者是同一個旋鈕的兩端——同步越勤，誤差越小但負載越高。結論見文末自適應策略。
>
> 相關：[ADR-0001](../adr/0001-controller-distributes-native-resourcequota.md)（race window 為既接受的取捨，本文為其量化依據）、[design.md §7](../design.md)。

## 1. API server / etcd 負載

### 負載來源盤點

**讀取面幾乎免費**：controller 使用 informer cache，watch 為串流推送而非輪詢；PSRQ、Namespace、Node 的 watch 流量可忽略。

**成本集中在寫入**，且存在放大效應：

```
1 個 pod 建立/刪除
  → kube quota admission 同步更新該 ns 受管 RQ 的 status.used（原生行為，本來就存在）
  → controller 收到 watch event
  → 重算並更新「全 suite N 個成員」的 RQ spec.hard   ← 放大 N 倍
```

天真實作的寫入量 ≈ pod 事件率 × suite 大小。例：suite 10 個 ns、尖峰 10 pods/sec → 100 writes/sec。etcd 本身扛得住（數千 writes/sec 等級），但這是在與整個 cluster 搶寫入預算，不可放任。

### 壓制手法（實作要求）

| # | 手法 | 效果 |
|---|------|------|
| 1 | **Workqueue 合併**（controller-runtime 內建）：同一 PSRQ 的多個事件在佇列去重 | burst 期間變成「每 suite 一次 reconcile」而非「每 pod 事件一次」；mass rollout 的 100 個事件可能只觸發 2–3 次重算。最大的一刀 |
| 2 | **No-op 跳過**：算出的 hard 與現值相同就不寫 | 穩態寫入量為**零** |
| 3 | **量化更新**：hard 變化小於門檻（如 suite 總額 1%）不寫 | 避免 used 微幅抖動造成寫入風暴 |
| 4 | **過濾自身事件**：predicate 只對 `status.used` 變化反應（我們只改 spec、原生只改 status） | 不自我觸發迴圈 |

### 參照座標與結論

K8s 原生 resourcequota controller 本來就在做同量級的事：每個 pod 事件即時更新 RQ status，外加每 5 分鐘全量 resync（`--resource-quota-sync-period`）。本系統的寫入與其同數量級，並非 cluster 中的異類。etcd 儲存面每成員 ns 多 1 個 RQ 物件，可忽略。

**結論**：以實際形態（suite 成員數個到十數個、churn 來自部署與 HPA、每分鐘等級）負載 trivial。唯一要留意的角落是「多個大 suite 同時 mass rollout」，以 rate limiter 封頂——代價是拉長重算間隙，即第 2 節的誤差。

## 2. 重算間隙的誤差

### 間隙長度

quota admission 更新 status 是同步的、watch 推送毫秒級，故間隙 ≈ reconcile 排隊 + 寫回時間，**典型 10ms–1s**；若疊加 debounce / rate limit，再加上該窗口。

### 誤差上界與自限性質

設重算當下池剩餘為 R、成員數 N。每個 ns 的過期 hard 各自含有同一份 R（共享池的本質：同一份餘額發給每個成員看），最壞情況為全部成員在間隙內同時吃滿 R：

```
最大超額 = (N−1) × R
```

此式蘊含對本架構極有利的**自限性質**：

| 池剩餘 R | 最大超額 | 實際影響 |
|----------|---------|---------|
| 大（suite 很空） | 大 | 無所謂——離上限尚遠，下次重算即收斂，無人受害 |
| 小（suite 快滿） | **小**（≤ (N−1)×R） | 最在乎誤差的時刻，上界自動縮小 |
| 0（已凍結） | **0** | hard 已收斂到 used，admission 直接擋，零誤差 |

**誤差在不在乎的時候大，在在乎的時候小**——這是本架構比直覺印象安全的根本原因。

### 現實量級

最壞情況要求「全部成員在同一亞秒窗口同時灌滿池剩餘的 requests」。HPA/KEDA 逐步加 pod，實務上同時活躍成員通常 1–2 個、單次 admission 幾個 pod、每個零點幾到幾個 CPU——**現實誤差多半為 0，偶爾幾個 CPU**。

刻意放大：具多個成員 ns 部署權者可同時灌 pod 搶間隙（見 [ADR-0011 權限邊界分析](../adr/0011-floor-vs-freeze-under-exceeded.md)），超額量仍受本節上界與重算延遲限制。

### 超額發生後的影響通道

1. **suite 帳面**：`totalUsed > hard` → 觸發自然凍結 + `Exceeded` condition，隨負載週期收斂。注意超額是**持久的**——已 admit 的 pod 跑到自行終止為止，凍結只是止血。
2. **cluster headroom**：吃掉 `requestsFactor` 預留的餘裕——這正是 headroom 存在的理由之一。
3. **鄰居 suite**：僅在 cluster 極滿時外溢（同 ADR-0011 情境 6 的通道，但量級小得多）。

## 3. 自適應同步策略（實作要求）

「誤差的在乎程度」隨池剩餘變化，同步勤快程度應隨之調整：

| 狀態 | 策略 | 效果 |
|------|------|------|
| 利用率 < ~80% | 放鬆：量化更新 + 較長 debounce（如 1–2s） | 負載極低；誤差大但無害 |
| 池剩餘 < 門檻（如 Σfloors 或總額 10%） | 收緊：立即重算、逐事件寫回 | 負載短暫升高；誤差上界已被 R 壓小 |

負載高峰只出現在「suite 快滿」的短暫時段，而那時每次寫回省下的誤差最值錢——兩個問題在同一旋鈕上各取所需。門檻值以 controller flag 暴露，預設值於實作階段以 e2e 量測校準。

## 4. 邊界聲明

若需求是**數學上零誤差**，唯一解是回到架構 B（pod 路徑 webhook 同步檢查）——已在 ADR-0001 為可靠性否決。本分析等於為該取捨補上量化依據：誤差有上界、有自限性質、可用自適應策略壓到現實上可忽略。
