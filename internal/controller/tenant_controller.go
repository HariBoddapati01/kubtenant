// Package controller implements the Tenant reconciler, which provisions and
// continuously reconciles guardrailed namespaces for each Tenant custom resource.
package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	platformv1beta1 "github.com/HariBoddapati01/kubtenant/api/v1beta1"
)

const (
	// LabelTenant marks every managed object with the owning tenant's name and
	// is also the selector used by the allow-same-tenant NetworkPolicy.
	//
	// On a Namespace this label means "owned by this tenant": the controller
	// refuses to touch an existing namespace that lacks it (see
	// reconcileNamespace), and a cluster admin can deliberately hand an
	// existing namespace to a tenant by setting it.
	LabelTenant = "platform.hariboddapati.dev/tenant"
	// LabelManagedBy is the standard recommended label identifying the operator.
	LabelManagedBy = "app.kubernetes.io/managed-by"
	// managerName is the value used for LabelManagedBy and field ownership.
	managerName = "kubtenant"

	conditionReady = "Ready"

	// labelPSSEnforce is the Pod Security Standards enforcement label managed
	// on tenant namespaces when spec.podSecurity is set.
	labelPSSEnforce = "pod-security.kubernetes.io/enforce"
	// annotationPSSManaged records that the PSS label on a namespace was
	// written by this operator, so clearing spec.podSecurity removes only a
	// label we own and never one a cluster admin set by hand.
	annotationPSSManaged = "platform.hariboddapati.dev/pss-managed"
	// annotationDisplayName surfaces spec.displayName on each namespace.
	annotationDisplayName = "platform.hariboddapati.dev/display-name"

	// Names of the per-namespace children. Shared with deletion so removing a
	// guardrail from the spec removes exactly the object that enabling it made.
	quotaName                 = managerName + "-quota"
	limitRangeName            = managerName + "-limits"
	ownersRoleBindingName     = managerName + "-owners"
	denyPolicyName            = managerName + "-default-deny-ingress"
	allowSameTenantPolicyName = managerName + "-allow-same-tenant"
	allowDNSPolicyName        = managerName + "-allow-dns"
	priorityRestrictQuotaName = managerName + "-priority-restrict"
)

// TenantReconciler reconciles a Tenant object into a set of guardrailed namespaces.
type TenantReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// The controller only reads Tenants and writes their status subresource; it
// never creates or mutates Tenant specs, so it holds no write verbs on them.
// +kubebuilder:rbac:groups=platform.hariboddapati.dev,resources=tenants,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.hariboddapati.dev,resources=tenants/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.hariboddapati.dev,resources=tenants/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=resourcequotas;limitranges,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;create;update;patch;delete
//
// The controller creates RoleBindings that grant admin/edit/view to tenant
// owners. Kubernetes' RBAC escalation check requires the grantor to either
// hold those permissions itself or hold `bind` on the referenced roles; the
// narrow `bind` verb (scoped by resourceNames) is the least-privilege choice.
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=bind,resourceNames=admin;edit;view
// +kubebuilder:rbac:groups=scheduling.k8s.io,resources=priorityclasses,verbs=get;list;watch;create;update;patch;delete

// Reconcile drives the observed state of a Tenant toward its spec. It is
// idempotent: every managed object is created-or-updated when its guardrail
// is enabled and deleted when it is not, so repeated calls converge without
// side effects and disabling a feature actually removes it.
func (r *TenantReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var tenant platformv1beta1.Tenant
	if err := r.Get(ctx, req.NamespacedName, &tenant); err != nil {
		if apierrors.IsNotFound(err) {
			// Owned objects are garbage-collected via owner references. Drop
			// the per-tenant gauge so a deleted tenant's last value does not
			// linger in /metrics forever.
			tenantNamespaces.DeleteLabelValues(req.Name)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Tenant-scoped PriorityClass is cluster-scoped and reconciled once, not
	// per namespace.
	if err := r.reconcilePriorityClass(ctx, &tenant); err != nil {
		return r.fail(ctx, &tenant, fmt.Errorf("priorityclass: %w", err))
	}

	provisioned := make([]string, 0, len(tenant.Spec.Namespaces))
	for _, ns := range tenant.Spec.Namespaces {
		if err := r.reconcileNamespace(ctx, &tenant, ns); err != nil {
			return r.fail(ctx, &tenant, fmt.Errorf("namespace %q: %w", ns, err))
		}
		if err := r.reconcileGuardrails(ctx, &tenant, ns); err != nil {
			return r.fail(ctx, &tenant, err)
		}
		provisioned = append(provisioned, ns)
	}

	if err := r.pruneNamespaces(ctx, &tenant, provisioned); err != nil {
		return r.fail(ctx, &tenant, fmt.Errorf("pruning stale namespaces: %w", err))
	}

	logger.V(1).Info("tenant reconciled", "tenant", tenant.Name, "namespaces", provisioned)
	return r.succeed(ctx, &tenant, provisioned)
}

// guardrail pairs the apply path of one per-namespace feature with the exact
// objects that must disappear when the feature is turned off.
type guardrail struct {
	name    string
	enabled bool
	apply   func(ctx context.Context, t *platformv1beta1.Tenant, ns string) error
	// stale lists the children to delete when the guardrail is disabled.
	stale func(ns string) []client.Object
}

func (r *TenantReconciler) guardrails(t *platformv1beta1.Tenant) []guardrail {
	nsObj := func(ns string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: ns} }
	return []guardrail{
		{
			name:    "resourcequota",
			enabled: t.Spec.ResourceQuota != nil,
			apply:   r.reconcileResourceQuota,
			stale: func(ns string) []client.Object {
				m := nsObj(ns)
				m.Name = quotaName
				return []client.Object{&corev1.ResourceQuota{ObjectMeta: m}}
			},
		},
		{
			name:    "limitrange",
			enabled: t.Spec.LimitRange != nil,
			apply:   r.reconcileLimitRange,
			stale: func(ns string) []client.Object {
				m := nsObj(ns)
				m.Name = limitRangeName
				return []client.Object{&corev1.LimitRange{ObjectMeta: m}}
			},
		},
		{
			name:    "networkpolicy",
			enabled: t.Spec.NetworkIsolation == nil || *t.Spec.NetworkIsolation,
			apply:   r.reconcileNetworkPolicies,
			stale: func(ns string) []client.Object {
				out := make([]client.Object, 0, 3)
				for _, name := range []string{denyPolicyName, allowSameTenantPolicyName, allowDNSPolicyName} {
					m := nsObj(ns)
					m.Name = name
					out = append(out, &networkingv1.NetworkPolicy{ObjectMeta: m})
				}
				return out
			},
		},
		{
			name:    "rbac",
			enabled: len(t.Spec.Owners) > 0,
			apply:   r.reconcileOwnerRBAC,
			stale: func(ns string) []client.Object {
				m := nsObj(ns)
				m.Name = ownersRoleBindingName
				return []client.Object{&rbacv1.RoleBinding{ObjectMeta: m}}
			},
		},
		{
			name:    "priority restriction",
			enabled: t.Spec.PriorityClass != nil && t.Spec.PriorityClass.Restrict,
			apply:   r.reconcilePriorityRestriction,
			stale: func(ns string) []client.Object {
				m := nsObj(ns)
				m.Name = priorityRestrictQuotaName
				return []client.Object{&corev1.ResourceQuota{ObjectMeta: m}}
			},
		},
	}
}

// reconcileGuardrails applies every enabled guardrail in a namespace and
// removes the children of every disabled one. Removal is what makes
// `owners: []` revoke access and `networkIsolation: false` lift the
// default-deny policies instead of silently leaving them behind.
func (r *TenantReconciler) reconcileGuardrails(ctx context.Context, t *platformv1beta1.Tenant, ns string) error {
	for _, g := range r.guardrails(t) {
		if g.enabled {
			if err := g.apply(ctx, t, ns); err != nil {
				return fmt.Errorf("%s in %q: %w", g.name, ns, err)
			}
			continue
		}
		for _, obj := range g.stale(ns) {
			if err := r.deleteManaged(ctx, t, obj); err != nil {
				return fmt.Errorf("removing %s %q in %q: %w", g.name, obj.GetName(), ns, err)
			}
		}
	}
	return nil
}

// deleteManaged deletes obj if it exists and carries this tenant's label. A
// same-named object that belongs to someone else, or one already being
// deleted, is left alone. Absence is success.
func (r *TenantReconciler) deleteManaged(ctx context.Context, t *platformv1beta1.Tenant, obj client.Object) error {
	if err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		return client.IgnoreNotFound(err)
	}
	if obj.GetLabels()[LabelTenant] != t.Name || !obj.GetDeletionTimestamp().IsZero() {
		return nil
	}
	log.FromContext(ctx).Info("removing disabled guardrail",
		"tenant", t.Name, "namespace", obj.GetNamespace(), "name", obj.GetName())
	return client.IgnoreNotFound(r.Delete(ctx, obj))
}

// pruneNamespaces deletes namespaces this tenant owns that are no longer in
// spec.namespaces. Ownership means both the tenant label and a controller
// ownerReference to this Tenant, so a namespace an admin merely labeled
// (without it ever being adopted) is never deleted, and a namespace the
// operator created but failed to record in status is still cleaned up.
func (r *TenantReconciler) pruneNamespaces(ctx context.Context, t *platformv1beta1.Tenant, desired []string) error {
	desiredSet := make(map[string]struct{}, len(desired))
	for _, ns := range desired {
		desiredSet[ns] = struct{}{}
	}

	var owned corev1.NamespaceList
	if err := r.List(ctx, &owned, client.MatchingLabels{LabelTenant: t.Name}); err != nil {
		return fmt.Errorf("listing tenant namespaces: %w", err)
	}

	logger := log.FromContext(ctx)
	for i := range owned.Items {
		ns := &owned.Items[i]
		if _, ok := desiredSet[ns.Name]; ok || !ns.DeletionTimestamp.IsZero() {
			continue
		}
		if !ownedByTenant(ns, t) {
			logger.Info("skipping prune of namespace without tenant ownerReference", "tenant", t.Name, "namespace", ns.Name)
			continue
		}
		logger.Info("pruning stale namespace", "tenant", t.Name, "namespace", ns.Name)
		if err := client.IgnoreNotFound(r.Delete(ctx, ns)); err != nil {
			return fmt.Errorf("deleting namespace %q: %w", ns.Name, err)
		}
	}
	return nil
}

// ownedByTenant reports whether obj's controller ownerReference points at t.
func ownedByTenant(obj metav1.Object, t *platformv1beta1.Tenant) bool {
	ref := metav1.GetControllerOf(obj)
	return ref != nil && ref.Kind == "Tenant" && ref.Name == t.Name && ref.UID == t.UID
}

// reconcileNamespace creates the namespace or converges an existing one that
// this tenant owns. An existing namespace without this tenant's label is
// refused rather than adopted: otherwise listing `kubtenant-system` or
// `monitoring` in a Tenant would hand its owners admin inside it and GC it
// with the tenant. A cluster admin opts a namespace in by labeling it.
func (r *TenantReconciler) reconcileNamespace(ctx context.Context, t *platformv1beta1.Tenant, name string) error {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	switch err := r.Get(ctx, client.ObjectKeyFromObject(ns), ns); {
	case err == nil:
		switch owner := ns.Labels[LabelTenant]; {
		case owner == "":
			return fmt.Errorf("namespace already exists and is not managed by %s; to adopt it, label it %s=%s",
				managerName, LabelTenant, t.Name)
		case owner != t.Name:
			return fmt.Errorf("namespace belongs to tenant %q", owner)
		}
	case !apierrors.IsNotFound(err):
		return err
	}

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, ns, func() error {
		applyLabels(&ns.ObjectMeta, t)
		reconcilePSSLabel(ns, t)
		if t.Spec.DisplayName != "" {
			if ns.Annotations == nil {
				ns.Annotations = map[string]string{}
			}
			ns.Annotations[annotationDisplayName] = t.Spec.DisplayName
		}
		return controllerutil.SetControllerReference(t, ns, r.Scheme)
	})
	return err
}

// reconcilePSSLabel manages the PSS enforce label and records, via an
// annotation, that the operator wrote it. Clearing spec.podSecurity removes
// the label only when that annotation is present, so a label a cluster admin
// set by hand on a tenant namespace survives.
func reconcilePSSLabel(ns *corev1.Namespace, t *platformv1beta1.Tenant) {
	if t.Spec.PodSecurity != "" {
		ns.Labels[labelPSSEnforce] = t.Spec.PodSecurity
		if ns.Annotations == nil {
			ns.Annotations = map[string]string{}
		}
		ns.Annotations[annotationPSSManaged] = "true"
		return
	}
	if ns.Annotations[annotationPSSManaged] == "true" {
		delete(ns.Labels, labelPSSEnforce)
		delete(ns.Annotations, annotationPSSManaged)
	}
}

func (r *TenantReconciler) reconcileResourceQuota(ctx context.Context, t *platformv1beta1.Tenant, ns string) error {
	hard, err := quotaHardList(t.Spec.ResourceQuota)
	if err != nil {
		return err
	}
	rq := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: quotaName, Namespace: ns}}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, rq, func() error {
		applyLabels(&rq.ObjectMeta, t)
		rq.Spec.Hard = hard
		return controllerutil.SetControllerReference(t, rq, r.Scheme)
	})
	return err
}

func (r *TenantReconciler) reconcileLimitRange(ctx context.Context, t *platformv1beta1.Tenant, ns string) error {
	spec := t.Spec.LimitRange
	def, err := parseResourceList(spec.DefaultCPU, spec.DefaultMemory)
	if err != nil {
		return fmt.Errorf("default limits: %w", err)
	}
	req, err := parseResourceList(spec.DefaultRequestCPU, spec.DefaultRequestMemory)
	if err != nil {
		return fmt.Errorf("default requests: %w", err)
	}
	containerMax, err := parseResourceList(spec.MaxCPU, spec.MaxMemory)
	if err != nil {
		return fmt.Errorf("container maxima: %w", err)
	}
	pvcMin, pvcMax, err := pvcStorageBounds(spec)
	if err != nil {
		return err
	}

	items := []corev1.LimitRangeItem{{
		Type:           corev1.LimitTypeContainer,
		Default:        def,
		DefaultRequest: req,
		Max:            containerMax,
	}}
	if len(pvcMin) > 0 || len(pvcMax) > 0 {
		items = append(items, corev1.LimitRangeItem{
			Type: corev1.LimitTypePersistentVolumeClaim,
			Min:  pvcMin,
			Max:  pvcMax,
		})
	}

	lr := &corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Name: limitRangeName, Namespace: ns}}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, lr, func() error {
		applyLabels(&lr.ObjectMeta, t)
		lr.Spec.Limits = items
		return controllerutil.SetControllerReference(t, lr, r.Scheme)
	})
	return err
}

// pvcStorageBounds translates the Min/MaxPVCStorage spec fields into
// LimitRange resource lists; empty fields yield empty lists.
func pvcStorageBounds(spec *platformv1beta1.LimitRangeSpec) (lower, upper corev1.ResourceList, err error) {
	lower, upper = corev1.ResourceList{}, corev1.ResourceList{}
	if spec.MinPVCStorage != "" {
		qty, err := resource.ParseQuantity(spec.MinPVCStorage)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid minPVCStorage %q: %w", spec.MinPVCStorage, err)
		}
		lower[corev1.ResourceStorage] = qty
	}
	if spec.MaxPVCStorage != "" {
		qty, err := resource.ParseQuantity(spec.MaxPVCStorage)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid maxPVCStorage %q: %w", spec.MaxPVCStorage, err)
		}
		upper[corev1.ResourceStorage] = qty
	}
	return lower, upper, nil
}

func (r *TenantReconciler) reconcileNetworkPolicies(ctx context.Context, t *platformv1beta1.Tenant, ns string) error {
	sameTenant := []networkingv1.NetworkPolicyPeer{{
		NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{LabelTenant: t.Name},
		},
	}}

	// 1. Default-deny all ingress AND egress. The name keeps its historical
	// "-ingress" suffix for upgrade continuity; CreateOrUpdate widens the
	// policyTypes on existing objects.
	deny := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: denyPolicyName, Namespace: ns}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, deny, func() error {
		applyLabels(&deny.ObjectMeta, t)
		deny.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		}
		return controllerutil.SetControllerReference(t, deny, r.Scheme)
	}); err != nil {
		return err
	}

	// 2. Allow traffic to/from any namespace belonging to the same tenant.
	allow := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: allowSameTenantPolicyName, Namespace: ns}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, allow, func() error {
		applyLabels(&allow.ObjectMeta, t)
		allow.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From: sameTenant,
			}},
			Egress: []networkingv1.NetworkPolicyEgressRule{{
				To: sameTenant,
			}},
		}
		return controllerutil.SetControllerReference(t, allow, r.Scheme)
	}); err != nil {
		return err
	}

	// 3. With egress now denied by default, DNS must be explicitly allowed or
	// every in-namespace lookup breaks.
	dnsPort := intstr.FromInt32(53)
	udp, tcp := corev1.ProtocolUDP, corev1.ProtocolTCP
	dns := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: allowDNSPolicyName, Namespace: ns}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, dns, func() error {
		applyLabels(&dns.ObjectMeta, t)
		dns.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{{
				To: []networkingv1.NetworkPolicyPeer{{
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"kubernetes.io/metadata.name": "kube-system"},
					},
				}},
				Ports: []networkingv1.NetworkPolicyPort{
					{Protocol: &udp, Port: &dnsPort},
					{Protocol: &tcp, Port: &dnsPort},
				},
			}},
		}
		return controllerutil.SetControllerReference(t, dns, r.Scheme)
	})
	return err
}

func (r *TenantReconciler) reconcileOwnerRBAC(ctx context.Context, t *platformv1beta1.Tenant, ns string) error {
	role := t.Spec.OwnerRole
	if role == "" {
		role = "admin"
	}
	subjects := make([]rbacv1.Subject, 0, len(t.Spec.Owners))
	for _, o := range t.Spec.Owners {
		subjects = append(subjects, rbacv1.Subject{
			APIGroup: rbacv1.GroupName,
			Kind:     o.Kind,
			Name:     o.Name,
		})
	}
	rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: ownersRoleBindingName, Namespace: ns}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, rb, func() error {
		applyLabels(&rb.ObjectMeta, t)
		rb.Subjects = subjects
		rb.RoleRef = rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "ClusterRole",
			Name:     role,
		}
		return controllerutil.SetControllerReference(t, rb, r.Scheme)
	})
	return err
}

// tenantPriorityClassName returns the cluster-scoped PriorityClass name
// provisioned for a tenant.
func tenantPriorityClassName(t *platformv1beta1.Tenant) string {
	return managerName + "-" + t.Name
}

// reconcilePriorityClass creates/updates (or deletes, when unset) the
// tenant's PriorityClass. Both objects are cluster-scoped, so ownership and
// garbage collection work exactly like namespaces.
func (r *TenantReconciler) reconcilePriorityClass(ctx context.Context, t *platformv1beta1.Tenant) error {
	name := tenantPriorityClassName(t)
	if t.Spec.PriorityClass == nil {
		return r.deleteManaged(ctx, t, &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}

	preempt := corev1.PreemptLowerPriority
	pc := &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: name}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, pc, func() error {
		applyLabels(&pc.ObjectMeta, t)
		pc.Value = t.Spec.PriorityClass.Value
		pc.Description = t.Spec.PriorityClass.Description
		pc.GlobalDefault = false
		pc.PreemptionPolicy = &preempt
		return controllerutil.SetControllerReference(t, pc, r.Scheme)
	})
	return err
}

// reconcilePriorityRestriction installs a scoped ResourceQuota that forbids
// pods using any explicit PriorityClass other than the tenant's own: the
// quota selects pods whose priorityClassName is NOT the tenant class and
// allows zero of them. Pods without a priorityClassName are not selected by
// the scope, so they remain unaffected.
func (r *TenantReconciler) reconcilePriorityRestriction(ctx context.Context, t *platformv1beta1.Tenant, ns string) error {
	rq := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: priorityRestrictQuotaName, Namespace: ns}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, rq, func() error {
		applyLabels(&rq.ObjectMeta, t)
		rq.Spec = corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("0")},
			ScopeSelector: &corev1.ScopeSelector{
				MatchExpressions: []corev1.ScopedResourceSelectorRequirement{{
					ScopeName: corev1.ResourceQuotaScopePriorityClass,
					Operator:  corev1.ScopeSelectorOpNotIn,
					Values:    []string{tenantPriorityClassName(t)},
				}},
			},
		}
		return controllerutil.SetControllerReference(t, rq, r.Scheme)
	})
	return err
}

// --- status helpers ---

// succeed records a healthy pass. The status write is skipped when nothing
// changed, so a converged tenant costs no API write per reconcile.
func (r *TenantReconciler) succeed(ctx context.Context, t *platformv1beta1.Tenant, namespaces []string) (ctrl.Result, error) {
	before := t.Status.DeepCopy()
	t.Status.ObservedGeneration = t.Generation
	t.Status.Phase = platformv1beta1.TenantPhaseActive
	t.Status.Namespaces = namespaces
	meta.SetStatusCondition(&t.Status.Conditions, metav1.Condition{
		Type:               conditionReady,
		Status:             metav1.ConditionTrue,
		Reason:             "Provisioned",
		Message:            fmt.Sprintf("%d namespace(s) reconciled", len(namespaces)),
		ObservedGeneration: t.Generation,
	})
	reconcileTotal.WithLabelValues(resultSuccess).Inc()
	tenantNamespaces.WithLabelValues(t.Name).Set(float64(len(namespaces)))
	if equality.Semantic.DeepEqual(before, &t.Status) {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, r.Status().Update(ctx, t)
}

func (r *TenantReconciler) fail(ctx context.Context, t *platformv1beta1.Tenant, cause error) (ctrl.Result, error) {
	before := t.Status.DeepCopy()
	t.Status.ObservedGeneration = t.Generation
	t.Status.Phase = platformv1beta1.TenantPhaseError
	meta.SetStatusCondition(&t.Status.Conditions, metav1.Condition{
		Type:               conditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             "ReconcileFailed",
		Message:            cause.Error(),
		ObservedGeneration: t.Generation,
	})
	reconcileTotal.WithLabelValues(resultError).Inc()
	if equality.Semantic.DeepEqual(before, &t.Status) {
		return ctrl.Result{}, cause
	}
	// Best-effort status update; return the original cause so the item requeues.
	if err := r.Status().Update(ctx, t); err != nil && !apierrors.IsConflict(err) {
		log.FromContext(ctx).Error(err, "failed to update status after error")
	}
	return ctrl.Result{}, cause
}

// --- manager wiring ---

// quotaSpecChanged drops ResourceQuota update events that only touch .status.
// The quota controller rewrites .status.used on every pod create or delete in
// a tenant namespace; without this filter each of those would re-run a full
// Tenant reconcile.
var quotaSpecChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldQ, okOld := e.ObjectOld.(*corev1.ResourceQuota)
		newQ, okNew := e.ObjectNew.(*corev1.ResourceQuota)
		if !okOld || !okNew {
			return true
		}
		return !equality.Semantic.DeepEqual(oldQ.Spec, newQ.Spec) ||
			!equality.Semantic.DeepEqual(oldQ.Labels, newQ.Labels) ||
			!equality.Semantic.DeepEqual(oldQ.OwnerReferences, newQ.OwnerReferences) ||
			!oldQ.DeletionTimestamp.Equal(newQ.DeletionTimestamp)
	},
}

// ManagedObjectCacheOptions restricts the manager's informers for the
// children this operator creates to objects carrying its managed-by label.
// Without it the manager caches every RoleBinding, NetworkPolicy, quota and
// LimitRange in the cluster. Namespaces stay unfiltered because
// reconcileNamespace must see unlabeled namespaces to refuse adopting them.
func ManagedObjectCacheOptions() cache.Options {
	sel := labels.SelectorFromSet(labels.Set{LabelManagedBy: managerName})
	return cache.Options{
		ByObject: map[client.Object]cache.ByObject{
			&corev1.ResourceQuota{}:       {Label: sel},
			&corev1.LimitRange{}:          {Label: sel},
			&networkingv1.NetworkPolicy{}: {Label: sel},
			&rbacv1.RoleBinding{}:         {Label: sel},
			&schedulingv1.PriorityClass{}: {Label: sel},
		},
	}
}

// SetupWithManager registers the controller and the resources it owns.
func (r *TenantReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.Tenant{}).
		Owns(&corev1.Namespace{}).
		Owns(&corev1.ResourceQuota{}, builder.WithPredicates(quotaSpecChanged)).
		Owns(&corev1.LimitRange{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Owns(&rbacv1.RoleBinding{}).
		Owns(&schedulingv1.PriorityClass{}).
		Named(managerName).
		Complete(r)
}

// --- pure helpers (unit-tested directly) ---

func applyLabels(m *metav1.ObjectMeta, t *platformv1beta1.Tenant) {
	if m.Labels == nil {
		m.Labels = map[string]string{}
	}
	m.Labels[LabelTenant] = t.Name
	m.Labels[LabelManagedBy] = managerName
}

func quotaHardList(q *platformv1beta1.ResourceQuotaSpec) (corev1.ResourceList, error) {
	hard := corev1.ResourceList{}
	add := func(name corev1.ResourceName, val string) error {
		if val == "" {
			return nil
		}
		qty, err := resource.ParseQuantity(val)
		if err != nil {
			return fmt.Errorf("invalid quantity %q for %s: %w", val, name, err)
		}
		hard[name] = qty
		return nil
	}
	if err := add(corev1.ResourceLimitsCPU, q.CPU); err != nil {
		return nil, err
	}
	if err := add(corev1.ResourceLimitsMemory, q.Memory); err != nil {
		return nil, err
	}
	if err := add(corev1.ResourcePods, q.Pods); err != nil {
		return nil, err
	}
	return hard, nil
}

func parseResourceList(cpu, mem string) (corev1.ResourceList, error) {
	out := corev1.ResourceList{}
	if cpu != "" {
		qty, err := resource.ParseQuantity(cpu)
		if err != nil {
			return nil, fmt.Errorf("invalid cpu %q: %w", cpu, err)
		}
		out[corev1.ResourceCPU] = qty
	}
	if mem != "" {
		qty, err := resource.ParseQuantity(mem)
		if err != nil {
			return nil, fmt.Errorf("invalid memory %q: %w", mem, err)
		}
		out[corev1.ResourceMemory] = qty
	}
	return out, nil
}
