package v1alpha1

import (
	"testing"

	"k8s.io/apimachinery/pkg/util/validation/field"
)

func TestRuleOf(t *testing.T) {
	hard := field.NewPath("spec", "hard")
	tests := []struct {
		name string
		err  *field.Error
		want string
	}{
		{"重複 suite", field.Duplicate(field.NewPath("spec", "productSuite"), "x"), "duplicate_suite"},
		{"key 不在白名單", field.NotSupported(hard.Key("pods"), "pods", []string{"requests.cpu"}), ruleHardAllowlist},
		{"空 hard", field.Required(hard, "x"), ruleHardAllowlist},
		{"負值", field.Invalid(hard.Key("requests.cpu"), "-1", "must be >= 0"), "hard_value"},
		{"容量", field.Invalid(hard.Key("requests.cpu"), "9", "sum of requests.cpu across all PSRQs is 9"), "cluster_capacity"},
		{"overrides key", field.Invalid(field.NewPath("spec", "namespaceFloors", "overrides").Key("a").Key("requests.cpu"), "k", "x"), "overrides_keys"},
		{"排除 ns", field.Invalid(field.NewPath("spec", "excludedNamespaces").Index(0), "X", "x"), "excluded_ns"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ruleOf(tt.err); got != tt.want {
				t.Errorf("ruleOf = %s, want %s", got, tt.want)
			}
		})
	}
}
