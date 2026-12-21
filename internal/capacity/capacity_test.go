package capacity

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

const reqCPU = "requests.cpu"

func rl(kv ...string) corev1.ResourceList {
	l := corev1.ResourceList{}
	for i := 0; i < len(kv); i += 2 {
		l[corev1.ResourceName(kv[i])] = resource.MustParse(kv[i+1])
	}
	return l
}

func node(cpu, mem string) corev1.Node {
	return corev1.Node{Status: corev1.NodeStatus{Allocatable: rl("cpu", cpu, "memory", mem)}}
}

func TestAllocatableSumsNodes(t *testing.T) {
	got := Allocatable([]corev1.Node{node("4", "8Gi"), node("6", "8Gi")})
	if got[corev1.ResourceCPU] != 10_000 {
		t.Errorf("cpu = %d milli, want 10000", got[corev1.ResourceCPU])
	}
}

func TestCheck(t *testing.T) {
	alloc := Allocatable([]corev1.Node{node("10", "10Gi")})
	tests := []struct {
		name     string
		hards    []corev1.ResourceList
		req, lim float64
		want     []corev1.ResourceName
	}{
		{"剛好等於上限允許", []corev1.ResourceList{rl(reqCPU, "6"), rl(reqCPU, "4")}, 1, 2, nil},
		{"requests 超過", []corev1.ResourceList{rl(reqCPU, "6"), rl(reqCPU, "5")}, 1, 2, []corev1.ResourceName{reqCPU}},
		{"requestsFactor < 1 收緊上限", []corev1.ResourceList{rl(reqCPU, "6")}, 0.5, 2, []corev1.ResourceName{reqCPU}},
		{"limits 依 limitsFactor", []corev1.ResourceList{rl("limits.cpu", "20")}, 1, 2, nil},
		{"limits 超過", []corev1.ResourceList{rl("limits.cpu", "21")}, 1, 2, []corev1.ResourceName{"limits.cpu"}},
		{"storage 不檢查", []corev1.ResourceList{rl("fast.storageclass.storage.k8s.io/requests.storage", "999Ti")}, 1, 2, nil},
		{"多個違規依 key 排序", []corev1.ResourceList{rl("requests.memory", "11Gi", reqCPU, "11")}, 1, 2, []corev1.ResourceName{reqCPU, "requests.memory"}},
		{"hard 為 0 不違規", []corev1.ResourceList{rl(reqCPU, "0")}, 1, 2, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Check(tt.hards, alloc, tt.req, tt.lim)
			if len(got) != len(tt.want) {
				t.Fatalf("violations = %v, want keys %v", got, tt.want)
			}
			for i, v := range got {
				if v.Key != tt.want[i] {
					t.Errorf("violation[%d] = %s, want %s", i, v.Key, tt.want[i])
				}
			}
		})
	}
}

func TestMessageHasSumAndLimit(t *testing.T) {
	alloc := Allocatable([]corev1.Node{node("10", "10Gi")})
	v := Check([]corev1.ResourceList{rl(reqCPU, "12")}, alloc, 1, 2)[0]
	for _, want := range []string{reqCPU, "12", "10"} {
		if !strings.Contains(v.Message(), want) {
			t.Errorf("message %q lacks %q", v.Message(), want)
		}
	}
}

func TestNoNodesMeansEverythingViolates(t *testing.T) {
	if got := Check([]corev1.ResourceList{rl(reqCPU, "1")}, Allocatable(nil), 1, 2); len(got) != 1 {
		t.Errorf("violations = %v, want 1", got)
	}
}
