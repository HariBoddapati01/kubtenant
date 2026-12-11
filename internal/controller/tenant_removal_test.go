package controller

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/prometheus/client_golang/prometheus/testutil"

	platformv1beta1 "github.com/HariBoddapati01/kubtenant/api/v1beta1"
)

var acmeReq = ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}

func mustReconcile(t *testing.T, r *TenantReconciler, req ctrl.Request) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

func updateSpec(t *testing.T, cl client.Client, name string, mutate func(*platformv1beta1.TenantSpec)) {
	t.Helper()
	ctx := context.Background()
	var current platformv1beta1.Tenant
	if err := cl.Get(ctx, types.NamespacedName{Name: name}, &current); err != nil {
		t.Fatalf("get tenant: %v", err)
	}
	mutate(&current.Spec)
	current.Generation++
	if err := cl.Update(ctx, &current); err != nil {
		t.Fatalf("update tenant: %v", err)
	}
}

func assertGone(t *testing.T, cl client.Client, obj client.Object) {
	t.Helper()
	err := cl.Get(context.Background(), client.ObjectKeyFromObject(obj), obj)
	if err == nil {
		t.Errorf("%T %s/%s still exists, want deleted", obj, obj.GetNamespace(), obj.GetName())
		return
	}
	if !apierrors.IsNotFound(err) {
		t.Errorf("%T %s/%s: unexpected error %v", obj, obj.GetNamespace(), obj.GetName(), err)
	}
}

func assertPresent(t *testing.T, cl client.Client, obj client.Object) {
	t.Helper()
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Errorf("%T %s/%s: %v, want present", obj, obj.GetNamespace(), obj.GetName(), err)
	}
}

func nsObj(name, ns string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: ns} }

// Disabling a guardrail must remove the objects that enabling it created.
// Before this behaviour existed, `owners: []` left the admin RoleBinding in
// place and `networkIsolation: false` left default-deny policies behind.
func TestReconcileRemovesDisabledGuardrails(t *testing.T) {
	tenant := newTenant()
	tenant.Spec.PriorityClass = &platformv1beta1.PriorityClassSpec{Value: 100, Restrict: true}
	r, cl := reconcileOnce(t, tenant)
	mustReconcile(t, r, acmeReq)

	// Precondition: everything is there.
	assertPresent(t, cl, &rbacv1.RoleBinding{ObjectMeta: nsObj(ownersRoleBindingName, "acme-dev")})
	assertPresent(t, cl, &networkingv1.NetworkPolicy{ObjectMeta: nsObj(denyPolicyName, "acme-dev")})
	assertPresent(t, cl, &corev1.ResourceQuota{ObjectMeta: nsObj(priorityRestrictQuotaName, "acme-dev")})
	assertPresent(t, cl, &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: "kubtenant-acme"}})

	updateSpec(t, cl, "acme", func(s *platformv1beta1.TenantSpec) {
		s.Owners = nil
		s.NetworkIsolation = ptr.To(false)
		s.ResourceQuota = nil
		s.LimitRange = nil
		s.PriorityClass = nil
	})
	mustReconcile(t, r, acmeReq)

	for _, ns := range []string{"acme-dev", "acme-prod"} {
		assertGone(t, cl, &rbacv1.RoleBinding{ObjectMeta: nsObj(ownersRoleBindingName, ns)})
		assertGone(t, cl, &networkingv1.NetworkPolicy{ObjectMeta: nsObj(denyPolicyName, ns)})
		assertGone(t, cl, &networkingv1.NetworkPolicy{ObjectMeta: nsObj(allowSameTenantPolicyName, ns)})
		assertGone(t, cl, &networkingv1.NetworkPolicy{ObjectMeta: nsObj(allowDNSPolicyName, ns)})
		assertGone(t, cl, &corev1.ResourceQuota{ObjectMeta: nsObj(quotaName, ns)})
		assertGone(t, cl, &corev1.LimitRange{ObjectMeta: nsObj(limitRangeName, ns)})
		assertGone(t, cl, &corev1.ResourceQuota{ObjectMeta: nsObj(priorityRestrictQuotaName, ns)})
		// The namespaces themselves are untouched.
		assertPresent(t, cl, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	}
	assertGone(t, cl, &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: "kubtenant-acme"}})

	var got platformv1beta1.Tenant
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "acme"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != platformv1beta1.TenantPhaseActive {
		t.Errorf("phase = %s, want Active", got.Status.Phase)
	}
}

// A same-named object that does not carry this tenant's label is not ours
// to delete, even when the matching guardrail is disabled.
func TestRemovalLeavesForeignObjectsAlone(t *testing.T) {
	tenant := newTenant()
	tenant.Spec.Owners = nil
	foreign := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{
		Name: ownersRoleBindingName, Namespace: "acme-dev",
		Labels: map[string]string{LabelTenant: "someone-else"},
	}}
	// The namespace must already be labeled for acme or reconcile refuses it.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme-dev", Labels: map[string]string{LabelTenant: "acme"}}}
	r, cl := reconcileOnce(t, tenant, ns, foreign)
	mustReconcile(t, r, acmeReq)
	assertPresent(t, cl, &rbacv1.RoleBinding{ObjectMeta: nsObj(ownersRoleBindingName, "acme-dev")})
}

// Listing an existing namespace that nobody has labeled for this tenant must
// fail loudly instead of silently adopting it (and granting owners admin in
// it, and garbage-collecting it with the tenant).
func TestReconcileRefusesToAdoptUnlabeledNamespace(t *testing.T) {
	tenant := newTenant()
	tenant.Spec.Namespaces = []string{"acme-dev", "monitoring"}
	existing := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "monitoring", Labels: map[string]string{"team": "sre"}}}
	r, cl := reconcileOnce(t, tenant, existing)
	ctx := context.Background()

	if _, err := r.Reconcile(ctx, acmeReq); err == nil {
		t.Fatal("expected reconcile to fail for an unlabeled pre-existing namespace")
	}

	var ns corev1.Namespace
	if err := cl.Get(ctx, types.NamespacedName{Name: "monitoring"}, &ns); err != nil {
		t.Fatal(err)
	}
	if _, labeled := ns.Labels[LabelTenant]; labeled {
		t.Errorf("monitoring was adopted: labels = %v", ns.Labels)
	}
	if len(ns.OwnerReferences) != 0 {
		t.Errorf("monitoring gained ownerReferences: %v", ns.OwnerReferences)
	}
	assertGone(t, cl, &rbacv1.RoleBinding{ObjectMeta: nsObj(ownersRoleBindingName, "monitoring")})

	var got platformv1beta1.Tenant
	if err := cl.Get(ctx, types.NamespacedName{Name: "acme"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != platformv1beta1.TenantPhaseError {
		t.Errorf("phase = %s, want Error", got.Status.Phase)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, conditionReady); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("Ready condition = %+v, want False", c)
	}
}

func TestReconcileRefusesNamespaceOwnedByAnotherTenant(t *testing.T) {
	tenant := newTenant()
	tenant.Spec.Namespaces = []string{"shared"}
	theirs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shared", Labels: map[string]string{LabelTenant: "globex"}}}
	r, cl := reconcileOnce(t, tenant, theirs)
	if _, err := r.Reconcile(context.Background(), acmeReq); err == nil {
		t.Fatal("expected reconcile to fail for a namespace owned by another tenant")
	}
	var ns corev1.Namespace
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "shared"}, &ns); err != nil {
		t.Fatal(err)
	}
	if ns.Labels[LabelTenant] != "globex" {
		t.Errorf("ownership label was overwritten: %v", ns.Labels)
	}
}

// A cluster admin hands an existing namespace to a tenant by labeling it.
func TestReconcileAdoptsNamespaceLabeledForTenant(t *testing.T) {
	tenant := newTenant()
	tenant.Spec.Namespaces = []string{"legacy"}
	optedIn := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "legacy", Labels: map[string]string{LabelTenant: "acme"}}}
	r, cl := reconcileOnce(t, tenant, optedIn)
	mustReconcile(t, r, acmeReq)

	var ns corev1.Namespace
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "legacy"}, &ns); err != nil {
		t.Fatal(err)
	}
	if len(ns.OwnerReferences) != 1 || ns.OwnerReferences[0].Name != "acme" {
		t.Errorf("adopted namespace missing owner reference: %v", ns.OwnerReferences)
	}
	assertPresent(t, cl, &rbacv1.RoleBinding{ObjectMeta: nsObj(ownersRoleBindingName, "legacy")})
}

// Unset spec.podSecurity must not strip a PSS label a cluster admin set by
// hand; it only removes a label the operator itself wrote.
func TestPodSecurityUnsetLeavesHandSetLabel(t *testing.T) {
	tenant := newTenant()
	tenant.Spec.Namespaces = []string{"acme-dev"}
	tenant.Spec.PodSecurity = ""
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme-dev", Labels: map[string]string{
		LabelTenant:     "acme",
		labelPSSEnforce: "baseline",
	}}}
	r, cl := reconcileOnce(t, tenant, ns)
	mustReconcile(t, r, acmeReq)

	var got corev1.Namespace
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "acme-dev"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Labels[labelPSSEnforce] != "baseline" {
		t.Errorf("hand-set PSS label was removed: labels = %v", got.Labels)
	}
	if _, managed := got.Annotations[annotationPSSManaged]; managed {
		t.Errorf("operator claimed a label it did not write: %v", got.Annotations)
	}
}

func TestPodSecuritySetThenUnsetRemovesOperatorLabel(t *testing.T) {
	tenant := newTenant()
	tenant.Spec.Namespaces = []string{"acme-dev"}
	tenant.Spec.PodSecurity = "restricted"
	r, cl := reconcileOnce(t, tenant)
	ctx := context.Background()
	mustReconcile(t, r, acmeReq)

	var ns corev1.Namespace
	if err := cl.Get(ctx, types.NamespacedName{Name: "acme-dev"}, &ns); err != nil {
		t.Fatal(err)
	}
	if ns.Labels[labelPSSEnforce] != "restricted" || ns.Annotations[annotationPSSManaged] != "true" {
		t.Fatalf("PSS label not managed: labels=%v annotations=%v", ns.Labels, ns.Annotations)
	}

	updateSpec(t, cl, "acme", func(s *platformv1beta1.TenantSpec) { s.PodSecurity = "" })
	mustReconcile(t, r, acmeReq)

	if err := cl.Get(ctx, types.NamespacedName{Name: "acme-dev"}, &ns); err != nil {
		t.Fatal(err)
	}
	if _, has := ns.Labels[labelPSSEnforce]; has {
		t.Errorf("operator-written PSS label survived clearing spec.podSecurity: %v", ns.Labels)
	}
	if _, has := ns.Annotations[annotationPSSManaged]; has {
		t.Errorf("pss-managed annotation not cleaned up: %v", ns.Annotations)
	}
}

// A namespace the operator owns but never recorded in status (for example
// because the status write failed) is still pruned once it leaves the spec.
func TestPruneCoversOwnedNamespaceMissingFromStatus(t *testing.T) {
	tenant := newTenant()
	tenant.Spec.Namespaces = []string{"acme-dev"}
	tenant.Status.Namespaces = nil
	orphan := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme-old", Labels: map[string]string{LabelTenant: "acme"}}}
	r, cl := reconcileOnce(t, tenant, orphan)
	s := r.Scheme
	if err := ctrlSetOwner(tenant, orphan, s); err != nil {
		t.Fatal(err)
	}
	if err := cl.Update(context.Background(), orphan); err != nil {
		t.Fatal(err)
	}

	mustReconcile(t, r, acmeReq)
	assertGone(t, cl, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme-old"}})
	assertPresent(t, cl, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme-dev"}})
}

// A namespace that merely carries the tenant label (an admin hint for the
// allow-same-tenant policy, say) but was never adopted has no ownerReference
// and must survive pruning.
func TestPruneSkipsLabeledButUnownedNamespace(t *testing.T) {
	tenant := newTenant()
	tenant.Spec.Namespaces = []string{"acme-dev"}
	hint := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shared-tools", Labels: map[string]string{LabelTenant: "acme"}}}
	r, cl := reconcileOnce(t, tenant, hint)
	mustReconcile(t, r, acmeReq)
	assertPresent(t, cl, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shared-tools"}})
}

// Deleting a tenant must drop its gauge series rather than freeze it.
func TestDeletedTenantClearsNamespaceGauge(t *testing.T) {
	tenant := newTenant()
	tenant.Name = "ephemeral"
	tenant.Spec.Namespaces = []string{"eph-dev"}
	r, cl := reconcileOnce(t, tenant)
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "ephemeral"}}
	mustReconcile(t, r, req)
	if got := testutil.ToFloat64(tenantNamespaces.WithLabelValues("ephemeral")); got != 1 {
		t.Fatalf("gauge = %v, want 1", got)
	}
	if err := cl.Delete(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	before := testutil.CollectAndCount(tenantNamespaces, "kubtenant_tenant_namespaces")
	mustReconcile(t, r, req)
	after := testutil.CollectAndCount(tenantNamespaces, "kubtenant_tenant_namespaces")
	if after != before-1 {
		t.Errorf("gauge series: %d before deletion reconcile, %d after; want the deleted tenant's series dropped", before, after)
	}
}

// A converged tenant must not be rewritten on every pass.
func TestSucceedSkipsNoopStatusUpdate(t *testing.T) {
	tenant := newTenant()
	r, cl := reconcileOnce(t, tenant)
	ctx := context.Background()
	mustReconcile(t, r, acmeReq)

	var first platformv1beta1.Tenant
	if err := cl.Get(ctx, types.NamespacedName{Name: "acme"}, &first); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, r, acmeReq)
	mustReconcile(t, r, acmeReq)
	var later platformv1beta1.Tenant
	if err := cl.Get(ctx, types.NamespacedName{Name: "acme"}, &later); err != nil {
		t.Fatal(err)
	}
	if first.ResourceVersion != later.ResourceVersion {
		t.Errorf("status rewritten with no change: resourceVersion %s -> %s", first.ResourceVersion, later.ResourceVersion)
	}
}

// Quota .status churn (every pod create/delete) must not enqueue the tenant;
// spec, label and ownership changes must.
func TestQuotaPredicateIgnoresStatusOnlyUpdates(t *testing.T) {
	base := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: quotaName, Namespace: "acme-dev", Labels: map[string]string{LabelTenant: "acme"}},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourcePods: mustQty("50")}},
	}
	statusOnly := base.DeepCopy()
	statusOnly.Status.Used = corev1.ResourceList{corev1.ResourcePods: mustQty("7")}
	if quotaSpecChanged.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: statusOnly}) {
		t.Error("status-only update enqueued a reconcile")
	}

	specChanged := base.DeepCopy()
	specChanged.Spec.Hard[corev1.ResourcePods] = mustQty("10")
	if !quotaSpecChanged.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: specChanged}) {
		t.Error("spec drift did not enqueue a reconcile")
	}

	relabeled := base.DeepCopy()
	relabeled.Labels[LabelTenant] = "someone-else"
	if !quotaSpecChanged.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: relabeled}) {
		t.Error("label drift did not enqueue a reconcile")
	}

	if !quotaSpecChanged.Create(event.CreateEvent{Object: base}) || !quotaSpecChanged.Delete(event.DeleteEvent{Object: base}) {
		t.Error("create/delete must always enqueue")
	}
}

func TestManagedObjectCacheOptionsFiltersChildrenNotNamespaces(t *testing.T) {
	opts := ManagedObjectCacheOptions()
	for _, obj := range []client.Object{&corev1.ResourceQuota{}, &corev1.LimitRange{}, &networkingv1.NetworkPolicy{}, &rbacv1.RoleBinding{}, &schedulingv1.PriorityClass{}} {
		found := false
		for k, v := range opts.ByObject {
			if reflect.TypeOf(k) == reflect.TypeOf(obj) && v.Label != nil && v.Label.Matches(labelsSet(LabelManagedBy, managerName)) && !v.Label.Matches(labelsSet("foo", "bar")) {
				found = true
			}
		}
		if !found {
			t.Errorf("%T is not label-filtered in the cache", obj)
		}
	}
	for k := range opts.ByObject {
		if _, isNS := k.(*corev1.Namespace); isNS {
			t.Error("namespaces must stay unfiltered so adoption of unlabeled namespaces can be refused")
		}
	}
}
