package controller

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
	"github.com/wys1203/productsuite-resource-quota/internal/allocator"
)

func cpuList(v string) corev1.ResourceList {
	return corev1.ResourceList{corev1.ResourceRequestsCPU: resource.MustParse(v)}
}

func rqWithHard(v string) *corev1.ResourceQuota {
	return &corev1.ResourceQuota{Spec: corev1.ResourceQuotaSpec{Hard: cpuList(v)}}
}

func TestDeferWrite(t *testing.T) {
	psrq := &quotav1alpha1.ProductSuiteResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Spec:       quotav1alpha1.ProductSuiteResourceQuotaSpec{Hard: cpuList("100")},
	}
	relaxed := SyncSettings{Quantum: 0.05, TightPoolRatio: 0.1}

	tests := []struct {
		name          string
		settings      SyncSettings
		current       string
		desired       string
		used, floor   string
		recentWrite   bool
		wantReason    string
		wantWaitAbove time.Duration
	}{
		{name: "變化小於量化門檻：省下", settings: relaxed, current: "100", desired: "98", used: "0", floor: "0", wantReason: WriteResultQuantized},
		{name: "變化達量化門檻：寫", settings: relaxed, current: "100", desired: "95", used: "0", floor: "0"},
		{name: "現值低於 floor：必須寫，即使變化很小", settings: relaxed, current: "10", desired: "11", used: "0", floor: "11"},
		{name: "現值低於 used：必須寫", settings: relaxed, current: "10", desired: "11", used: "11", floor: "0"},
		{name: "量化關閉：小變化也寫", settings: SyncSettings{TightPoolRatio: 0.1}, current: "100", desired: "99.9", used: "0", floor: "0"},
		{
			name: "debounce 內：延後並回報等待時間", settings: SyncSettings{TightPoolRatio: 0.1, Debounce: time.Hour},
			current: "100", desired: "50", used: "0", floor: "0", recentWrite: true, wantReason: WriteResultDebounced, wantWaitAbove: time.Minute,
		},
		{
			name: "debounce 內但現值低於 floor：仍須立即寫", settings: SyncSettings{TightPoolRatio: 0.1, Debounce: time.Hour},
			current: "5", desired: "50", used: "0", floor: "8", recentWrite: true,
		},
		{name: "debounce 且從未寫過：寫", settings: SyncSettings{TightPoolRatio: 0.1, Debounce: time.Hour}, current: "100", desired: "50", used: "0", floor: "0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &ProductSuiteResourceQuotaReconciler{Tracker: newWriteTracker()}
			if tt.recentWrite {
				r.Tracker.record("p", "ns", cpuList(tt.current))
			}
			reason, wait := r.deferWrite(tt.settings, psrq, rqWithHard(tt.current), cpuList(tt.desired), cpuList(tt.used), cpuList(tt.floor))
			if reason != tt.wantReason {
				t.Fatalf("reason = %q, want %q", reason, tt.wantReason)
			}
			if wait < tt.wantWaitAbove {
				t.Errorf("wait = %v, want >= %v", wait, tt.wantWaitAbove)
			}
		})
	}
}

func TestIsTight(t *testing.T) {
	s := SyncSettings{TightPoolRatio: 0.1}
	hard := cpuList("100")
	pool := func(v string) allocator.Result {
		return allocator.Result{PoolRemaining: cpuList(v)}
	}
	if isTight(s, hard, pool("50")) {
		t.Error("pool 50% must be relaxed")
	}
	if !isTight(s, hard, pool("5")) {
		t.Error("pool 5% must be tight")
	}
	exceeded := allocator.Result{PoolRemaining: cpuList("50"), ExceededResources: []corev1.ResourceName{corev1.ResourceRequestsCPU}}
	if !isTight(s, hard, exceeded) {
		t.Error("Exceeded must be tight")
	}
	if isTight(s, cpuList("0"), pool("0")) {
		t.Error("disabled resource (hard 0) must not force tight mode")
	}
}

func TestRelevantRQUpdateFiltersOwnWrites(t *testing.T) {
	r := &ProductSuiteResourceQuotaReconciler{Tracker: newWriteTracker()}
	r.Tracker.record("p", "ns", cpuList("70"))

	mk := func(hard, used string) *corev1.ResourceQuota {
		rq := rqWithHard(hard)
		rq.Namespace = "ns"
		rq.Status.Used = cpuList(used)
		return rq
	}
	tests := []struct {
		name     string
		old, new *corev1.ResourceQuota
		want     bool
	}{
		{"自己寫的 spec.hard 不重觸發", mk("100", "0"), mk("70", "0"), false},
		{"quota controller 回填 status.hard 不重觸發", mk("70", "0"), func() *corev1.ResourceQuota {
			n := mk("70", "0")
			n.Status.Hard = cpuList("70")
			return n
		}(), false},
		{"status.used 變動要重算", mk("70", "0"), mk("70", "5"), true},
		{"spec.hard 被外部改成別的值要修復", mk("70", "0"), mk("999", "0"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := r.relevantRQUpdate(tt.old, tt.new); got != tt.want {
				t.Errorf("relevant = %v, want %v", got, tt.want)
			}
		})
	}
}
