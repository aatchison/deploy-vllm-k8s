package controllers

import (
	"context"
	"fmt"
	"net"
	"reflect"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/aatchison/deploy-vllm-k8s/operator/internal/vllm"
)

// toApplyConfiguration converts a typed Kubernetes object into a
// runtime.ApplyConfiguration suitable for client.Client.Apply.
//
// controller-runtime v0.24 deprecated the old "patch with PatchType=Apply"
// path in favor of a dedicated Apply method that takes either a generated
// applyconfigurations type (one per kind) or an unstructured-wrapped
// configuration. Generating typed apply configs for our internal builders
// would force vllm.BuildDeployment / BuildService to switch from typed
// Deployment/Service to per-kind apply types — a much larger refactor than
// the deprecation actually requires.
//
// We instead route the existing typed builders through DefaultUnstructuredConverter
// and wrap the result via client.ApplyConfigurationFromUnstructured. The wire-level
// payload is identical to what the deprecated client.Apply Patch produced (a JSON
// body with TypeMeta, ObjectMeta, Spec), so SSA semantics — FieldOwner ownership,
// ForceOwnership conflict resolution — are preserved.
//
// The function intentionally requires the caller-supplied object to have its
// TypeMeta filled in: BuildDeployment / BuildService both stamp APIVersion+Kind
// already, and an apply payload missing those fields fails server-side with a
// "MissingApiVersion" error rather than the obvious nil-deref.
func toApplyConfiguration(obj runtime.Object) (runtime.ApplyConfiguration, error) {
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, fmt.Errorf("convert to unstructured: %w", err)
	}
	return client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: u}), nil
}

// applyIfChanged issues the SSA apply of ac only when the live object at the
// desired object's key does not already satisfy every field of the desired
// configuration. `live` must be a fresh zero-valued object of the same type
// as `desired`; it is populated by the comparison read and not used after.
//
// Why (item 250 / the Kyverno report-churn investigation): both instance
// controllers re-apply the Deployment and the Service on every reconcile.
// For an instance in a steady state (Ready, or deliberately scaled to zero)
// those applies are storage-level no-ops — the API server persists nothing
// and resourceVersion does not move — but each one is still a full write
// request that passes through every admission webhook. Kyverno turns each of
// those requests into ~4 EphemeralReports, so the operator's no-op applies
// drove the large majority of the cluster's report churn and direct API
// writes (~1 reconcile/min/instance × 3 write requests, forever, per
// instance). Skipping the request when the live object already realizes the
// desired state takes steady-state reconciles to zero writes while keeping
// drift correction: any difference in an operator-rendered field fails the
// comparison and the apply is re-issued.
//
// The comparison reads through the same informer cache the rest of the
// reconcile uses. Cache staleness can only ever cause a spurious "apply
// needed" (harmless — SSA applies are idempotent); a write that drifts an
// object fires its Owns() watch, which re-reconciles against the updated
// cache, so a skipped apply cannot silently strand drift.
//
// Fallback: when the object does not exist, or the live object cannot be
// read or converted, the apply is issued unconditionally — the pre-fix
// behaviour is preserved for every case the comparison cannot prove safe to
// skip.
func applyIfChanged(ctx context.Context, c client.Client, live, desired client.Object, ac runtime.ApplyConfiguration) error {
	apply := func() error {
		return c.Apply(ctx, ac, fieldOwner, client.ForceOwnership)
	}
	desiredU, ok := unstructuredContent(ac)
	if !ok {
		return apply()
	}
	key := client.ObjectKeyFromObject(desired)
	if err := c.Get(ctx, key, live); err != nil {
		if !apierrors.IsNotFound(err) {
			log.FromContext(ctx).V(1).Info("applyIfChanged: live read failed, applying unconditionally",
				"key", key, "error", err.Error())
		}
		return apply()
	}
	// Typed Gets come back with TypeMeta cleared, while the apply
	// configuration carries apiVersion/kind (the builders stamp them).
	// Re-stamp the GVK we just fetched by so the comparison sees the same
	// identity fields on both sides instead of a permanent false mismatch.
	live.GetObjectKind().SetGroupVersionKind(desired.GetObjectKind().GroupVersionKind())
	liveU, err := runtime.DefaultUnstructuredConverter.ToUnstructured(live)
	if err != nil {
		log.FromContext(ctx).V(1).Info("applyIfChanged: live conversion failed, applying unconditionally",
			"key", key, "error", err.Error())
		return apply()
	}
	if satisfiedBy(liveU, desiredU) {
		log.FromContext(ctx).V(1).Info("ssa apply skipped, live object already satisfies desired state",
			"key", key)
		return nil
	}
	return apply()
}

// unstructuredContent recovers the unstructured map wrapped by
// client.ApplyConfigurationFromUnstructured. The bool is false for any other
// ApplyConfiguration implementation — callers must treat that as
// "cannot compare", never as "empty".
func unstructuredContent(ac runtime.ApplyConfiguration) (map[string]any, bool) {
	u, ok := ac.(interface{ UnstructuredContent() map[string]any })
	if !ok {
		return nil, false
	}
	return u.UnstructuredContent(), true
}

// satisfiedBy reports whether the live object already realizes every field
// the desired apply configuration asserts. It is the gate that lets the
// controllers skip an SSA apply whose effect is already present.
//
// The comparison is a one-way subset check ("desired ⊆ live"), tuned to the
// two ways a live Kubernetes object legitimately differs from what the
// operator rendered:
//
//  1. Extra live fields — server-side defaults (spec.revisionHistoryLimit,
//     strategy.type, container terminationMessagePath/Policy, port protocol),
//     status, and API-server-managed metadata (resourceVersion, uid,
//     generation, managedFields). These are present in live but absent from
//     desired; they are ignored, because the operator only ever asserts what
//     its builders render.
//  2. Fields the operator did not assert — a nil pointer or nil slice renders
//     as JSON null on the desired side (e.g. an unset optional field, an empty
//     conditional list). A null/empty desired value means "the operator makes
//     no claim here", so any live value (or absence) satisfies it. This is what
//     keeps API-server defaults from masquerading as permanent drift.
//
// Maps recurse. Lists require the same length and compare element-by-element
// with the same subset rules — NOT reflect.DeepEqual — because the API server
// injects defaults *inside* list elements (every container gains
// terminationMessagePath/Policy, every port gains protocol, a NodePort service
// gains an allocated nodePort). Exact equality would therefore mismatch on a
// perfectly healthy object and re-apply forever; per-element subset comparison
// still catches any field the operator *did* render drifting.
//
// The comparison is deliberately conservative in the safe direction: anything
// it cannot prove satisfied reads as "apply needed" (an idempotent SSA apply,
// i.e. the pre-fix behaviour), never as "skip a change that is needed".
//
// Known limitation: proving "desired ⊆ live" is not the same as proving SSA
// set-equality. A subtractive builder change — a field an earlier render set
// and the current render no longer sets — is not detected here (the stale live
// value satisfies the now-absent desired field). Every conditional field in the
// current builders lives inside a list (api-key volume/command, lmcache
// sidecar/volume, mamba and LoRA flags in args, env passthrough, service ports),
// and a list whose length shrinks is caught by the length check, so the practical
// exposure is limited to a top-level scalar a future builder stops setting; the
// next detected diff re-issues a full SSA apply that reconciles ownership.
func satisfiedBy(live, desired map[string]any) bool {
	return satisfiedMap(live, desired)
}

// satisfiedMap reports whether live satisfies every asserted field of desired.
func satisfiedMap(live, desired map[string]any) bool {
	for k, dv := range desired {
		lv, present := live[k]
		if dv == nil {
			// Operator asserts no value for this field; don't care.
			continue
		}
		if !present {
			// Absent from live. Only acceptable when the operator rendered an
			// empty container (there was nothing to assert in the first place).
			if isEmptyContainer(dv) {
				continue
			}
			return false
		}
		if !satisfiedValue(lv, dv) {
			return false
		}
	}
	return true
}

// satisfiedValue reports whether live satisfies desired for a single JSON
// value (map, list, or scalar).
func satisfiedValue(live, desired any) bool {
	if desired == nil {
		return true
	}
	switch d := desired.(type) {
	case map[string]any:
		l, ok := live.(map[string]any)
		if !ok {
			return false
		}
		return satisfiedMap(l, d)
	case []any:
		l, ok := live.([]any)
		if !ok {
			return false
		}
		if len(l) != len(d) {
			return false
		}
		for i := range d {
			if !satisfiedValue(l[i], d[i]) {
				return false
			}
		}
		return true
	default:
		// Scalars (string, bool, int64, float64). Both sides are produced by
		// DefaultUnstructuredConverter.ToUnstructured, so numeric types agree.
		return reflect.DeepEqual(live, desired)
	}
}

// isEmptyContainer reports whether v is an empty map or empty list — the only
// desired values whose absence from live is acceptable.
func isEmptyContainer(v any) bool {
	switch t := v.(type) {
	case map[string]any:
		return len(t) == 0
	case []any:
		return len(t) == 0
	}
	return false
}

// resolveServiceEndpoint returns the user-facing URL for a vLLM Service.
// Issue #75 made the Service type configurable; the prior NodePort-only path
// is now one branch of three:
//
//   - LoadBalancer: prefer .status.loadBalancer.ingress[0].IP, then .Hostname.
//     If neither is populated (the LB is still provisioning), return the
//     in-cluster DNS form so consumers at least have a working URL.
//   - NodePort:     fall back to the existing nodeIP:nodePort path computed
//     by the caller (nodePortFallback).
//   - ClusterIP:    return http://<svc>.<ns>.svc:<port>/v1 — only reachable
//     from inside the cluster, but that's the contract of ClusterIP.
//
// The function takes the actual Service (re-read after SSA apply) so the
// branch decision matches what's on the API server, not what we tried to
// SSA-apply.
func endpointURL(host string, port int32) string {
	return "http://" + net.JoinHostPort(host, strconv.Itoa(int(port))) + "/v1"
}

func resolveServiceEndpoint(svc *corev1.Service, actualNodePort int32, nodePortFallback string) string {
	if svc == nil {
		return ""
	}
	switch svc.Spec.Type {
	case corev1.ServiceTypeLoadBalancer:
		for _, ing := range svc.Status.LoadBalancer.Ingress {
			if ing.IP != "" {
				return endpointURL(ing.IP, vllm.HTTPPort)
			}
			if ing.Hostname != "" {
				return endpointURL(ing.Hostname, vllm.HTTPPort)
			}
		}
		// Cloud LB still provisioning. Fall through to cluster-DNS form so
		// status.endpoint isn't blank for the entire window.
		return fmt.Sprintf("http://%s.%s.svc:%d/v1", svc.Name, svc.Namespace, vllm.HTTPPort)
	case corev1.ServiceTypeNodePort:
		return nodePortFallback
	default: // ClusterIP and any unrecognised type → cluster DNS.
		return fmt.Sprintf("http://%s.%s.svc:%d/v1", svc.Name, svc.Namespace, vllm.HTTPPort)
	}
}
