package controller

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func mustQty(s string) resource.Quantity { return resource.MustParse(s) }

func labelsSet(k, v string) labels.Set { return labels.Set{k: v} }

func ctrlSetOwner(owner, obj metav1.Object, s *runtime.Scheme) error {
	return controllerutil.SetControllerReference(owner, obj, s)
}
