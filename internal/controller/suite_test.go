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
	"os"
	"path/filepath"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	quotav1alpha1 "github.com/wys1203/productsuite-resource-quota/api/v1alpha1"
	"github.com/wys1203/productsuite-resource-quota/internal/metrics"
	// +kubebuilder:scaffold:imports
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

const testSuiteLabelKey = "suite"

var testRecorder events.EventRecorder

var (
	ctx       context.Context
	cancel    context.CancelFunc
	testEnv   *envtest.Environment
	cfg       *rest.Config
	k8sClient client.Client
)

func TestControllers(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "Controller Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))
	// 預設 1s 在冷啟動的 informer 同步下偏緊；各案例的斷言等待共用較寬的上限。
	SetDefaultEventuallyTimeout(10 * time.Second)

	ctx, cancel = context.WithCancel(context.TODO())

	var err error
	err = quotav1alpha1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	// +kubebuilder:scaffold:scheme

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		CRDs:                  []*apiextensionsv1.CustomResourceDefinition{fakeScaledObjectCRD()},
	}

	// Retrieve the first found binary directory to allow running tests from IDEs
	if getFirstFoundEnvTestBinaryDir() != "" {
		testEnv.BinaryAssetsDirectory = getFirstFoundEnvTestBinaryDir()
	}

	// cfg is defined in this file globally.
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	By("creating a baseline node with ample allocatable")
	setNodeAllocatable("baseline-node", "1000", "1000Gi")

	By("starting the manager with the reconciler")
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme.Scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	Expect(err).NotTo(HaveOccurred())
	Expect((&ProductSuiteResourceQuotaReconciler{
		Client:         mgr.GetClient(),
		Scheme:         mgr.GetScheme(),
		SuiteLabelKey:  testSuiteLabelKey,
		RequestsFactor: 1.0,
		LimitsFactor:   2.0,
		FloorRatio:     0.8,
		Keda:           KedaEnabled,
		APIReader:      mgr.GetAPIReader(),
		Metrics:        testCollector(mgr),
		Settings:       testSettings,
		Recorder:       mgr.GetEventRecorder("test"),
	}).SetupWithManager(mgr)).To(Succeed())
	testRecorder = mgr.GetEventRecorder("test")
	go func() {
		defer GinkgoRecover()
		Expect(mgr.Start(ctx)).To(Succeed())
	}()
})

var _ = AfterSuite(func() {
	By("tearing down the test environment")
	cancel()
	Eventually(func() error {
		return testEnv.Stop()
	}, time.Minute, time.Second).Should(Succeed())
})

// getFirstFoundEnvTestBinaryDir locates the first binary in the specified path.
// ENVTEST-based tests depend on specific binaries, usually located in paths set by
// controller-runtime. When running tests directly (e.g., via an IDE) without using
// Makefile targets, the 'BinaryAssetsDirectory' must be explicitly configured.
//
// This function streamlines the process by finding the required binaries, similar to
// setting the 'KUBEBUILDER_ASSETS' environment variable. To ensure the binaries are
// properly set up, run 'make setup-envtest' beforehand.
func getFirstFoundEnvTestBinaryDir() string {
	basePath := filepath.Join("..", "..", "bin", "k8s")
	entries, err := os.ReadDir(basePath)
	if err != nil {
		logf.Log.Error(err, "Failed to read directory", "path", basePath)
		return ""
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return filepath.Join(basePath, entry.Name())
		}
	}
	return ""
}

// fakeScaledObjectCRD 在 envtest 內模擬 KEDA 的 ScaledObject CRD（只保留推導用到的欄位）。
func fakeScaledObjectCRD() *apiextensionsv1.CustomResourceDefinition {
	preserve := true
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "scaledobjects.keda.sh"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "keda.sh",
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Kind: "ScaledObject", ListKind: "ScaledObjectList", Plural: "scaledobjects", Singular: "scaledobject",
			},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1alpha1", Served: true, Storage: true,
				Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: &preserve,
				}},
			}},
		},
	}
}

// setNodeAllocatable 建立或更新 node 的 allocatable（envtest 沒有 kubelet，需手動寫 status）。
func setNodeAllocatable(name, cpu, memory string) {
	GinkgoHelper()
	var node corev1.Node
	err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &node)
	if err != nil {
		node = corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
		Expect(k8sClient.Create(ctx, &node)).To(Succeed())
	}
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &node)).To(Succeed())
		node.Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: mustParse(cpu), corev1.ResourceMemory: mustParse(memory)}
		g.Expect(k8sClient.Status().Update(ctx, &node)).To(Succeed())
	}).Should(Succeed())
}

// 共用 manager 預設關閉量化與 debounce，讓既有案例得到精確、即時的 hard；
// T9 的案例各自開啟並在結束時還原。
var (
	testSettings = NewSettingsStore(SyncSettings{TightPoolRatio: 0.1})
	testRegistry = prometheus.NewRegistry()
)

// testCollector 建立與 production 相同的 Collector，註冊到測試專用 registry 以便斷言。
func testCollector(mgr ctrl.Manager) *metrics.Collector {
	c := metrics.New(mgr.GetClient(), testSuiteLabelKey, 1.0, 2.0)
	testRegistry.MustRegister(c)
	return c
}
