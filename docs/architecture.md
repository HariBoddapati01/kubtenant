# Architecture

## Overview

`kubtenant` follows the standard Kubernetes controller pattern built on
[controller-runtime](https://github.com/kubernetes-sigs/controller-runtime): a
single `Tenant` custom resource is the desired state, and a level-triggered
reconcile loop drives the cluster toward it.

```
┌────────────┐     watch      ┌─────────────────────┐
│  Tenant CR │───────────────▶│  TenantReconciler   │
└────────────┘                │  (controller-runtime)│
      ▲                       └──────────┬──────────┘
      │ ownerReferences                  │ create-or-update
      │                                  ▼
      │        ┌───────────────────────────────────────────────┐
      └────────┤ Namespace · ResourceQuota ×2 · LimitRange ·     │
               │ NetworkPolicy ×3 · RoleBinding · PriorityClass  │
               └───────────────────────────────────────────────┘
```

## Reconciliation model

The controller is **level-triggered**, not edge-triggered. It never reasons
about *what changed*; on every event it recomputes the complete desired state
for a `Tenant` and applies it. This is what makes the loop robust:

- **Idempotent.** Every managed object is applied with
  `controllerutil.CreateOrUpdate`, which GETs the object, runs a mutate function
  to set the desired fields, and PUTs only if something changed. The status
  write is skipped when nothing changed, so a converged tenant costs zero API
  writes per pass.
- **Symmetric.** Every optional guardrail has an apply path *and* a removal
  path (`reconcileGuardrails`). Clearing `spec.owners` deletes the owners
  RoleBinding; setting `networkIsolation: false` deletes all three policies;
  dropping `priorityClass` deletes both the PriorityClass and the restriction
  quota. Removal only touches objects carrying this tenant's label, so a
  same-named object that belongs to someone else is never deleted.
- **Self-healing.** The controller `Owns()` every resource type it manages, so
  the manager's cache watches them. A human editing a managed `ResourceQuota`
  enqueues the parent `Tenant` and the edit is reverted on the next loop.
  `ResourceQuota` events are filtered through a predicate that ignores
  status-only updates, because the quota controller rewrites `.status.used`
  on every pod create and delete and that must not trigger a tenant reconcile.
- **Bounded cache.** The informers for RoleBindings, NetworkPolicies, quotas,
  LimitRanges and PriorityClasses are label-filtered to
  `app.kubernetes.io/managed-by=kubtenant`, so the manager's memory scales
  with what it manages rather than with the whole cluster. Namespaces are
  cached unfiltered because the adoption check below needs to see them all.
- **Crash-safe.** State lives entirely in the API server. A controller restart
  simply re-lists and re-reconciles.

## Ownership & garbage collection

Every child object sets an `ownerReference` to the `Tenant` via
`controllerutil.SetControllerReference`. Because the `Tenant` is cluster-scoped,
it can legally own both cluster-scoped `Namespace` objects and the namespaced
objects inside them.

Consequences:

1. `kubectl delete tenant acme` triggers cascading deletion of every namespace
   (and, transitively, everything in them) via the garbage collector — **no
   finalizer required**.
2. Removing a namespace from `spec.namespaces` deletes it on the next pass.
   Pruning lists namespaces by the tenant label and deletes those that are no
   longer desired **and** carry a controller `ownerReference` to this Tenant.
   A namespace that is merely labeled (for example as a hint to the
   allow-same-tenant policy) but was never adopted is left alone.

### Adoption of existing namespaces

`reconcileNamespace` refuses to take over a namespace that already exists
unless it carries `platform.hariboddapati.dev/tenant=<tenant>`. Without this
rule a self-service Tenant could list `kubtenant-system` or `monitoring`,
receive `admin` inside it, and have it garbage-collected along with the
tenant. The Tenant reports `Error` with the offending namespace in the `Ready`
condition. A cluster admin opts a namespace in by labeling it; the next
reconcile then sets the owner reference and applies the guardrails.

Avoiding finalizers is a deliberate simplicity choice: finalizers introduce
"stuck terminating" failure modes and require careful ordering. Owner references
push that responsibility to the built-in garbage collector.

## The guardrails

For each namespace listed in `spec.namespaces`, the controller ensures:

| Object | Name | Purpose |
| --- | --- | --- |
| `Namespace` | *(the name)* | Labeled `platform.hariboddapati.dev/tenant=<tenant>` so policies and selectors can target it. When `spec.podSecurity` is set, also labeled `pod-security.kubernetes.io/enforce=<level>` plus an annotation recording that the operator wrote it, so clearing the field removes only a label the operator owns. |
| `ResourceQuota` | `kubtenant-quota` | Aggregate ceiling on `limits.cpu`, `limits.memory`, `pods`. |
| `LimitRange` | `kubtenant-limits` | Default container requests/limits and maxima, plus PVC size bounds. |
| `NetworkPolicy` | `kubtenant-default-deny-ingress` | Denies all ingress **and egress** by default (name kept for upgrade continuity). |
| `NetworkPolicy` | `kubtenant-allow-same-tenant` | Re-allows ingress from and egress to namespaces sharing the tenant label. |
| `NetworkPolicy` | `kubtenant-allow-dns` | Allows egress to `kube-system` on 53/udp and 53/tcp so lookups keep working. |
| `RoleBinding` | `kubtenant-owners` | Binds `spec.owners` to `spec.ownerRole` (default `admin`), namespace-scoped. |
| `ResourceQuota` | `kubtenant-priority-restrict` | When `spec.priorityClass.restrict` is set, forbids pods that name any PriorityClass other than the tenant's own. |

Cluster-scoped, once per tenant:

| Object | Name | Purpose |
| --- | --- | --- |
| `PriorityClass` | `kubtenant-<tenant>` | The tenant's scheduling priority (`spec.priorityClass.value`, capped below system classes). |

## Multi-tenancy threat model

`kubtenant` implements **soft multi-tenancy** — appropriate for tenants within a
single organization (teams, environments), *not* for mutually hostile tenants.
Explicitly:

- **Network.** Default-deny ingress means a tenant's pods are unreachable from
  other tenants unless they share the tenant label. This is namespace-level
  isolation, enforced by the cluster's CNI; it assumes a `NetworkPolicy`-capable
  CNI (Calico, Cilium, etc.).
- **Resources.** Quotas and limit ranges bound the blast radius of a noisy
  neighbor but do not provide hardware isolation. Node-level isolation
  (taints, separate node pools) is out of scope and composable on top.
- **RBAC.** Owners receive the built-in `admin` role *bound at namespace scope*,
  never `cluster-admin`. They cannot see or touch other tenants' namespaces.
  Note that `admin` and `edit` include create/update/delete on
  `networkpolicies`, so an owner can add an allow-all policy inside their own
  namespace: network isolation protects tenants from *each other*, not from
  their own owners. Use `ownerRole: view` or an admission policy if owners
  must not be able to relax it.
- **Operator privileges.** The manager holds only `get/list/watch` on Tenants
  (plus `tenants/status`), write access to the child kinds it manages, and the
  narrow `bind` verb on the `admin`, `edit` and `view` ClusterRoles.
- **Not covered.** Kernel/container-escape isolation (use gVisor/Kata),
  API-server priority & fairness, and admission policy (compose with Kyverno or
  Gatekeeper) are intentionally left to dedicated tools.

## Status & observability

`Tenant.status` carries:

- `phase`: `Pending` → `Active` → `Error`.
- `namespaces`: the namespaces reconciled on the last successful pass.
- `observedGeneration`: the `.metadata.generation` the status reflects, so
  clients can tell whether the controller has caught up.
- `conditions`: a standard `Ready` condition with a machine-readable `reason`
  and human-readable `message`.

## Known limitations / future work

- No admission webhook; spec validation relies on the CRD OpenAPI schema and
  CEL rules generated from kubebuilder markers. That is enough for the current
  schema, and `v1alpha1` → `v1beta1` needed no conversion webhook because the
  schemas are identical.
- The adoption rule is label-based. An admin who labels a namespace with a
  tenant's label purely as a NetworkPolicy hint has, by that act, also allowed
  the tenant to adopt it by listing it in `spec.namespaces`.
- Helm never upgrades the contents of `crds/`. When a release adds an API
  version or field, run `kubectl apply -f charts/kubtenant/crds/` (or use the
  release's `install.yaml`) before `helm upgrade`.

## Testing

- `make test` runs fake-client unit tests for the reconciler's pure logic,
  guardrail removal, adoption refusal, PSS label ownership, pruning, metrics
  cleanup, status no-op skipping and the quota predicate.
- `make test-integration` runs the controller against a real `kube-apiserver`
  via envtest, with the same label-filtered cache as production: CEL
  validation, provisioning, watch-driven self-healing, pruning, guardrail
  removal, adoption refusal and cross-version reads.
- `make demo` runs the kind e2e used in CI: build, `helm install`, provision,
  self-heal, prune, with real namespace finalization and owner-reference GC.
