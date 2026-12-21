//go:build e2e
// +build e2e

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

package e2e

import (
	"fmt"
	"os/exec"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/wys1203/productsuite-resource-quota/test/utils"
)

const (
	e2eSuite     = "E2E"
	e2ePSRQ      = "e2e-quota"
	nsA          = "psrq-e2e-a"
	nsB          = "psrq-e2e-b"
	nsC          = "psrq-e2e-c"
	exceededText = "exceeded quota"
)

func kubectlStdin(stdin string, args ...string) (string, error) {
	cmd := exec.Command("kubectl", args...)
	cmd.Stdin = strings.NewReader(stdin)
	return utils.Run(cmd)
}

func kubectl(args ...string) (string, error) { return utils.Run(exec.Command("kubectl", args...)) }

func podYAML(ns, name, cpu string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
spec:
  containers:
  - name: pause
    image: registry.k8s.io/pause:3.10
    resources:
      requests:
        cpu: %s
`, name, ns, cpu)
}

// createPod 建立 pod 並回傳 kubectl 的輸出；被 quota admission 拒絕時 err 內含 "exceeded quota"。
func createPod(ns, name, cpu string) (string, error) {
	return kubectlStdin(podYAML(ns, name, cpu), "create", "-f", "-")
}

// mustCreatePod 重試到成功：新 namespace 的 default ServiceAccount 與 quota status 都是非同步就緒的。
func mustCreatePod(ns, name, cpu string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		out, err := createPod(ns, name, cpu)
		g.Expect(err).NotTo(HaveOccurred(), out)
	}, "2m", "2s").Should(Succeed())
}

// managedHard 回傳受管 RQ 目前生效的 requests.cpu（kube 的 quota controller 回填的 status.hard）。
func managedHard(ns string) func() string {
	return func() string {
		out, _ := kubectl("get", "resourcequota", "psrq", "-n", ns, "-o", `jsonpath={.status.hard.requests\.cpu}`)
		return strings.TrimSpace(out)
	}
}

func psrqCondition(condType string) func() string {
	return func() string {
		out, _ := kubectl("get", "psrq", e2ePSRQ, "-o",
			fmt.Sprintf(`jsonpath={.status.conditions[?(@.type=="%s")].status}`, condType))
		return strings.TrimSpace(out)
	}
}

func podNames(ns string) []string {
	out, err := kubectl("get", "pods", "-n", ns, "-o", "jsonpath={.items[*].metadata.name}")
	Expect(err).NotTo(HaveOccurred())
	return strings.Fields(out)
}

// quotaEnforcementSpecs 驗證 envtest 蓋不到的路徑：kube-apiserver 的 quota admission
// 依受管 RQ 真實放行或拒絕 pod。保持最薄，其餘行為留在 envtest。
//
// 情境：suite 總額 1 CPU，b 有 300m 的 floor（以 overrides 指定，避免依賴 workload 推導）。
func quotaEnforcementSpecs() {
	BeforeAll(func() {
		for _, ns := range []string{nsA, nsB} {
			_, err := kubectl("create", "namespace", ns)
			Expect(err).NotTo(HaveOccurred())
			_, err = kubectl("label", "namespace", ns, "suite="+e2eSuite)
			Expect(err).NotTo(HaveOccurred())
		}
		_, err := kubectlStdin(fmt.Sprintf(`apiVersion: quota.wys1203.dev/v1alpha1
kind: ProductSuiteResourceQuota
metadata:
  name: %s
spec:
  productSuite: %s
  hard:
    requests.cpu: "1"
  namespaceFloors:
    overrides:
      %s:
        requests.cpu: 300m
`, e2ePSRQ, e2eSuite, nsB), "apply", "-f", "-")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = kubectl("delete", "psrq", e2ePSRQ, "--ignore-not-found")
		for _, ns := range []string{nsA, nsB, nsC} {
			_, _ = kubectl("delete", "namespace", ns, "--ignore-not-found", "--wait=false")
		}
	})

	It("受管 RQ 就位：a 可用共享池 700m，b 因 floor 預留 300m", func() {
		// hard(i) = used(i) + 未用的 floor + 池剩餘；池 = 1 − 300m = 700m。
		Eventually(managedHard(nsA)).Should(Equal("700m"))
		Eventually(managedHard(nsB)).Should(Equal("1"))
	})

	It("超過 suite 額度的 pod 被 quota admission 以 exceeded quota 拒絕", func() {
		mustCreatePod(nsA, "a1", "350m")
		mustCreatePod(nsA, "a2", "350m")
		// 池（1 − b 的 floor 300m = 700m）已被 a 用完，a 的 hard 收斂到 used。
		Eventually(managedHard(nsA)).Should(Equal("700m"))

		out, err := createPod(nsA, "a3", "350m")
		Expect(err).To(HaveOccurred())
		Expect(out).To(ContainSubstring(exceededText))
	})

	It("floor 內的擴容在池耗盡時仍成功；超過 floor 的擴容被擋", func() {
		Eventually(managedHard(nsB)).Should(Equal("300m"))

		mustCreatePod(nsB, "b1", "300m")

		out, err := createPod(nsB, "b2", "100m")
		Expect(err).To(HaveOccurred())
		Expect(out).To(ContainSubstring(exceededText))
	})

	It("suite 達到上限 → Exceeded=True，既有 pod 不被驅逐", func() {
		Eventually(psrqCondition("Exceeded")).Should(Equal("True"))
		Consistently(func() []string { return podNames(nsA) }, "10s", "2s").Should(ConsistOf("a1", "a2"))
		Expect(podNames(nsB)).To(ConsistOf("b1"))
	})

	It("帶載加入：用量計入並超額，既有 pod 存活，不得再新增", func() {
		_, err := kubectl("create", "namespace", nsC)
		Expect(err).NotTo(HaveOccurred())
		mustCreatePod(nsC, "c1", "400m") // 尚未貼 label：不受任何限制

		_, err = kubectl("label", "namespace", nsC, "suite="+e2eSuite)
		Expect(err).NotTo(HaveOccurred())

		Eventually(managedHard(nsC)).Should(Equal("400m"))
		Eventually(psrqCondition("Exceeded")).Should(Equal("True"))
		Expect(podNames(nsC)).To(ConsistOf("c1"))

		out, err := createPod(nsC, "c2", "100m")
		Expect(err).To(HaveOccurred())
		Expect(out).To(ContainSubstring(exceededText))
	})

	It("scale-from-zero：used=0 的成員在 Exceeded 期間仍可醒到 floor 之內", func() {
		// 刪掉 b1 後總用量為 a 700m + c 400m = 1.1 CPU，仍 ≥ 1 CPU，suite 維持 Exceeded。
		_, err := kubectl("delete", "pod", "b1", "-n", nsB, "--wait=true")
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() []string { return podNames(nsB) }).Should(BeEmpty())
		Eventually(psrqCondition("Exceeded")).Should(Equal("True"))
		Eventually(managedHard(nsB)).Should(Equal("300m"))

		mustCreatePod(nsB, "b-wake", "300m")
	})
}
