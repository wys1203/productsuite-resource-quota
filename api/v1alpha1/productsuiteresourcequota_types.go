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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Condition types reported in ProductSuiteResourceQuotaStatus.Conditions.
const (
	// ConditionReady：reconcile 正常、受管 RQ 已同步。
	ConditionReady = "Ready"
	// ConditionExceeded：至少一項資源 totalUsed > 0 且 totalUsed ≥ hard——超過 floor 的
	// 新消耗已凍結；低於 floor 的成員仍可長到 floor（floor 優先，ADR-0011）。
	// totalUsed > 0 一項排除的是「hard: 0 禁用資源且無人使用」這唯一一種「條件成立但
	// 無事可處置」的組合；hard: 0 而有用量仍照常標記（design.md §9）。
	ConditionExceeded = "Exceeded"
	// ConditionClusterOvercommitted：全域容量不變量目前被打破（通常因 node 縮水）。
	ConditionClusterOvercommitted = "ClusterOvercommitted"
	// ConditionFloorBudgetExhausted：預算閘門用罄——至少一個成員 namespace 的
	// floor 需求（demand）大於實際授予（granted），逐 ns 缺口見
	// status.floorsByNamespace（ADR-0012、ADR-0015）。
	ConditionFloorBudgetExhausted = "FloorBudgetExhausted"
)

// FloorMode 決定 floor 數值的來源。
// +kubebuilder:validation:Enum=Derived
type FloorMode string

const (
	// FloorModeDerived：floor 由 controller 從成員 namespace 的 workload 宣告推導
	// （baseline × pod requests，含滾動更新 surge），不由人填值。目前唯一模式。
	FloorModeDerived FloorMode = "Derived"
)

// FloorReason 說明 granted 未達 demand 的原因。
const (
	// FloorReasonSatisfied：需求已完全滿足。
	FloorReasonSatisfied = "Satisfied"
	// FloorReasonBudgetLimited：受預算閘門（Σfloors ≤ hard × floorRatio）限制。
	FloorReasonBudgetLimited = "FloorBudgetLimited"
	// FloorReasonPressureHeld：受壓力閘門限制——池剩餘為 0 或 suite 處於 Exceeded，
	// 上調暫緩，壓力解除即放行。
	FloorReasonPressureHeld = "FloorPressureHeld"
	// FloorReasonDerivationDegraded：推導層降級（ScaledObject 不可讀、成員 ns 缺
	// LimitRange 等），推導值可能低估，須併同 event 與告警判讀。
	FloorReasonDerivationDegraded = "FloorDerivationDegraded"
)

// NamespaceFloors 設定成員 namespace 保證底額（floor）的來源：任何時刻受管 RQ 的
// hard ≥ floor，保障 HPA/KEDA 的 scale-up 空間（ADR-0009）。
//
// floor 的「數值」不由人填——controller 從 workload 宣告推導（ADR-0015），
// 生效值見 status.floorsByNamespace。本結構只設定推導模式與人工例外。
type NamespaceFloors struct {
	// mode 為 floor 的來源模式，目前唯一值為 Derived。
	// +kubebuilder:default=Derived
	// +optional
	Mode FloorMode `json:"mode,omitempty"`

	// overrides 為人工例外出口：推導看不見的需求（有 deadline 的批次、尚未部署的
	// 待上線容量、維護中暫時縮編的服務、推導高估的測試型 workload）以此逐 namespace
	// 指定，可雙向調整。key 為 namespace 名稱，資源 key 必須是 hard 中存在的 key。
	// 列名但尚未加入 suite 的 namespace 不預留共享池空間（ADR-0011）。
	// +optional
	Overrides map[string]corev1.ResourceList `json:"overrides,omitempty"`
}

// NamespaceFloorStatus 為單一成員 namespace 的 floor 授予紀錄。
type NamespaceFloorStatus struct {
	// granted 為目前生效的 floor——發配公式（design.md §6.2）中的 floor(i)。
	// 只隨該 namespace 自己的宣告變動，不因其他成員的動作而縮水（ADR-0012）。
	// +optional
	Granted corev1.ResourceList `json:"granted,omitempty"`

	// demand 為從 workload 宣告推導出的 floor 需求（design.md §6.1）。
	// demand 與 granted 背離即為未滿足需求，觸發 FloorDemandUnmet 告警。
	// +optional
	Demand corev1.ResourceList `json:"demand,omitempty"`

	// reason 說明 granted 未達 demand 的原因（見 FloorReason* 常數）。
	// +optional
	Reason string `json:"reason,omitempty"`
}

// ProductSuiteResourceQuotaSpec defines the desired state of ProductSuiteResourceQuota
type ProductSuiteResourceQuotaSpec struct {
	// productSuite 與 namespace label（預設 key `suite`）的值完全一致（大小寫敏感）。
	// 全 cluster 唯一（webhook 驗證）。
	// +kubebuilder:validation:MinLength=1
	// +required
	ProductSuite string `json:"productSuite"`

	// hard 為整個 suite 的資源總額，key 沿用原生 ResourceQuota 命名
	// （webhook 以白名單驗證，含非空檢查）。
	// +required
	Hard corev1.ResourceList `json:"hard"`

	// namespaceFloors 設定保證底額的推導模式與人工例外。省略時等同 mode: Derived
	// 且無 overrides——floor 仍會被推導，未部署持續副本的 namespace 得 0（純共享池）。
	// +optional
	NamespaceFloors *NamespaceFloors `json:"namespaceFloors,omitempty"`

	// excludedNamespaces 列名的 namespace 即使帶有 suite label 也完全置身事外：
	// 不建受管 RQ、用量不計入 suite 總量（ADR-0010）。
	// +optional
	// +listType=set
	ExcludedNamespaces []string `json:"excludedNamespaces,omitempty"`
}

// ProductSuiteResourceQuotaStatus defines the observed state of ProductSuiteResourceQuota.
type ProductSuiteResourceQuotaStatus struct {
	// observedGeneration 為最近一次 reconcile 所觀察到的 spec generation。
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// namespaces 為目前納管的成員 namespace。
	// +optional
	// +listType=set
	Namespaces []string `json:"namespaces,omitempty"`

	// excludedNamespaces 為帶有 suite label 但被 spec.excludedNamespaces 排除的
	// namespace（可見性）。
	// +optional
	// +listType=set
	ExcludedNamespaces []string `json:"excludedNamespaces,omitempty"`

	// totalUsed 為全 suite 加總用量（逐資源）。
	// +optional
	TotalUsed corev1.ResourceList `json:"totalUsed,omitempty"`

	// usedByNamespace 為逐成員 namespace 的用量。
	// +optional
	UsedByNamespace map[string]corev1.ResourceList `json:"usedByNamespace,omitempty"`

	// floorsByNamespace 為逐成員 namespace 的 floor 授予紀錄（granted / demand /
	// reason）。floor 是推導出來的結果，依 K8s 慣例置於 status；此欄位同時承載
	// ADR-0012 要求的授予紀錄，controller 重啟後承諾不漂移。
	// +optional
	FloorsByNamespace map[string]NamespaceFloorStatus `json:"floorsByNamespace,omitempty"`

	// conditions：Ready / Exceeded / ClusterOvercommitted / FloorBudgetExhausted
	// （見常數定義）。
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=psrq
// +kubebuilder:printcolumn:name="Suite",type=string,JSONPath=`.spec.productSuite`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Exceeded",type=string,JSONPath=`.status.conditions[?(@.type=="Exceeded")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ProductSuiteResourceQuota is the Schema for the productsuiteresourcequotas API
type ProductSuiteResourceQuota struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ProductSuiteResourceQuota
	// +required
	Spec ProductSuiteResourceQuotaSpec `json:"spec"`

	// status defines the observed state of ProductSuiteResourceQuota
	// +optional
	Status ProductSuiteResourceQuotaStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ProductSuiteResourceQuotaList contains a list of ProductSuiteResourceQuota
type ProductSuiteResourceQuotaList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ProductSuiteResourceQuota `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ProductSuiteResourceQuota{}, &ProductSuiteResourceQuotaList{})
		return nil
	})
}
