package controller

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/wys1203/productsuite-resource-quota/internal/floors"
)

// KedaMode 決定推導層如何看待 KEDA ScaledObject（第三方 CRD，不可無條件放進 informer cache）。
type KedaMode int

const (
	// KedaAbsent：叢集沒有 ScaledObject CRD。不可能有 ScaledObject，推導不受影響，不算降級。
	KedaAbsent KedaMode = iota
	// KedaEnabled：讀取 ScaledObject 推導 baseline，並 watch 其變更。
	KedaEnabled
	// KedaDisabled：操作者以 --enable-keda=false 關閉讀取。叢集可能仍有 ScaledObject，
	// scale-to-zero 服務會拿到 floor 0，因此算降級（須發 event，不得靜默）。
	KedaDisabled
)

var scaledObjectGVK = schema.GroupVersionKind{Group: "keda.sh", Version: "v1alpha1", Kind: "ScaledObject"}

// ResolveKedaMode 依 --enable-keda（auto|true|false）與叢集實際狀態決定 KedaMode。
func ResolveKedaMode(flagValue string, cfg *rest.Config) (KedaMode, error) {
	if flagValue == "false" {
		return KedaDisabled, nil
	}
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return KedaAbsent, err
	}
	_, err = dc.ServerResourcesForGroupVersion(scaledObjectGVK.GroupVersion().String())
	switch {
	case err == nil:
		return KedaEnabled, nil
	case apierrors.IsNotFound(err):
		return KedaAbsent, nil
	default:
		return KedaAbsent, err
	}
}

// listScaledObjects 以 uncached reader 讀取 namespace 內的 ScaledObject。
func listScaledObjects(ctx context.Context, reader client.Reader, namespace string) ([]floors.ScaledObject, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(scaledObjectGVK.GroupVersion().WithKind("ScaledObjectList"))
	if err := reader.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	out := make([]floors.ScaledObject, 0, len(list.Items))
	for _, item := range list.Items {
		so := floors.ScaledObject{}
		so.TargetKind, _, _ = unstructured.NestedString(item.Object, "spec", "scaleTargetRef", "kind")
		so.TargetName, _, _ = unstructured.NestedString(item.Object, "spec", "scaleTargetRef", "name")
		if v, found, _ := unstructured.NestedInt64(item.Object, "spec", "minReplicaCount"); found {
			m := int32(v)
			so.MinReplicaCount = &m
		}
		out = append(out, so)
	}
	return out, nil
}
