package floors

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
)

const gi2 = "2Gi"

var (
	cpu = corev1.ResourceRequestsCPU
	mem = corev1.ResourceRequestsMemory
)

func q(s string) resource.Quantity { return resource.MustParse(s) }

func rl(kv ...string) corev1.ResourceList {
	l := corev1.ResourceList{}
	for i := 0; i < len(kv); i += 2 {
		l[corev1.ResourceName(kv[i])] = q(kv[i+1])
	}
	return l
}

func i32(v int32) *int32 { return &v }

func podSpec(requests corev1.ResourceList) corev1.PodSpec {
	return corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Resources: corev1.ResourceRequirements{Requests: requests}}}}
}

func deployment(name string, replicas int32, surge *intstr.IntOrString, requests corev1.ResourceList) appsv1.Deployment {
	d := appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name}}
	d.Spec.Replicas = i32(replicas)
	d.Spec.Template.Spec = podSpec(requests)
	if surge != nil {
		d.Spec.Strategy = appsv1.DeploymentStrategy{
			Type:          appsv1.RollingUpdateDeploymentStrategyType,
			RollingUpdate: &appsv1.RollingUpdateDeployment{MaxSurge: surge},
		}
	}
	return d
}

func hpa(target string, kind string, min *int32) autoscalingv2.HorizontalPodAutoscaler {
	h := autoscalingv2.HorizontalPodAutoscaler{}
	h.Spec.ScaleTargetRef = autoscalingv2.CrossVersionObjectReference{Kind: kind, Name: target}
	h.Spec.MinReplicas = min
	return h
}

func cmp(t *testing.T, label string, got corev1.ResourceList, key corev1.ResourceName, want string) {
	t.Helper()
	g := got[key]
	w := q(want)
	if g.Cmp(w) != 0 {
		t.Errorf("%s %s = %s, want %s", label, key, g.String(), want)
	}
}

func TestDerive(t *testing.T) {
	one := intstr.FromInt32(1)
	keys := []corev1.ResourceName{cpu, mem}

	tests := []struct {
		name         string
		in           Inputs
		wantCPU      string
		wantMem      string
		wantDegraded []string
	}{
		{
			name:    "無 autoscaler 取 replicas，含預設 25% surge（ceil）",
			in:      Inputs{Deployments: []appsv1.Deployment{deployment("a", 4, nil, rl("cpu", "1", "memory", "1Gi"))}},
			wantCPU: "5", wantMem: "5Gi", // 4 + ceil(4×25%)=1
		},
		{
			name:    "HPA minReplicas 取代 replicas",
			in:      Inputs{Deployments: []appsv1.Deployment{deployment("a", 10, &one, rl("cpu", "1", "memory", "1Gi"))}, HPAs: []autoscalingv2.HorizontalPodAutoscaler{hpa("a", "Deployment", i32(2))}},
			wantCPU: "3", wantMem: "3Gi", // 2 + 1
		},
		{
			name: "ScaledObject minReplicaCount 取代 HPA",
			in: Inputs{
				Deployments:   []appsv1.Deployment{deployment("a", 10, &one, rl("cpu", "1", "memory", "1Gi"))},
				HPAs:          []autoscalingv2.HorizontalPodAutoscaler{hpa("a", "Deployment", i32(2))},
				ScaledObjects: []ScaledObject{{TargetName: "a", MinReplicaCount: i32(5)}},
			},
			wantCPU: "6", wantMem: "6Gi",
		},
		{
			name: "minReplicaCount: 0 以 1 計（scale-from-zero 不可鎖死）",
			in: Inputs{
				Deployments:   []appsv1.Deployment{deployment("a", 3, &one, rl("cpu", "1", "memory", "1Gi"))},
				ScaledObjects: []ScaledObject{{TargetName: "a", MinReplicaCount: i32(0)}},
			},
			wantCPU: "2", wantMem: gi2,
		},
		{
			name: "ScaledObject 未設 minReplicaCount 依 KEDA 預設 0，同樣以 1 計",
			in: Inputs{
				Deployments:   []appsv1.Deployment{deployment("a", 3, &one, rl("cpu", "1", "memory", "1Gi"))},
				ScaledObjects: []ScaledObject{{TargetName: "a"}},
			},
			wantCPU: "2", wantMem: gi2,
		},
		{
			name: "StatefulSet 無 surge",
			in: Inputs{StatefulSets: []appsv1.StatefulSet{func() appsv1.StatefulSet {
				s := appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "s"}}
				s.Spec.Replicas = i32(3)
				s.Spec.Template.Spec = podSpec(rl("cpu", "2", "memory", "1Gi"))
				return s
			}()}},
			wantCPU: "6", wantMem: "3Gi",
		},
		{
			name: "Recreate 策略無 surge",
			in: Inputs{Deployments: []appsv1.Deployment{func() appsv1.Deployment {
				d := deployment("a", 4, nil, rl("cpu", "1", "memory", "1Gi"))
				d.Spec.Strategy.Type = appsv1.RecreateDeploymentStrategyType
				return d
			}()}},
			wantCPU: "4", wantMem: "4Gi",
		},
		{
			name:    "replicas 為 0 且無 autoscaler 得 0",
			in:      Inputs{Deployments: []appsv1.Deployment{deployment("a", 0, nil, rl("cpu", "1", "memory", "1Gi"))}},
			wantCPU: "0", wantMem: "0",
		},
		{
			name: "未宣告 requests 回落 LimitRange 預設值",
			in: Inputs{
				Deployments: []appsv1.Deployment{deployment("a", 2, &one, nil)},
				Defaults:    Defaults{Request: rl("cpu", "500m", "memory", "256Mi")},
			},
			wantCPU: "1500m", wantMem: "768Mi",
		},
		{
			name:         "未宣告 requests 且無 LimitRange → 降級",
			in:           Inputs{Deployments: []appsv1.Deployment{deployment("a", 2, &one, nil)}},
			wantCPU:      "0",
			wantMem:      "0",
			wantDegraded: []string{ReasonLimitRangeMissing},
		},
		{
			name: "只有 limits 時 requests 取 limits（K8s 預設）",
			in: Inputs{Deployments: []appsv1.Deployment{func() appsv1.Deployment {
				d := deployment("a", 1, &one, nil)
				d.Spec.Template.Spec.Containers[0].Resources.Limits = rl("cpu", "2", "memory", "1Gi")
				return d
			}()}},
			wantCPU: "4", wantMem: gi2,
		},
		{
			name: "多 workload 與多 container 加總；init container 取 max",
			in: Inputs{Deployments: []appsv1.Deployment{func() appsv1.Deployment {
				d := deployment("a", 1, &one, rl("cpu", "1", "memory", "1Gi"))
				d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: "side", Resources: corev1.ResourceRequirements{Requests: rl("cpu", "1", "memory", "1Gi")}})
				d.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "i", Resources: corev1.ResourceRequirements{Requests: rl("cpu", "5", "memory", "1Gi")}}}
				return d
			}(), deployment("b", 1, &one, rl("cpu", "1", "memory", "1Gi"))}},
			wantCPU: "12", wantMem: "6Gi", // a: max(2,5)=5 × 2；b: 1 × 2
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Derive(tt.in, keys)
			cmp(t, "demand", got.Demand, cpu, tt.wantCPU)
			cmp(t, "demand", got.Demand, mem, tt.wantMem)
			if len(got.Degraded) != len(tt.wantDegraded) || (len(got.Degraded) > 0 && got.Degraded[0] != tt.wantDegraded[0]) {
				t.Errorf("degraded = %v, want %v", got.Degraded, tt.wantDegraded)
			}
		})
	}
}

func TestDeriveBaselineExcludesSurge(t *testing.T) {
	one := intstr.FromInt32(1)
	got := Derive(Inputs{
		Deployments:   []appsv1.Deployment{deployment("a", 4, &one, rl("cpu", "1", "memory", "1Gi"))},
		HPAs:          []autoscalingv2.HorizontalPodAutoscaler{hpa("a", "Deployment", i32(2))},
		ScaledObjects: nil,
	}, []corev1.ResourceName{cpu, mem})
	cmp(t, "baseline", got.Baseline, cpu, "2") // minReplicas 2，不含 surge
	cmp(t, "baseline", got.Baseline, mem, gi2)
	cmp(t, "demand", got.Demand, cpu, "3") // 2 + 1 surge
}

func TestDeriveLimits(t *testing.T) {
	one := intstr.FromInt32(1)
	d := deployment("a", 2, &one, rl("cpu", "1"))
	d.Spec.Template.Spec.Containers[0].Resources.Limits = rl("cpu", "2")
	got := Derive(Inputs{Deployments: []appsv1.Deployment{d}}, []corev1.ResourceName{corev1.ResourceLimitsCPU})
	cmp(t, "demand", got.Demand, corev1.ResourceLimitsCPU, "6") // (2+1) × 2

	noLimit := Derive(Inputs{Deployments: []appsv1.Deployment{deployment("a", 2, &one, rl("cpu", "1"))}}, []corev1.ResourceName{corev1.ResourceLimitsCPU})
	if len(noLimit.Degraded) != 1 || noLimit.Degraded[0] != ReasonLimitRangeMissing {
		t.Errorf("degraded = %v, want [%s]", noLimit.Degraded, ReasonLimitRangeMissing)
	}
}

func TestDeriveSkipsUnderivableKeys(t *testing.T) {
	got := Derive(Inputs{}, []corev1.ResourceName{"fast.storageclass.storage.k8s.io/requests.storage", cpu})
	if _, ok := got.Demand["fast.storageclass.storage.k8s.io/requests.storage"]; ok {
		t.Error("storage key must not be derived")
	}
	if _, ok := got.Demand[cpu]; !ok {
		t.Error("cpu key must be present even when 0")
	}
}

func TestLimitDefaultsDeterministic(t *testing.T) {
	lr := func(name, c string) corev1.LimitRange {
		return corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{Type: corev1.LimitTypeContainer, DefaultRequest: rl("cpu", c)}}}}
	}
	a := LimitDefaults([]corev1.LimitRange{lr("b", "2"), lr("a", "1")})
	b := LimitDefaults([]corev1.LimitRange{lr("a", "1"), lr("b", "2")})
	cmp(t, "a", a.Request, corev1.ResourceCPU, "1")
	cmp(t, "b", b.Request, corev1.ResourceCPU, "1")
}

func claim(ns string, demand, prev string) Claim {
	c := Claim{Namespace: ns, Demand: rl("requests.cpu", demand), Prev: corev1.ResourceList{}}
	if prev != "" {
		c.Prev = rl("requests.cpu", prev)
	}
	return c
}

func open() map[corev1.ResourceName]bool { return map[corev1.ResourceName]bool{cpu: true} }

func TestAllocateGates(t *testing.T) {
	hard := rl("requests.cpu", "10") // 預算 = 10 × 0.8 = 8
	tests := []struct {
		name         string
		hard         corev1.ResourceList
		claims       []Claim
		pressureOpen map[corev1.ResourceName]bool
		want         map[string]string // ns → granted cpu
		wantReason   map[string]string
	}{
		{
			name:         "壓力放行且預算足夠：全數授予",
			hard:         hard,
			claims:       []Claim{claim("a", "3", ""), claim("b", "4", "")},
			pressureOpen: open(),
			want:         map[string]string{"a": "3", "b": "4"},
			wantReason:   map[string]string{"a": quotav1alpha1.FloorReasonSatisfied, "b": quotav1alpha1.FloorReasonSatisfied},
		},
		{
			name:         "預算不足：FIFO 部分授予，後者不滿足",
			hard:         hard,
			claims:       []Claim{claim("a", "6", ""), claim("b", "5", "")},
			pressureOpen: open(),
			want:         map[string]string{"a": "6", "b": "2"},
			wantReason:   map[string]string{"a": quotav1alpha1.FloorReasonSatisfied, "b": quotav1alpha1.FloorReasonBudgetLimited},
		},
		{
			name:         "壓力閘門關閉：擋上調",
			hard:         hard,
			claims:       []Claim{claim("a", "6", "2")},
			pressureOpen: map[corev1.ResourceName]bool{cpu: false},
			want:         map[string]string{"a": "2"},
			wantReason:   map[string]string{"a": quotav1alpha1.FloorReasonPressureHeld},
		},
		{
			name:         "壓力閘門關閉：放行下調",
			hard:         hard,
			claims:       []Claim{claim("a", "1", "5")},
			pressureOpen: map[corev1.ResourceName]bool{cpu: false},
			want:         map[string]string{"a": "1"},
			wantReason:   map[string]string{"a": quotav1alpha1.FloorReasonSatisfied},
		},
		{
			name:         "他人縮編釋出預算後自動補齊未滿足者",
			hard:         hard,
			claims:       []Claim{claim("a", "2", "6"), claim("b", "5", "2")}, // a 縮到 2，b 先前只拿到 2
			pressureOpen: open(),
			want:         map[string]string{"a": "2", "b": "5"},
			wantReason:   map[string]string{"a": quotav1alpha1.FloorReasonSatisfied, "b": quotav1alpha1.FloorReasonSatisfied},
		},
		{
			name:         "已授予不因他人新增需求而縮水",
			hard:         hard,
			claims:       []Claim{claim("a", "6", "6"), claim("b", "9", "")},
			pressureOpen: open(),
			want:         map[string]string{"a": "6", "b": "2"},
			wantReason:   map[string]string{"a": quotav1alpha1.FloorReasonSatisfied, "b": quotav1alpha1.FloorReasonBudgetLimited},
		},
		{
			name:         "hard 調降使預算低於已授予：既有授予不縮（grandfathering）",
			hard:         rl("requests.cpu", "5"), // 預算 4，但 a 已有 6
			claims:       []Claim{claim("a", "6", "6"), claim("b", "1", "")},
			pressureOpen: open(),
			want:         map[string]string{"a": "6", "b": "0"},
			wantReason:   map[string]string{"a": quotav1alpha1.FloorReasonSatisfied, "b": quotav1alpha1.FloorReasonBudgetLimited},
		},
		{
			name:         "禁用資源不變量：hard=0 時不論 demand 或 prev，granted 恆為 0",
			hard:         rl("requests.cpu", "0"),
			claims:       []Claim{claim("a", "5", "3"), claim("b", "2", "")},
			pressureOpen: open(),
			want:         map[string]string{"a": "0", "b": "0"},
			wantReason:   map[string]string{"a": quotav1alpha1.FloorReasonBudgetLimited, "b": quotav1alpha1.FloorReasonBudgetLimited},
		},
		{
			name:         "不在 hard 內的資源被忽略",
			hard:         rl("requests.memory", "10Gi"),
			claims:       []Claim{claim("a", "5", "")},
			pressureOpen: open(),
			want:         map[string]string{"a": "0"},
			wantReason:   map[string]string{"a": quotav1alpha1.FloorReasonSatisfied},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Allocate(GrantInput{Hard: tt.hard, FloorRatio: 0.8, Claims: tt.claims, PressureOpen: tt.pressureOpen})
			for ns, want := range tt.want {
				cmp(t, ns+" granted", got[ns].Granted, cpu, want)
				if got[ns].Reason != tt.wantReason[ns] {
					t.Errorf("%s reason = %s, want %s", ns, got[ns].Reason, tt.wantReason[ns])
				}
			}
		})
	}
}

func TestAllocateDeterministic(t *testing.T) {
	in := GrantInput{Hard: rl("requests.cpu", "10"), FloorRatio: 0.8, PressureOpen: open(),
		Claims: []Claim{claim("a", "6", ""), claim("b", "5", ""), claim("c", "5", "")}}
	first := Allocate(in)
	for i := range 20 {
		got := Allocate(in)
		for ns := range first {
			g, w := got[ns].Granted[cpu], first[ns].Granted[cpu]
			if g.Cmp(w) != 0 {
				t.Fatalf("run %d: %s granted %s, first run %s", i, ns, g.String(), w.String())
			}
		}
	}
}
