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

package v1alpha1

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
	"github.com/wys1203/productsuite-resource-quota/internal/capacity"
)

// denials 統計各驗證規則的拒絕次數（observability.md §3）。
var denials = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "psrq_webhook_denials_total",
	Help: "Admission denials by validation rule.",
}, []string{"rule"})

func init() { ctrlmetrics.Registry.MustRegister(denials) }

const ruleHardAllowlist = "hard_allowlist"

// ruleOf 將驗證錯誤歸類為 observability.md 定義的 rule label。
func ruleOf(e *field.Error) string {
	path := e.Field
	switch {
	case e.Type == field.ErrorTypeDuplicate:
		return "duplicate_suite"
	case strings.HasPrefix(path, "spec.excludedNamespaces"):
		return "excluded_ns"
	case strings.HasPrefix(path, "spec.namespaceFloors.overrides"):
		return "overrides_keys"
	case e.Type == field.ErrorTypeInvalid && strings.HasPrefix(e.Detail, "sum of "):
		return "cluster_capacity"
	case e.Type == field.ErrorTypeInvalid:
		return "hard_value"
	default:
		return ruleHardAllowlist
	}
}

var productsuiteresourcequotalog = logf.Log.WithName("productsuiteresourcequota-webhook")

// Options 為 webhook 的全域設定，與 controller 的同名 flag 一致（ADR-0004）。
type Options struct {
	// RequestsFactor：Σ requests.* ≤ cluster allocatable × RequestsFactor。
	RequestsFactor float64
	// LimitsFactor：Σ limits.* ≤ cluster allocatable × LimitsFactor。
	LimitsFactor float64
}

// SetupProductSuiteResourceQuotaWebhookWithManager registers the webhook for ProductSuiteResourceQuota in the manager.
func SetupProductSuiteResourceQuotaWebhookWithManager(mgr ctrl.Manager, opts Options) error {
	return ctrl.NewWebhookManagedBy(mgr, &quotav1alpha1.ProductSuiteResourceQuota{}).
		WithValidator(&ProductSuiteResourceQuotaCustomValidator{Reader: mgr.GetAPIReader(), Options: opts}).
		Complete()
}

// 只攔 PSRQ 的 CREATE/UPDATE（design.md §5）：管理操作低頻，failurePolicy: Fail。
// +kubebuilder:webhook:path=/validate-quota-wys1203-dev-v1alpha1-productsuiteresourcequota,mutating=false,failurePolicy=fail,sideEffects=None,groups=quota.wys1203.dev,resources=productsuiteresourcequotas,verbs=create;update,versions=v1alpha1,name=vproductsuiteresourcequota-v1alpha1.kb.io,admissionReviewVersions=v1
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch

// ProductSuiteResourceQuotaCustomValidator 驗證 PSRQ 的五項不變量（design.md §5）。
//
// +kubebuilder:object:generate=false
type ProductSuiteResourceQuotaCustomValidator struct {
	// Reader 讀取全 cluster 的 PSRQ 與 Node。用 uncached reader：驗證要看最新狀態，
	// 且不為低頻的管理操作建立 informer。
	Reader client.Reader
	Options
}

var storageKeyPattern = regexp.MustCompile(`^[^/]+\.storageclass\.storage\.k8s\.io/requests\.storage$`)

// ValidateCreate implements webhook.CustomValidator.
func (v *ProductSuiteResourceQuotaCustomValidator) ValidateCreate(ctx context.Context, obj *quotav1alpha1.ProductSuiteResourceQuota) (admission.Warnings, error) {
	productsuiteresourcequotalog.Info("Validating create", "name", obj.GetName())
	return nil, v.validate(ctx, obj, nil)
}

// ValidateUpdate implements webhook.CustomValidator.
func (v *ProductSuiteResourceQuotaCustomValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *quotav1alpha1.ProductSuiteResourceQuota) (admission.Warnings, error) {
	productsuiteresourcequotalog.Info("Validating update", "name", newObj.GetName())
	return nil, v.validate(ctx, newObj, oldObj)
}

// ValidateDelete implements webhook.CustomValidator. 不註冊 DELETE，保留空實作以滿足介面。
func (v *ProductSuiteResourceQuotaCustomValidator) ValidateDelete(_ context.Context, _ *quotav1alpha1.ProductSuiteResourceQuota) (admission.Warnings, error) {
	return nil, nil
}

func (v *ProductSuiteResourceQuotaCustomValidator) validate(ctx context.Context, obj, old *quotav1alpha1.ProductSuiteResourceQuota) error {
	errs := validateStatic(obj)

	if len(errs) == 0 {
		others, err := v.otherPSRQs(ctx, obj.Name)
		if err != nil {
			return apierrors.NewInternalError(err)
		}
		errs = append(errs, validateUnique(obj, others)...)

		// hard 沒變的 UPDATE 不重驗容量：node 縮水後，與容量無關的編輯（例如調整排除清單）不該被擋；
		// 超額狀態由 controller 的 ClusterOvercommitted condition 告警。
		if old == nil || !hardEqual(old.Spec.Hard, obj.Spec.Hard) {
			capErrs, err := v.validateCapacity(ctx, obj, others)
			if err != nil {
				return apierrors.NewInternalError(err)
			}
			errs = append(errs, capErrs...)
		}
	}
	if len(errs) == 0 {
		return nil
	}
	for _, e := range errs {
		denials.WithLabelValues(ruleOf(e)).Inc()
	}
	return apierrors.NewInvalid(quotav1alpha1.GroupVersion.WithKind("ProductSuiteResourceQuota").GroupKind(), obj.Name, errs)
}

// validateStatic 驗證不需讀取 cluster 狀態的規則：hard 白名單與值域、overrides key、excludedNamespaces 名稱。
func validateStatic(obj *quotav1alpha1.ProductSuiteResourceQuota) field.ErrorList {
	var errs field.ErrorList
	hardPath := field.NewPath("spec", "hard")

	if len(obj.Spec.Hard) == 0 {
		errs = append(errs, field.Required(hardPath, "at least one resource must be listed"))
	}
	for _, k := range sortedKeys(obj.Spec.Hard) {
		q := obj.Spec.Hard[k]
		if !allowedKey(k) {
			errs = append(errs, field.NotSupported(hardPath.Key(string(k)), string(k), allowedKeyHints()))
			continue
		}
		if q.Sign() < 0 {
			errs = append(errs, field.Invalid(hardPath.Key(string(k)), q.String(), "must be >= 0 (0 disables the resource; omit the key to leave it unmanaged)"))
		}
	}

	if nf := obj.Spec.NamespaceFloors; nf != nil {
		ovPath := field.NewPath("spec", "namespaceFloors", "overrides")
		for _, ns := range sortedNamespaces(nf.Overrides) {
			for _, k := range sortedKeys(nf.Overrides[ns]) {
				q := nf.Overrides[ns][k]
				p := ovPath.Key(ns).Key(string(k))
				if _, ok := obj.Spec.Hard[k]; !ok {
					errs = append(errs, field.Invalid(p, string(k), "key must also be listed in spec.hard"))
				} else if q.Sign() < 0 {
					errs = append(errs, field.Invalid(p, q.String(), "must be >= 0"))
				}
			}
		}
	}

	for i, ns := range obj.Spec.ExcludedNamespaces {
		for _, msg := range validation.IsDNS1123Label(ns) {
			errs = append(errs, field.Invalid(field.NewPath("spec", "excludedNamespaces").Index(i), ns, msg))
		}
	}
	return errs
}

// validateUnique 確保一個 suite 只有一個 PSRQ。
func validateUnique(obj *quotav1alpha1.ProductSuiteResourceQuota, others []quotav1alpha1.ProductSuiteResourceQuota) field.ErrorList {
	for _, o := range others {
		if o.Spec.ProductSuite == obj.Spec.ProductSuite {
			return field.ErrorList{field.Duplicate(field.NewPath("spec", "productSuite"),
				fmt.Sprintf("%s (already bound by ProductSuiteResourceQuota %q)", obj.Spec.ProductSuite, o.Name))}
		}
	}
	return nil
}

// validateCapacity 以「本次異動後的全體 PSRQ 總和」對照當前 Σ(node allocatable)（ADR-0004）。
// 計算與 controller 的 ClusterOvercommitted 共用 internal/capacity。
func (v *ProductSuiteResourceQuotaCustomValidator) validateCapacity(ctx context.Context, obj *quotav1alpha1.ProductSuiteResourceQuota, others []quotav1alpha1.ProductSuiteResourceQuota) (field.ErrorList, error) {
	var nodes corev1.NodeList
	if err := v.Reader.List(ctx, &nodes); err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	hards := []corev1.ResourceList{obj.Spec.Hard}
	for _, o := range others {
		hards = append(hards, o.Spec.Hard)
	}

	var errs field.ErrorList
	for _, viol := range capacity.Check(hards, capacity.Allocatable(nodes.Items), v.RequestsFactor, v.LimitsFactor) {
		// 只回報本 CR 有列出的 key；其他 PSRQ 已存在的超額不是這次寫入造成的。
		q, ok := obj.Spec.Hard[viol.Key]
		if !ok {
			continue
		}
		errs = append(errs, field.Invalid(field.NewPath("spec", "hard").Key(string(viol.Key)), q.String(), viol.Message()))
	}
	return errs, nil
}

func (v *ProductSuiteResourceQuotaCustomValidator) otherPSRQs(ctx context.Context, self string) ([]quotav1alpha1.ProductSuiteResourceQuota, error) {
	var list quotav1alpha1.ProductSuiteResourceQuotaList
	if err := v.Reader.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("list ProductSuiteResourceQuotas: %w", err)
	}
	out := list.Items[:0:0]
	for _, p := range list.Items {
		if p.Name != self {
			out = append(out, p)
		}
	}
	return out, nil
}

func allowedKey(k corev1.ResourceName) bool {
	if capacity.Tracked(k) {
		return true
	}
	return storageKeyPattern.MatchString(string(k))
}

func allowedKeyHints() []string {
	return []string{"requests.cpu", "limits.cpu", "requests.memory", "limits.memory", "<storageclass>.storageclass.storage.k8s.io/requests.storage"}
}

func hardEqual(a, b corev1.ResourceList) bool {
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

func sortedKeys(l corev1.ResourceList) []corev1.ResourceName {
	keys := make([]corev1.ResourceName, 0, len(l))
	for k := range l {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func sortedNamespaces(m map[string]corev1.ResourceList) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
