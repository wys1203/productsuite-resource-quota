/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
	"github.com/wys1203/productsuite-resource-quota/internal/allocator"
	"github.com/wys1203/productsuite-resource-quota/internal/capacity"
	"github.com/wys1203/productsuite-resource-quota/internal/metrics"
)

const (
	// ManagedRQName 為每個成員 namespace 內受管 ResourceQuota 的固定名稱。
	ManagedRQName = "psrq"
	// ManagedByLabel 標記受管 RQ，值為所屬 PSRQ 名稱。controller 只增刪改帶此 label 的 RQ。
	ManagedByLabel = "quota.wys1203.dev/managed-by"
)

// ProductSuiteResourceQuotaReconciler reconciles a ProductSuiteResourceQuota object
type ProductSuiteResourceQuotaReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// SuiteLabelKey 為 namespace 上標記所屬 suite 的 label key（flag --suite-label-key）。
	SuiteLabelKey string
	// RequestsFactor / LimitsFactor 為全域容量不變量的比例
	// （flags --requests-factor / --limits-factor），不放在 CR 內（ADR-0004）。
	RequestsFactor float64
	LimitsFactor   float64

	// FloorRatio 為預算閘門比例（flag --floor-ratio）：Σ granted floors ≤ hard × FloorRatio。
	FloorRatio float64
	// Keda 決定如何看待 KEDA ScaledObject（flag --enable-keda）。
	Keda KedaMode
	// APIReader 為 uncached reader，用於讀取不進 informer cache 的第三方 CRD。
	APIReader client.Reader

	// Settings 為寫入節奏（量化、debounce、收緊門檻）；nil 時用 DefaultSyncSettings。
	Settings *SettingsStore
	// Tracker 記錄最近一次寫入，用於過濾自身事件與偵測 drift；SetupWithManager 會建立。
	Tracker *writeTracker

	// Metrics 為 psrq_ 指標的 Collector；nil 時不記錄。
	Metrics *metrics.Collector

	// Recorder 發 event。與成員 ns 相關的事件雙發（PSRQ 與受管 RQ，observability.md §6.1）。
	Recorder events.EventRecorder
}

// Condition reasons。
const (
	ReasonReconciled     = "Reconciled"
	ReasonReconcileError = "ReconcileError"
	ReasonWithinQuota    = "WithinQuota"
	ReasonQuotaReached   = "QuotaReached"
	ReasonWithinBudget   = "WithinBudget"
	ReasonWithinCapacity = "WithinCapacity"
	ReasonDuplicateSuite = "DuplicateSuite"
	ReasonCapacityShort  = "CapacityExceeded"
	ReasonBudgetShort    = "DemandUnmet"
)

// +kubebuilder:rbac:groups=quota.wys1203.dev,resources=productsuiteresourcequotas,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=quota.wys1203.dev,resources=productsuiteresourcequotas/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=quota.wys1203.dev,resources=productsuiteresourcequotas/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=resourcequotas,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets,verbs=get;list;watch
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=limitranges,verbs=get;list;watch
// +kubebuilder:rbac:groups=keda.sh,resources=scaledobjects,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile 依 design.md §7 的步驟 1、3、5、6 動態發配受管 RQ。
// floor 推導層（步驟 4，T11）尚未接上，目前所有 floor 為 0（純共享池）。
func (r *ProductSuiteResourceQuotaReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var psrq quotav1alpha1.ProductSuiteResourceQuota
	if err := r.Get(ctx, req.NamespacedName, &psrq); err != nil {
		// 已刪除：受管 RQ 由 ownerReference GC 移除。
		if apierrors.IsNotFound(err) && r.Metrics != nil {
			r.Metrics.Forget(req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !psrq.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	winner, err := r.olderDuplicate(ctx, &psrq)
	if err != nil {
		return ctrl.Result{}, err
	}
	if winner != "" {
		if r.Metrics != nil {
			r.Metrics.Forget(psrq.Name)
		}
		return ctrl.Result{}, r.markDuplicate(ctx, &psrq, winner)
	}

	requeue, syncErr := r.sync(ctx, &psrq)
	if syncErr != nil {
		// 同步失敗時只更新 Ready=False，其餘 status 維持上一輪的觀測值。
		st := psrq.Status.DeepCopy()
		st.ObservedGeneration = psrq.Generation
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{
			Type: quotav1alpha1.ConditionReady, Status: metav1.ConditionFalse,
			Reason: ReasonReconcileError, Message: syncErr.Error(), ObservedGeneration: psrq.Generation,
		})
		if err := r.writeStatus(ctx, &psrq, st); err != nil {
			logf.FromContext(ctx).Error(err, "Failed to update PSRQ status")
		}
	}
	return ctrl.Result{RequeueAfter: requeue}, syncErr
}

// olderDuplicate 在同一個 suite 有多個 PSRQ（webhook 被繞過）時，回傳比本 CR 更早建立者的名稱；
// 最舊者（creationTimestamp，相同則名稱較小者）生效，其餘不發配。本 CR 即最舊者時回傳空字串。
func (r *ProductSuiteResourceQuotaReconciler) olderDuplicate(ctx context.Context, psrq *quotav1alpha1.ProductSuiteResourceQuota) (string, error) {
	var list quotav1alpha1.ProductSuiteResourceQuotaList
	if err := r.List(ctx, &list); err != nil {
		return "", err
	}
	oldest := psrq
	for i := range list.Items {
		o := &list.Items[i]
		if o.Name == psrq.Name || o.Spec.ProductSuite != psrq.Spec.ProductSuite {
			continue
		}
		if c := o.CreationTimestamp.Compare(oldest.CreationTimestamp.Time); c < 0 || (c == 0 && o.Name < oldest.Name) {
			oldest = o
		}
	}
	if oldest == psrq {
		return "", nil
	}
	return oldest.Name, nil
}

// markDuplicate 讓落選的 PSRQ 不發配、不碰任何受管 RQ，並以 Ready=False 標示原因。
// 其 status 的其餘欄位清空，避免殘留過時的用量與 floor 紀錄被誤讀。
func (r *ProductSuiteResourceQuotaReconciler) markDuplicate(ctx context.Context, psrq *quotav1alpha1.ProductSuiteResourceQuota, winner string) error {
	wasDup := false
	if c := meta.FindStatusCondition(psrq.Status.Conditions, quotav1alpha1.ConditionReady); c != nil {
		wasDup = c.Reason == ReasonDuplicateSuite
	}
	st := &quotav1alpha1.ProductSuiteResourceQuotaStatus{ObservedGeneration: psrq.Generation}
	msg := fmt.Sprintf("Suite %q is already governed by the older ProductSuiteResourceQuota %q; this one is ignored", psrq.Spec.ProductSuite, winner)
	meta.SetStatusCondition(&st.Conditions, metav1.Condition{
		Type: quotav1alpha1.ConditionReady, Status: metav1.ConditionFalse,
		Reason: ReasonDuplicateSuite, Message: msg, ObservedGeneration: psrq.Generation,
	})
	if err := r.writeStatus(ctx, psrq, st); err != nil {
		return err
	}
	if !wasDup && r.Recorder != nil {
		r.Recorder.Eventf(psrq, nil, corev1.EventTypeWarning, ReasonDuplicateSuite, "Ignore", "%s", msg)
	}
	return nil
}

// sync 執行單輪發配。回傳的 requeue > 0 表示有寫入被 debounce 延後，需要稍後再算一次。
func (r *ProductSuiteResourceQuotaReconciler) sync(ctx context.Context, psrq *quotav1alpha1.ProductSuiteResourceQuota) (time.Duration, error) {
	log := logf.FromContext(ctx)

	members, err := r.memberNamespaces(ctx, psrq)
	if err != nil {
		return 0, err
	}

	if err := r.deleteStaleManagedRQs(ctx, psrq, members.included); err != nil {
		return 0, err
	}

	existing := make(map[string]*corev1.ResourceQuota, len(members.included))
	snapshot := make([]allocator.Member, 0, len(members.included))
	for _, ns := range members.included {
		var rq corev1.ResourceQuota
		err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: ManagedRQName}, &rq)
		switch {
		case apierrors.IsNotFound(err):
			snapshot = append(snapshot, allocator.Member{Namespace: ns})
		case err != nil:
			return 0, err
		case rq.Labels[ManagedByLabel] != psrq.Name:
			log.Info("Skipped namespace with unmanaged ResourceQuota", "namespace", ns, "name", ManagedRQName)
		default:
			existing[ns] = &rq
			snapshot = append(snapshot, allocator.Member{Namespace: ns, Used: rq.Status.Used})
		}
	}

	// 名稱被人工 RQ 佔用的 namespace 不在 snapshot 內，因此不計入 suite 發配。
	fl, err := r.deriveFloors(ctx, psrq, members, snapshot)
	if err != nil {
		return 0, err
	}
	result := allocator.Allocate(allocator.Input{Hard: psrq.Spec.Hard, Members: snapshot, Floors: fl.floors})

	settings := r.settings()
	tight := isTight(settings, psrq.Spec.Hard, result)
	var requeue time.Duration
	for _, m := range snapshot {
		cur, desired := existing[m.Namespace], result.HardByNamespace[m.Namespace]
		if cur != nil && !sameHard(cur.Spec.Hard, desired) && !tight {
			if reason, wait := r.deferWrite(settings, psrq, cur, desired, m.Used, fl.floors[m.Namespace]); reason != deferNone {
				r.countWrite(psrq, reason)
				requeue = max(requeue, wait)
				continue
			}
		}
		rq, outcome, err := r.applyManagedRQ(ctx, psrq, m.Namespace, cur, desired)
		r.countWrite(psrq, outcome)
		if err != nil {
			r.eventf(psrq, nil, corev1.EventTypeWarning, "AllocationFailed", "Allocate", "Could not apply the managed ResourceQuota in namespace %s: %v", m.Namespace, err)
			return 0, err
		}
		// 事件需要受管 RQ 作為 involvedObject；剛建立的 RQ 也要納入，否則租戶端的事件會漏發。
		existing[m.Namespace] = rq
	}
	over, err := r.clusterOvercommit(ctx, psrq)
	if err != nil {
		return 0, err
	}
	return requeue, r.updateStatus(ctx, psrq, members, snapshot, result, fl, over, existing, tight)
}

// updateStatus 回寫 status（走 status subresource）並在 Exceeded 由假轉真時發 event。
func (r *ProductSuiteResourceQuotaReconciler) updateStatus(ctx context.Context, psrq *quotav1alpha1.ProductSuiteResourceQuota, members memberSet, snapshot []allocator.Member, result allocator.Result, fl floorOutcome, over []capacity.Violation, existing map[string]*corev1.ResourceQuota, tight bool) error {
	prevFloors := psrq.Status.FloorsByNamespace
	prevNamespaces := psrq.Status.Namespaces
	st := psrq.Status.DeepCopy()
	st.ObservedGeneration = psrq.Generation
	st.Namespaces = members.included
	st.ExcludedNamespaces = members.excluded
	st.TotalUsed = result.TotalUsed
	st.FloorsByNamespace = floorStatuses(fl.grants)
	st.UsedByNamespace = make(map[string]corev1.ResourceList, len(snapshot))
	for _, m := range snapshot {
		st.UsedByNamespace[m.Namespace] = filterKeys(m.Used, psrq.Spec.Hard)
	}

	meta.SetStatusCondition(&st.Conditions, metav1.Condition{
		Type: quotav1alpha1.ConditionReady, Status: metav1.ConditionTrue,
		Reason: ReasonReconciled, Message: "Managed ResourceQuotas are in sync", ObservedGeneration: psrq.Generation,
	})
	wasExceeded := meta.IsStatusConditionTrue(psrq.Status.Conditions, quotav1alpha1.ConditionExceeded)
	exceeded := metav1.Condition{
		Type: quotav1alpha1.ConditionExceeded, Status: metav1.ConditionFalse,
		Reason: ReasonWithinQuota, Message: "Usage is below spec.hard", ObservedGeneration: psrq.Generation,
	}
	if result.Exceeded() {
		exceeded.Status = metav1.ConditionTrue
		exceeded.Reason = ReasonQuotaReached
		exceeded.Message = fmt.Sprintf("Usage reached spec.hard for %v; new consumption above each namespace's floor is frozen", result.ExceededResources)
	}
	meta.SetStatusCondition(&st.Conditions, exceeded)

	budget := metav1.Condition{
		Type: quotav1alpha1.ConditionFloorBudgetExhausted, Status: metav1.ConditionFalse,
		Reason: ReasonWithinBudget, Message: "Every member's floor demand is granted", ObservedGeneration: psrq.Generation,
	}
	if anyUnmet(fl.grants) {
		budget.Status = metav1.ConditionTrue
		budget.Reason = ReasonBudgetShort
		budget.Message = "At least one member's floor demand exceeds its granted floor; see status.floorsByNamespace"
	}
	meta.SetStatusCondition(&st.Conditions, budget)

	wasOver := meta.IsStatusConditionTrue(psrq.Status.Conditions, quotav1alpha1.ConditionClusterOvercommitted)
	overCond := metav1.Condition{
		Type: quotav1alpha1.ConditionClusterOvercommitted, Status: metav1.ConditionFalse,
		Reason: ReasonWithinCapacity, Message: "Sum of all PSRQ hard is within cluster allocatable", ObservedGeneration: psrq.Generation,
	}
	if len(over) > 0 {
		msgs := make([]string, 0, len(over))
		for _, v := range over {
			msgs = append(msgs, v.Message())
		}
		overCond.Status = metav1.ConditionTrue
		overCond.Reason = ReasonCapacityShort
		overCond.Message = strings.Join(msgs, "; ")
	}
	meta.SetStatusCondition(&st.Conditions, overCond)

	if err := r.writeStatus(ctx, psrq, st); err != nil {
		return err
	}
	if exceeded.Status == metav1.ConditionTrue && !wasExceeded {
		r.emitExceeded(psrq, snapshot, existing, exceeded.Message)
	}
	r.emitFloorEvents(psrq, prevFloors, fl, existing)
	r.emitMembershipEvents(psrq, prevNamespaces, members, existing)
	r.observeMetrics(psrq, members, snapshot, result, fl, st, tight)
	if overCond.Status == metav1.ConditionTrue && !wasOver && r.Recorder != nil {
		r.Recorder.Eventf(psrq, nil, corev1.EventTypeWarning, "ClusterOvercommitted", "Evaluate", "%s", overCond.Message)
	}
	return nil
}

// clusterOvercommit 重評全域容量不變量（ADR-0004）：不回溯拒絕既有 PSRQ，只回報
// 與本 PSRQ 有關（hard 列有該 key）的違規，由 ClusterOvercommitted condition 告警。
// 計算與 webhook 共用 internal/capacity。
func (r *ProductSuiteResourceQuotaReconciler) clusterOvercommit(ctx context.Context, psrq *quotav1alpha1.ProductSuiteResourceQuota) ([]capacity.Violation, error) {
	var psrqs quotav1alpha1.ProductSuiteResourceQuotaList
	if err := r.List(ctx, &psrqs); err != nil {
		return nil, err
	}
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		return nil, err
	}
	hards := []corev1.ResourceList{psrq.Spec.Hard}
	for _, p := range psrqs.Items {
		if p.Name != psrq.Name {
			hards = append(hards, p.Spec.Hard)
		}
	}
	var out []capacity.Violation
	for _, v := range capacity.Check(hards, capacity.Allocatable(nodes.Items), r.RequestsFactor, r.LimitsFactor) {
		if _, ok := psrq.Spec.Hard[v.Key]; ok {
			out = append(out, v)
		}
	}
	return out, nil
}

// eventf 是 Recorder 的 nil 安全包裝。
func (r *ProductSuiteResourceQuotaReconciler) eventf(regarding, related client.Object, eventType, reason, action, format string, args ...any) {
	if r.Recorder != nil {
		r.Recorder.Eventf(regarding, related, eventType, reason, action, format, args...)
	}
}

// emitMembershipEvents 在成員加入、離開與發配失敗（namespace Terminating）時發 event。
// 以上一輪 status.namespaces 為基準，controller 重啟不會對既有成員重發。
func (r *ProductSuiteResourceQuotaReconciler) emitMembershipEvents(psrq *quotav1alpha1.ProductSuiteResourceQuota, prev []string, members memberSet, existing map[string]*corev1.ResourceQuota) {
	for _, ns := range members.included {
		if !slices.Contains(prev, ns) {
			r.eventf(psrq, nil, corev1.EventTypeNormal, "MemberJoined", "Join", "Namespace %s joined the suite", ns)
			if rq := existing[ns]; rq != nil {
				r.eventf(rq, psrq, corev1.EventTypeNormal, "MemberJoined", "Join", "Namespace %s is now governed by ProductSuiteResourceQuota %s", ns, psrq.Name)
			}
		}
	}
	for _, ns := range prev {
		switch {
		case slices.Contains(members.terminating, ns):
			r.eventf(psrq, nil, corev1.EventTypeWarning, "AllocationFailed", "Allocate", "Namespace %s is terminating; its managed ResourceQuota is no longer maintained", ns)
		case !slices.Contains(members.included, ns):
			r.eventf(psrq, nil, corev1.EventTypeNormal, "MemberLeft", "Leave", "Namespace %s left the suite", ns)
		}
	}
}

// observeMetrics 把本輪結果交給 Collector。
func (r *ProductSuiteResourceQuotaReconciler) observeMetrics(psrq *quotav1alpha1.ProductSuiteResourceQuota, members memberSet, snapshot []allocator.Member, result allocator.Result, fl floorOutcome, st *quotav1alpha1.ProductSuiteResourceQuotaStatus, tight bool) {
	if r.Metrics == nil {
		return
	}
	snap := metrics.SuiteSnapshot{
		Suite: psrq.Spec.ProductSuite, Hard: psrq.Spec.Hard,
		TotalUsed: result.TotalUsed, PoolRemaining: result.PoolRemaining,
		FloorTotal: result.FloorTotal, Overshoot: result.Overshoot,
		FloorBudget: corev1.ResourceList{},
		Members:     len(members.included), Excluded: len(members.excluded),
		Conditions: map[string]bool{}, SyncTight: tight,
	}
	snap.Baseline, snap.FloorDemand = corev1.ResourceList{}, corev1.ResourceList{}
	for _, b := range fl.baseline {
		addInto(snap.Baseline, b)
	}
	for _, g := range fl.grants {
		addInto(snap.FloorDemand, g.Demand)
	}
	for k, q := range psrq.Spec.Hard {
		snap.FloorBudget[k] = *resource.NewMilliQuantity(int64(float64(q.MilliValue())*r.FloorRatio), q.Format)
	}
	for _, c := range st.Conditions {
		snap.Conditions[c.Type] = c.Status == metav1.ConditionTrue
	}
	degraded := map[string]struct{}{}
	for _, reasons := range fl.degraded {
		for _, reason := range reasons {
			degraded[reason] = struct{}{}
		}
	}
	for reason := range degraded {
		snap.Degraded = append(snap.Degraded, reason)
	}
	slices.Sort(snap.Degraded)
	for _, m := range snapshot {
		g := fl.grants[m.Namespace]
		ns := metrics.NamespaceSnapshot{
			Name: m.Namespace, Used: m.Used, Hard: result.HardByNamespace[m.Namespace],
			Demand: g.Demand, Granted: g.Granted,
		}
		switch g.Reason {
		case quotav1alpha1.FloorReasonPressureHeld:
			ns.GateBlocked = metrics.GatePressure
		case quotav1alpha1.FloorReasonBudgetLimited:
			ns.GateBlocked = metrics.GateBudget
		}
		snap.Namespaces = append(snap.Namespaces, ns)
	}
	r.Metrics.Observe(psrq.Name, snap)
}

// addInto 把 src 逐 key 加進 dst。
func addInto(dst, src corev1.ResourceList) {
	for k, v := range src {
		cur := dst[k]
		cur.Add(v)
		dst[k] = cur
	}
}

// emitFloorEvents 在成員的 floor reason 變成「未滿足」或「推導降級」時雙發 event。
func (r *ProductSuiteResourceQuotaReconciler) emitFloorEvents(psrq *quotav1alpha1.ProductSuiteResourceQuota, prev map[string]quotav1alpha1.NamespaceFloorStatus, fl floorOutcome, existing map[string]*corev1.ResourceQuota) {
	if r.Recorder == nil {
		return
	}
	for ns, g := range fl.grants {
		if g.Reason == prev[ns].Reason {
			continue
		}
		var reason, note string
		switch g.Reason {
		case quotav1alpha1.FloorReasonBudgetLimited, quotav1alpha1.FloorReasonPressureHeld:
			reason = "FloorDemandUnmet"
			note = fmt.Sprintf("Floor for namespace %s is below its derived demand (%s); degraded=%v", ns, g.Reason, fl.degraded[ns])
		case quotav1alpha1.FloorReasonDerivationDegraded:
			reason = "FloorDerivationDegraded"
			note = fmt.Sprintf("Floor derivation for namespace %s may be underestimated: %v", ns, fl.degraded[ns])
		default:
			continue
		}
		r.Recorder.Eventf(psrq, nil, corev1.EventTypeWarning, reason, "Derive", "%s", note)
		if rq := existing[ns]; rq != nil {
			r.Recorder.Eventf(rq, psrq, corev1.EventTypeWarning, reason, "Derive", "%s", note)
		}
	}
}

// writeStatus 僅在 status 有語意變化時才寫入，避免自身寫入觸發無謂的 reconcile。
func (r *ProductSuiteResourceQuotaReconciler) writeStatus(ctx context.Context, psrq *quotav1alpha1.ProductSuiteResourceQuota, st *quotav1alpha1.ProductSuiteResourceQuotaStatus) error {
	if equality.Semantic.DeepEqual(psrq.Status, *st) {
		return nil
	}
	psrq.Status = *st
	return r.Status().Update(ctx, psrq)
}

// emitExceeded 雙發：PSRQ 供平台判讀，各成員的受管 RQ 讓租戶在自己的 ns 看得到。
func (r *ProductSuiteResourceQuotaReconciler) emitExceeded(psrq *quotav1alpha1.ProductSuiteResourceQuota, snapshot []allocator.Member, existing map[string]*corev1.ResourceQuota, note string) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(psrq, nil, corev1.EventTypeWarning, "Exceeded", "Freeze", "%s", note)
	for _, m := range snapshot {
		if rq := existing[m.Namespace]; rq != nil {
			r.Recorder.Eventf(rq, psrq, corev1.EventTypeWarning, "Exceeded", "Freeze", "%s", note)
		}
	}
}

// filterKeys 只保留 hard 內有的資源 key，讓 status 不受無關 key 影響。
func filterKeys(used, hard corev1.ResourceList) corev1.ResourceList {
	out := corev1.ResourceList{}
	for k := range hard {
		if v, ok := used[k]; ok {
			out[k] = v.DeepCopy()
		}
	}
	return out
}

// memberSet 為帶 suite label 的 namespace 分類結果，皆依名稱排序。
type memberSet struct {
	included []string
	excluded []string
	// terminating 為帶 suite label 但正在刪除的 namespace，不發配。
	terminating []string
	created     map[string]metav1.Time
}

// memberNamespaces 將帶 suite label 且非 Terminating 的 namespace 分為納管與被排除兩組。
func (r *ProductSuiteResourceQuotaReconciler) memberNamespaces(ctx context.Context, psrq *quotav1alpha1.ProductSuiteResourceQuota) (memberSet, error) {
	var list corev1.NamespaceList
	if err := r.List(ctx, &list, client.MatchingLabels{r.SuiteLabelKey: psrq.Spec.ProductSuite}); err != nil {
		return memberSet{}, err
	}
	set := memberSet{created: map[string]metav1.Time{}}
	for _, ns := range list.Items {
		if ns.DeletionTimestamp != nil || ns.Status.Phase == corev1.NamespaceTerminating {
			set.terminating = append(set.terminating, ns.Name)
			continue
		}
		if slices.Contains(psrq.Spec.ExcludedNamespaces, ns.Name) {
			set.excluded = append(set.excluded, ns.Name)
			continue
		}
		set.included = append(set.included, ns.Name)
		set.created[ns.Name] = ns.CreationTimestamp
	}
	slices.Sort(set.included)
	slices.Sort(set.excluded)
	return set, nil
}

// deleteStaleManagedRQs 刪除屬於本 PSRQ、但所在 namespace 已不是成員的受管 RQ。
func (r *ProductSuiteResourceQuotaReconciler) deleteStaleManagedRQs(ctx context.Context, psrq *quotav1alpha1.ProductSuiteResourceQuota, members []string) error {
	var list corev1.ResourceQuotaList
	if err := r.List(ctx, &list, client.MatchingLabels{ManagedByLabel: psrq.Name}); err != nil {
		return err
	}
	for i := range list.Items {
		rq := &list.Items[i]
		if slices.Contains(members, rq.Namespace) {
			continue
		}
		if err := r.Delete(ctx, rq); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete stale managed ResourceQuota %s/%s: %w", rq.Namespace, rq.Name, err)
		}
		logf.FromContext(ctx).Info("Deleted stale ResourceQuota", "namespace", rq.Namespace, "name", rq.Name)
	}
	return nil
}

// applyManagedRQ 建立或更新受管 RQ；hard 語意相同時不寫（no-op 跳過）。
// outcome 為 WriteResult*，供 psrq_managed_rq_writes_total 計數。
func (r *ProductSuiteResourceQuotaReconciler) applyManagedRQ(ctx context.Context, psrq *quotav1alpha1.ProductSuiteResourceQuota, ns string, current *corev1.ResourceQuota, hard corev1.ResourceList) (*corev1.ResourceQuota, string, error) {
	if current != nil && sameHard(current.Spec.Hard, hard) {
		return current, WriteResultNoop, nil
	}
	rq := current
	if rq == nil {
		rq = &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: ManagedRQName}}
	} else if last, ok := r.Tracker.recorded(ns); ok && !sameHard(last, current.Spec.Hard) && r.Metrics != nil {
		// 現值不是我們最後寫入的值：有人在動受管 RQ。
		r.Metrics.CountDrift(psrq.Spec.ProductSuite)
	}
	if rq.Labels == nil {
		rq.Labels = map[string]string{}
	}
	rq.Labels[ManagedByLabel] = psrq.Name
	rq.Spec.Hard = hard
	if err := ctrl.SetControllerReference(psrq, rq, r.Scheme); err != nil {
		return nil, WriteResultError, err
	}
	if current == nil {
		if err := r.Create(ctx, rq); err != nil {
			return nil, WriteResultError, fmt.Errorf("create managed ResourceQuota in %s: %w", ns, err)
		}
		logf.FromContext(ctx).Info("Created ResourceQuota", "namespace", ns, "name", ManagedRQName)
	} else if err := r.Update(ctx, rq); err != nil {
		return nil, WriteResultError, fmt.Errorf("update managed ResourceQuota in %s: %w", ns, err)
	}
	r.Tracker.record(psrq.Name, ns, hard)
	return rq, WriteResultUpdated, nil
}

func (r *ProductSuiteResourceQuotaReconciler) countWrite(psrq *quotav1alpha1.ProductSuiteResourceQuota, result string) {
	if r.Metrics != nil {
		r.Metrics.CountWrite(psrq.Spec.ProductSuite, result)
	}
}

// sameHard 以 Quantity.Cmp 做語意比較（字面格式可能不同，見 allocator.Result）。
func sameHard(a, b corev1.ResourceList) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || av.Cmp(bv) != 0 {
			return false
		}
	}
	return true
}

// namespaceToPSRQs 將 Namespace 事件對應到需重算的 PSRQ：label 現值所屬的 suite，
// 以及該 namespace 內既有受管 RQ 的擁有者（label 被移除或換 suite 時，舊 suite 需清除）。
func (r *ProductSuiteResourceQuotaReconciler) namespaceToPSRQs(ctx context.Context, obj client.Object) []reconcile.Request {
	seen := map[string]struct{}{}
	var reqs []reconcile.Request
	add := func(name string) {
		if _, ok := seen[name]; !ok {
			seen[name] = struct{}{}
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
		}
	}

	if suite, ok := obj.GetLabels()[r.SuiteLabelKey]; ok {
		var psrqs quotav1alpha1.ProductSuiteResourceQuotaList
		if err := r.List(ctx, &psrqs); err == nil {
			for _, p := range psrqs.Items {
				if p.Spec.ProductSuite == suite {
					add(p.Name)
				}
			}
		}
	}
	var rqs corev1.ResourceQuotaList
	if err := r.List(ctx, &rqs, client.InNamespace(obj.GetName()), client.HasLabels{ManagedByLabel}); err == nil {
		for _, rq := range rqs.Items {
			add(rq.Labels[ManagedByLabel])
		}
	}
	return reqs
}

// SetupWithManager sets up the controller with the Manager.
func (r *ProductSuiteResourceQuotaReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Tracker == nil {
		r.Tracker = newWriteTracker()
	}
	// 推導層的輸入：spec 變動才重推（status 變動頻繁，不觸發）。LimitRange 無 status，全部放行。
	specOnly := builder.WithPredicates(predicate.GenerationChangedPredicate{})
	toPSRQs := handler.EnqueueRequestsFromMapFunc(r.workloadToPSRQs)
	// 全域容量不變量牽涉所有 PSRQ：node 的 allocatable 異動、任一 PSRQ 的 hard 異動都重評全體。
	allPSRQs := handler.EnqueueRequestsFromMapFunc(r.allPSRQs)

	b := ctrl.NewControllerManagedBy(mgr).
		For(&quotav1alpha1.ProductSuiteResourceQuota{}).
		Owns(&corev1.ResourceQuota{}, builder.WithPredicates(r.ownWriteFilter())).
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.namespaceToPSRQs)).
		Watches(&appsv1.Deployment{}, toPSRQs, specOnly).
		Watches(&appsv1.StatefulSet{}, toPSRQs, specOnly).
		Watches(&autoscalingv2.HorizontalPodAutoscaler{}, toPSRQs, specOnly).
		Watches(&corev1.LimitRange{}, toPSRQs).
		Watches(&corev1.Node{}, allPSRQs, builder.WithPredicates(allocatableChanged)).
		Watches(&quotav1alpha1.ProductSuiteResourceQuota{}, allPSRQs, builder.WithPredicates(hardChanged))
	if r.Keda == KedaEnabled {
		so := &unstructured.Unstructured{}
		so.SetGroupVersionKind(scaledObjectGVK)
		b = b.Watches(so, toPSRQs, specOnly)
	}
	return b.Named("productsuiteresourcequota").Complete(r)
}

func (r *ProductSuiteResourceQuotaReconciler) allPSRQs(ctx context.Context, _ client.Object) []reconcile.Request {
	var list quotav1alpha1.ProductSuiteResourceQuotaList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for _, p := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Name: p.Name}})
	}
	return reqs
}

// allocatableChanged 只放行 node 的新增、刪除與 allocatable 變動（node 狀態心跳頻繁，不觸發）。
var allocatableChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldNode, ok1 := e.ObjectOld.(*corev1.Node)
		newNode, ok2 := e.ObjectNew.(*corev1.Node)
		return !ok1 || !ok2 || !equality.Semantic.DeepEqual(oldNode.Status.Allocatable, newNode.Status.Allocatable)
	},
}

// hardChanged 放行 PSRQ 的新增、刪除與 spec.hard 變動。
var hardChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldP, ok1 := e.ObjectOld.(*quotav1alpha1.ProductSuiteResourceQuota)
		newP, ok2 := e.ObjectNew.(*quotav1alpha1.ProductSuiteResourceQuota)
		return !ok1 || !ok2 || !equality.Semantic.DeepEqual(oldP.Spec.Hard, newP.Spec.Hard)
	},
}

// workloadToPSRQs 將 namespace 內 workload 相關物件的事件對應到所屬 suite 的 PSRQ。
func (r *ProductSuiteResourceQuotaReconciler) workloadToPSRQs(ctx context.Context, obj client.Object) []reconcile.Request {
	var ns corev1.Namespace
	if err := r.Get(ctx, types.NamespacedName{Name: obj.GetNamespace()}, &ns); err != nil {
		return nil
	}
	return r.namespaceToPSRQs(ctx, &ns)
}
