package controller

import (
	"math"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
	"github.com/wys1203/productsuite-resource-quota/internal/allocator"
)

// SyncSettings 調節受管 RQ 的寫入節奏（analysis/recompute-load-and-error.md §3）。
//
// 池剩餘充裕（放鬆模式）時，寫入可以被量化與 debounce 省下；池剩餘逼近 0 或已超額
// （收緊模式）時，每個事件都立即寫回，因為這時一次寫入省下的誤差最值錢。
type SyncSettings struct {
	// Quantum 為量化門檻：放鬆模式下，hard 變化小於 suite 該資源總額的此比例則不寫。
	// 0 關閉量化。
	Quantum float64
	// TightPoolRatio 為收緊門檻：任一資源的池剩餘低於 suite 總額的此比例即收緊。
	TightPoolRatio float64
	// Debounce 為放鬆模式下對同一 PSRQ 兩次寫入的最小間隔。0 關閉。
	Debounce time.Duration
}

// DefaultSyncSettings 為 production 預設值。
func DefaultSyncSettings() SyncSettings {
	return SyncSettings{Quantum: 0.01, TightPoolRatio: 0.1, Debounce: time.Second}
}

// writeTracker 記錄 controller 最近一次寫入各受管 RQ 的 hard，用來：
// (1) 辨識自身寫入，讓 predicate 不因自己的寫入重觸發 reconcile；
// (2) 偵測受管 RQ 被外部修改（drift）。
type writeTracker struct {
	mu        sync.Mutex
	lastHard  map[string]corev1.ResourceList // key: namespace/name
	lastWrite map[string]time.Time           // key: PSRQ 名稱
}

// SettingsStore 讓 SyncSettings 可在執行期原子替換（測試與未來的動態調整用）。
type SettingsStore struct{ v atomic.Pointer[SyncSettings] }

// NewSettingsStore 以初始值建立 SettingsStore。
func NewSettingsStore(s SyncSettings) *SettingsStore {
	st := &SettingsStore{}
	st.v.Store(&s)
	return st
}

// Set 替換設定。
func (s *SettingsStore) Set(v SyncSettings) { s.v.Store(&v) }

func (r *ProductSuiteResourceQuotaReconciler) settings() SyncSettings {
	if r.Settings == nil {
		return DefaultSyncSettings()
	}
	return *r.Settings.v.Load()
}

func newWriteTracker() *writeTracker {
	return &writeTracker{lastHard: map[string]corev1.ResourceList{}, lastWrite: map[string]time.Time{}}
}

func rqKey(ns, name string) string { return ns + "/" + name }

func (t *writeTracker) record(psrq, ns string, hard corev1.ResourceList) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lastHard[rqKey(ns, ManagedRQName)] = hard.DeepCopy()
	t.lastWrite[psrq] = time.Now()
}

func (t *writeTracker) recorded(ns string) (corev1.ResourceList, bool) {
	if t == nil {
		return nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	h, ok := t.lastHard[rqKey(ns, ManagedRQName)]
	return h, ok
}

func (t *writeTracker) sinceLastWrite(psrq string) (time.Duration, bool) {
	if t == nil {
		return 0, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	at, ok := t.lastWrite[psrq]
	return time.Since(at), ok
}

// isTight 回報是否應收緊：任一資源池剩餘低於門檻，或已 Exceeded。
func isTight(s SyncSettings, hard corev1.ResourceList, result allocator.Result) bool {
	if result.Exceeded() {
		return true
	}
	for k, h := range hard {
		if h.Sign() <= 0 {
			continue
		}
		pool := result.PoolRemaining[k]
		if pool.AsApproximateFloat64() < s.TightPoolRatio*h.AsApproximateFloat64() {
			return true
		}
	}
	return false
}

// 受管 RQ 寫入結果（psrq_managed_rq_writes_total 的 result label）。
const (
	WriteResultUpdated   = "updated"
	WriteResultNoop      = "skipped_noop"
	WriteResultQuantized = "skipped_quantized"
	WriteResultDebounced = "skipped_debounced"
	WriteResultError     = "error"
	deferNone            = ""
	minRequeueAfter      = 10 * time.Millisecond
	floatEpsilon         = 1e-9
)

// deferWrite 在放鬆模式下判斷這次寫入能否省下。回傳非空 reason 表示省下，wait 為需再等多久
// （debounce 才有值，呼叫端據此 requeue）。
//
// 安全條件：若現值已低於 floor 或低於 used，必須立即寫——量化與 debounce 只能延後
// 「無關緊要」的調整，不能讓保證底額（ADR-0011）或凍結語意變得更鬆。
func (r *ProductSuiteResourceQuotaReconciler) deferWrite(s SyncSettings, psrq *quotav1alpha1.ProductSuiteResourceQuota, current *corev1.ResourceQuota, desired, used, floor corev1.ResourceList) (reason string, wait time.Duration) {
	for k := range desired {
		cur := current.Spec.Hard[k]
		if u := used[k]; cur.Cmp(u) < 0 {
			return deferNone, 0
		}
		if f := floor[k]; cur.Cmp(f) < 0 {
			return deferNone, 0
		}
	}

	if s.Quantum > 0 {
		small := true
		for k, d := range desired {
			cur := current.Spec.Hard[k]
			total := psrq.Spec.Hard[k]
			delta := math.Abs(d.AsApproximateFloat64() - cur.AsApproximateFloat64())
			if delta >= s.Quantum*total.AsApproximateFloat64()-floatEpsilon {
				small = false
				break
			}
		}
		if small {
			return WriteResultQuantized, 0
		}
	}

	if s.Debounce > 0 {
		if since, ok := r.Tracker.sinceLastWrite(psrq.Name); ok && since < s.Debounce {
			return WriteResultDebounced, max(s.Debounce-since, minRequeueAfter)
		}
	}
	return deferNone, 0
}

// ownWriteFilter 讓 Owns(ResourceQuota) 只對「該重算的事件」反應：
//   - status.used 變動（原生 quota controller 寫入，動態發配的主迴圈）；
//   - spec.hard 被外部改動（與 controller 最近一次寫入不同，即 drift，需修復）；
//   - 標籤或 ownerReference 變動。
//
// controller 自己寫入的 spec.hard 與 quota controller 回填的 status.hard 不重觸發。
func (r *ProductSuiteResourceQuotaReconciler) ownWriteFilter() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldRQ, ok1 := e.ObjectOld.(*corev1.ResourceQuota)
			newRQ, ok2 := e.ObjectNew.(*corev1.ResourceQuota)
			if !ok1 || !ok2 {
				return true
			}
			return r.relevantRQUpdate(oldRQ, newRQ)
		},
	}
}

func (r *ProductSuiteResourceQuotaReconciler) relevantRQUpdate(oldRQ, newRQ *corev1.ResourceQuota) bool {
	if !equality.Semantic.DeepEqual(oldRQ.Status.Used, newRQ.Status.Used) {
		return true
	}
	if !equality.Semantic.DeepEqual(oldRQ.Labels, newRQ.Labels) ||
		!equality.Semantic.DeepEqual(oldRQ.OwnerReferences, newRQ.OwnerReferences) {
		return true
	}
	if !equality.Semantic.DeepEqual(oldRQ.Spec.Hard, newRQ.Spec.Hard) {
		last, ok := r.Tracker.recorded(newRQ.Namespace)
		return !ok || !sameHard(last, newRQ.Spec.Hard)
	}
	return false
}
