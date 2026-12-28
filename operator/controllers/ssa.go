package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"reflect"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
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

// desiredHashAnnotation carries the deterministic hash of the desired content
// the operator last successfully applied to an object. It lives ON the applied
// object, so the marker advances atomically with the write it describes: a
// failed apply never records it, and the next reconcile retries.
const desiredHashAnnotation = "vllm.aatchison.io/desired-hash"

// lastApplyTimeAnnotation records the RFC3339 timestamp of the operator's last
// successful SSA apply of an object. Like desiredHashAnnotation it is a marker,
// not desired content: it is excluded from the content hash (see
// contentWithoutMarkers) so stamping a fresh time on every apply cannot move the
// hash, and it rides the same SSA write so the marker advances atomically with
// the apply it describes. It backs the resync safety net in applyIfChanged.
const lastApplyTimeAnnotation = "vllm.aatchison.io/last-applied-at"

// applyResyncPeriod bounds the resync safety net: even when the content hash
// matches and the subset comparison is satisfied, applyIfChanged re-applies once
// this long has elapsed since its last apply. The subset comparison is a
// conservative one-way check — it proves every field this render asserts is
// present in live, but it cannot see every way live can differ (an extra key in
// a granular list element, a field the operator no longer renders that the hash
// also missed). Forcing an apply on this period guarantees any such drift is
// corrected within the period instead of being skipped forever, while still
// cutting steady-state writes from one per reconcile (~every 6s) to one per
// period. A value that is too small re-introduces write churn; too large widens
// the window in which missed drift survives. 10 minutes is the reviewed
// compromise.
const applyResyncPeriod = 10 * time.Minute

// resyncRetryDelay is the short, strictly positive requeue used when a resync
// deadline is due or has already passed by the time the reconcile finishes
// scheduling it. controller-runtime only schedules a delayed item for a
// strictly positive RequeueAfter and FORGETS a request whose RequeueAfter is 0
// (v0.24 controller.go: the success branch enqueues only on Requeue ||
// RequeueAfter > 0). A child deadline can cross between applyIfChanged's
// freshness check and the controller's return — the reconcile reads both children
// again and computes the delay after the Deployment may already have been due for
// a moment — and a forward clock jump can do the same. Returning 0 there would
// drop a quiet Ready key past the ten-minute promise, and the one-minute poll
// paths would lose their poll through min(delay, time.Minute) (review
// vllmop-189-nld P2). One second requeues promptly so the next reconcile issues
// the due apply, which re-stamps the marker and returns to the regular cadence.
const resyncRetryDelay = 1 * time.Second

// applyIfChanged issues the SSA apply of ac only when the live object at the
// desired object's key does not already reflect the desired configuration.
// `live` must be a fresh zero-valued object of the same type as `desired`; it
// is populated by the comparison read and not used after.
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
// Three gates decide the outcome. A skip requires the hash to match AND the
// subset comparison to pass; the resync gate can force an apply regardless:
//
//  1. Content hash. applyIfChanged stamps desiredHashAnnotation onto the
//     apply payload with the SHA-256 of this render's desired content
//     (computed WITHOUT the annotation, so the value is a fixed point across
//     reconciles). The skip requires the live object to carry that same hash.
//     This is what catches SUBTRACTIVE renders — a field an earlier render
//     asserted and this one no longer does (e.g. memoryRequest/memoryLimit
//     overrides cleared to "", a probe removed from a preset) — which the
//     subset comparison alone cannot see, because it only walks desired keys.
//     Because the marker travels with the object, a failed apply leaves the
//     old hash in place and the next reconcile re-applies; objects created
//     before this gate existed carry no annotation, so the first reconcile
//     after a rollout issues one apply that stamps it, then settles.
//  2. Subset comparison (satisfiedBy). Catches DRIFT — the live object
//     changed out-of-band while the hash stayed current — and any additive or
//     modified render the hash gate alone would also catch, kept for the
//     fields the hash cannot localize.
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
//
// The returned time.Time is the next resync deadline for this object: when the
// skip gates pass, the marker's last-apply time plus applyResyncPeriod; when an
// apply was issued (or could not be compared), the apply time plus the period.
// Callers schedule the object's next reconcile by the EARLIEST child deadline so
// the resync net fires even when nothing else wakes the controller — a Ready
// workload with no other scheduled requeue would otherwise keep drift past the
// period (review vllmop-189-nlc P2). A zero time means "no deadline"; combine
// with nextResyncIn to pick the earliest across children.
func applyIfChanged(ctx context.Context, c client.Client, live, desired client.Object, ac runtime.ApplyConfiguration) (time.Time, error) {
	stampTime := time.Now()
	apply := func() error {
		return c.Apply(ctx, ac, fieldOwner, client.ForceOwnership)
	}
	desiredU, ok := unstructuredContent(ac)
	if !ok {
		err := apply()
		return stampTime.Add(applyResyncPeriod), err
	}
	// Stamp the fixed-point content hash and the last-apply timestamp onto the
	// payload (the map is owned by this freshly built apply configuration;
	// mutating it here is the only way the annotations ride the SSA write). The
	// hash is computed BEFORE either marker is stamped, and both markers are
	// excluded from the digest (contentWithoutMarkers), so the hash is a fixed
	// point across reconciles even though the timestamp changes on every apply.
	hash, err := desiredContentHash(desiredU)
	if err != nil {
		// Cannot fingerprint this render — do not guess. Pre-fix behaviour.
		err = apply()
		return stampTime.Add(applyResyncPeriod), err
	}
	stampDesiredHash(desiredU, hash)
	stampLastApplyTime(desiredU, stampTime)

	key := client.ObjectKeyFromObject(desired)
	if err := c.Get(ctx, key, live); err != nil {
		if !apierrors.IsNotFound(err) {
			log.FromContext(ctx).V(1).Info("applyIfChanged: live read failed, applying unconditionally",
				"key", key, "error", err.Error())
		}
		err := apply()
		return stampTime.Add(applyResyncPeriod), err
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
		err = apply()
		return stampTime.Add(applyResyncPeriod), err
	}
	// Gate 1: the live object must have been last applied with exactly this
	// desired content. A missing or stale annotation means the render changed
	// (possibly subtractively) or the object predates the annotation.
	if liveHash, ok := desiredHashOf(liveU); !ok || liveHash != hash {
		err := apply()
		return stampTime.Add(applyResyncPeriod), err
	}
	// Gate 2: the resync safety net. Even with a matching hash and a subset
	// comparison that passes, force an apply once applyResyncPeriod has elapsed
	// since the last apply. The subset check is one-way — it proves every field
	// this render asserts is present in live, but cannot see every way live can
	// differ — so this bounds how long any drift the comparator misses survives
	// instead of letting a false skip strand it forever, while still cutting
	// steady-state writes from one per reconcile to one per period.
	if resyncOverdue(liveU) {
		log.FromContext(ctx).V(1).Info("ssa apply re-issued: last apply older than resync period",
			"key", key, "resyncPeriod", applyResyncPeriod.String())
		err := apply()
		return stampTime.Add(applyResyncPeriod), err
	}
	// Gate 3: the live object must still realize every asserted field
	// (drift correction). The marker annotations are stripped from the desired
	// side first: they are operational markers, not asserted content, and
	// lastApplyTimeAnnotation in particular has no fixed point (it is re-stamped
	// on every apply), so leaving it in the comparison would mismatch the live
	// marker on every reconcile and force an apply forever. Both markers are
	// still verified by their own gates above (Gate 1 hash, Gate 2 resync).
	if satisfiedBy(liveU, contentWithoutMarkers(desiredU)) {
		log.FromContext(ctx).V(1).Info("ssa apply skipped, live object already satisfies desired state",
			"key", key)
		// Skip: the next resync deadline is the live marker's last-apply time
		// plus the period, so a Ready workload requeues exactly when the net
		// would fire rather than waiting for some other event to trigger it.
		// A marker that is in the future or unparseable is treated as overdue by
		// resyncOverdue (Gate 2), so it never lands here; fall back to the period
		// if the read is somehow missing a marker.
		return skipResyncDeadline(liveU), nil
	}
	err = apply()
	return stampTime.Add(applyResyncPeriod), err
}

// skipResyncDeadline returns the next resync deadline for a live object whose
// skip gates passed: its last-apply marker time plus applyResyncPeriod. When the
// marker is missing or unparseable the period is used as a safe lower bound (the
// skip path only runs after Gate 2, which treats such a marker as overdue, so
// this is defensive).
func skipResyncDeadline(liveU map[string]any) time.Time {
	if ts, ok := lastApplyTimeOf(liveU); ok {
		return ts.Add(applyResyncPeriod)
	}
	return time.Now().Add(applyResyncPeriod)
}

// nextResyncIn returns how long until the earliest of the given resync
// deadlines, for scheduling a reconcile's RequeueAfter. A deadline that is due or
// has passed yields resyncRetryDelay — a short, strictly positive delay, never 0,
// because controller-runtime forgets a request whose RequeueAfter is 0 (see
// resyncRetryDelay). A deadline beyond the period (or no deadline at all — a zero
// time) yields the full period, so a stray future marker can never push the
// safety net out further than one period. When no child carries a deadline the
// full period is returned, so a Ready workload still wakes to re-check its own
// resync.
func nextResyncIn(now time.Time, deadlines ...time.Time) time.Duration {
	earliest := time.Time{}
	for _, d := range deadlines {
		if d.IsZero() {
			continue
		}
		if earliest.IsZero() || d.Before(earliest) {
			earliest = d
		}
	}
	if earliest.IsZero() {
		return applyResyncPeriod
	}
	d := earliest.Sub(now)
	if d <= 0 {
		// Due or passed: requeue promptly with a positive delay so the request is
		// not forgotten (a 0 RequeueAfter is dropped by the workqueue).
		return resyncRetryDelay
	}
	if d > applyResyncPeriod {
		return applyResyncPeriod
	}
	return d
}

// desiredContentHash returns the SHA-256 (hex) of the canonical JSON of the
// desired content, EXCLUDING the marker annotations (desiredHashAnnotation and
// lastApplyTimeAnnotation) so the stamped values are fixed points: hashing the
// content of the previous render (markers included) would never match the
// content of the next one, and lastApplyTimeAnnotation changes on every apply.
// encoding/json sorts map keys at every level, so the byte string — and
// therefore the hash — is deterministic for identical content.
func desiredContentHash(u map[string]any) (string, error) {
	b, err := json.Marshal(contentWithoutMarkers(u))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// contentWithoutMarkers returns u with metadata.annotations minus the marker
// annotations (desiredHashAnnotation, lastApplyTimeAnnotation), copying only the
// maps it modifies so the caller's object is never mutated. All other nesting is
// shared (read-only) — the annotation chain is the only part applyIfChanged ever
// rewrites, and the markers are the only annotations it writes.
func contentWithoutMarkers(u map[string]any) map[string]any {
	clone := make(map[string]any, len(u))
	for k, v := range u {
		clone[k] = v
	}
	meta, ok := clone["metadata"].(map[string]any)
	if !ok {
		return clone
	}
	metaClone := make(map[string]any, len(meta))
	for k, v := range meta {
		metaClone[k] = v
	}
	if ann, ok := metaClone["annotations"].(map[string]any); ok {
		_, hasHash := ann[desiredHashAnnotation]
		_, hasTime := ann[lastApplyTimeAnnotation]
		if hasHash || hasTime {
			annClone := make(map[string]any, len(ann))
			for k, v := range ann {
				if k == desiredHashAnnotation || k == lastApplyTimeAnnotation {
					continue
				}
				annClone[k] = v
			}
			if len(annClone) == 0 {
				// The markers were the only entries: drop the key entirely so
				// the digest matches the pre-stamp content (fixed point).
				delete(metaClone, "annotations")
			} else {
				metaClone["annotations"] = annClone
			}
		}
	}
	clone["metadata"] = metaClone
	return clone
}

// stampDesiredHash sets metadata.annotations[desiredHashAnnotation] = hash on
// u, creating the maps as needed. u is the apply configuration's own content
// map, so the annotation rides the SSA write.
func stampDesiredHash(u map[string]any, hash string) {
	meta, ok := u["metadata"].(map[string]any)
	if !ok {
		meta = make(map[string]any)
		u["metadata"] = meta
	}
	ann, ok := meta["annotations"].(map[string]any)
	if !ok {
		ann = make(map[string]any)
		meta["annotations"] = ann
	}
	ann[desiredHashAnnotation] = hash
}

// desiredHashOf reads metadata.annotations[desiredHashAnnotation]; the bool
// is false when the object carries no annotation (e.g. it predates the gate).
func desiredHashOf(u map[string]any) (string, bool) {
	meta, ok := u["metadata"].(map[string]any)
	if !ok {
		return "", false
	}
	ann, ok := meta["annotations"].(map[string]any)
	if !ok {
		return "", false
	}
	v, ok := ann[desiredHashAnnotation].(string)
	return v, ok
}

// stampLastApplyTime sets metadata.annotations[lastApplyTimeAnnotation] to t
// (RFC3339, UTC) on u, creating the maps as needed. u is the apply
// configuration's own content map, so the marker rides the SSA write and
// advances atomically with the apply it describes.
func stampLastApplyTime(u map[string]any, t time.Time) {
	meta, ok := u["metadata"].(map[string]any)
	if !ok {
		meta = make(map[string]any)
		u["metadata"] = meta
	}
	ann, ok := meta["annotations"].(map[string]any)
	if !ok {
		ann = make(map[string]any)
		meta["annotations"] = ann
	}
	ann[lastApplyTimeAnnotation] = t.UTC().Format(time.RFC3339)
}

// lastApplyTimeOf reads metadata.annotations[lastApplyTimeAnnotation] as a
// time; the bool is false when the object carries no marker or it does not
// parse (e.g. it predates the resync gate).
func lastApplyTimeOf(u map[string]any) (time.Time, bool) {
	meta, ok := u["metadata"].(map[string]any)
	if !ok {
		return time.Time{}, false
	}
	ann, ok := meta["annotations"].(map[string]any)
	if !ok {
		return time.Time{}, false
	}
	v, ok := ann[lastApplyTimeAnnotation].(string)
	if !ok {
		return time.Time{}, false
	}
	ts, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, false
	}
	return ts, true
}

// resyncOverdue reports whether the resync safety net must fire: the live
// object's last apply is at or older than applyResyncPeriod ago, or was never
// recorded (an object that predates the marker). Either way an apply is issued
// so the marker is (re-)established and any drift the subset comparison missed
// is corrected within the period. A marker in the FUTURE (age < 0) or one that
// does not parse is also treated as overdue: a future timestamp can only come
// from clock skew or a hand-edit, and letting it stand would push the next resync
// deadline out by the skew (review vllmop-189-nlc P2), so re-apply and re-stamp
// now. Equality (age == period) counts as overdue too, matching the >= that the
// skip's deadline arithmetic uses.
func resyncOverdue(liveU map[string]any) bool {
	ts, ok := lastApplyTimeOf(liveU)
	if !ok {
		return true
	}
	age := time.Since(ts)
	return age < 0 || age >= applyResyncPeriod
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

// atomicFieldPaths lists object-content paths (dot-separated from the object
// root) whose value the API server treats as a SINGLE ATOMIC unit: server-side
// apply replaces the whole value and never merges it key-wise or element-wise.
// For these paths the skip comparison must demand exact equality instead of the
// one-way subset check used everywhere else.
//
// Why: the subset check ("desired ⊆ live") is blind to EXTRA live entries. For
// a mergeable field that is safe — the extra entry is a server default or
// another manager's addition that SSA would preserve anyway. For an atomic
// field it is not safe: an extra entry changes the field's meaning. The
// canonical case is Service spec.selector, which the v1 OpenAPI schema marks
// atomic: BuildService renders the complete selector ({"app": instanceName}),
// the API server injects no defaults into it, and a single hand-added key that
// matches no pod empties the Service's endpoints — yet every desired key still
// matches, so the subset gate would skip forever and leave the Service broken
// (review vllmop-189-nla P1). Exact equality forces exactly one corrective
// apply, whose forced SSA restores the whole selector map. spec.selector is
// rendered by BuildDeployment as well (a LabelSelector); it is the Deployment's
// immutable pod-selection identity and likewise takes no server defaults, so it
// is compared exactly too.
//
// The credential projections are the second member of this class. Both instance
// controllers render a Deployment whose HF-token (and optional API-key) volume
// is a SecretVolumeSource whose Items the builder emits as a complete
// []KeyToPath{key, path} — no per-item Mode, which the file inherits from the
// volume's DefaultMode (0400). The v1 OpenAPI schema marks
// SecretVolumeSource.Items an atomic list (x-kubernetes-list-type: atomic), and
// the API server injects no per-item default, so an item's optional Mode is an
// EXTRA live key. The subset comparison walks only desired keys, so it cannot
// see that extra key: a second field manager adding mode 0777 to an item leaves
// the desired hash, list length, key, path and volume default unchanged, and the
// skip gate would suppress the correction forever, leaving the credential file
// world-readable to anything with access to the mount (review vllmop-189-nlb
// P2). Exact equality on the items list forces exactly one corrective apply,
// whose forced SSA restores the rendered items (dropping the override), and the
// next reconcile skips. volumes is a granular list (merge key name), so every
// volume element inherits the list's path and the items path below is stable
// across all of them; the non-secret volumes (models, dshm) carry no secret key
// and never reach it.
//
// Criteria for adding a path here: (a) the operator's builder renders the field
// as a complete value, (b) the API server injects no defaults inside it (exact
// equality must not mismatch a healthy object), and (c) an extra live entry
// would change the field's semantics. Fields failing (b) — containers, ports,
// tolerations, and the env list as a whole — keep the tolerant per-element subset
// comparison. Any atomic field the builder renders but that is not listed here is
// still corrected within applyResyncPeriod by the resync safety net in
// applyIfChanged, so a missed path is a bounded delay, not a permanent skip.
//
// The env key references are the third member of this class. A preset can supply
// EnvVar references (builder merges them via MergeEnv), and the v1 OpenAPI schema
// marks ConfigMapKeySelector and SecretKeySelector atomic. For a rendered
// required reference {name, key} a second manager can add optional: true — an
// EXTRA live key the one-way subset comparison cannot see, since it walks only
// desired keys. That flips a required configuration reference to optional, so a
// newly created pod can start with configuration the preset requires missing,
// while existing pods stay Ready and the desired hash stays current (review
// vllmop-189-nld P2). The env LIST still uses the tolerant per-element subset
// comparison (it is a granular list and a changed env name is ordinary drift the
// hash gate covers), but each key reference under valueFrom is compared as a
// whole atomic value: containers is a granular list whose elements inherit its
// path, so the path below is stable across every container. The API server
// injects no default inside a key reference, so exact equality does not mismatch
// a healthy object.
//
// The Downward API env selectors are the fourth member of this class, and the
// first whose exact comparison must apply Kubernetes default semantics. A
// preset can render EnvVar valueFrom references to ResourceFieldSelector
// (Downward API container resources, e.g. limits.memory with an explicit 1Mi
// divisor) and ObjectFieldSelector (Downward API fields, e.g. metadata.name);
// both are atomic in the v1 schema (+structType=atomic). A valid desired
// reference can leave containerName unset — the kubelet then reads the CURRENT
// container's resource — and a second manager adding only containerName passes
// the subset gate: the API's env-selector validation accepts any container name
// without checking membership, and the kubelet resolves a nonempty name against
// the pod and fails the pod when it cannot find it. The builder uses the
// Recreate strategy, so an unrepaired bad name can take the serving pod down
// before its replacement can start (review vllmop-189-nle P2). Unlike the
// members above, these two selectors carry optional fields the control plane
// gives defaults to — a ResourceFieldSelector divisor the render leaves unset
// means the default "1" to the kubelet (ExtractContainerResourceValue
// substitutes exactly that, and validation treats zero as unset), and an
// ObjectFieldSelector apiVersion the render leaves empty is defaulted to "v1"
// on write (SetDefaults_ObjectFieldSelector) — so exact equality alone would
// mismatch a healthy object and re-apply forever. Their comparison
// (atomicValuesEqual) applies those defaults to both sides first; containerName,
// resource and fieldPath are compared exactly.
//
// The paths are named constants because atomicValuesEqual dispatches the
// default-semantics comparisons on the two Downward API selector paths: the
// strings must not drift apart from the map entries.
const (
	// spec.selector: the Service's pod-selection identity; BuildDeployment
	// renders the same LabelSelector on the Deployment.
	selectorPath = "spec.selector"
	// secretItemsPath: the HF-token and API-key credential projections. The
	// path is the same for both volumes because volumes is a granular list and
	// its elements inherit the list path.
	secretItemsPath = "spec.template.spec.volumes.secret.items"
	// The env valueFrom key references. The paths are stable across every
	// container because containers is a granular list and its elements inherit
	// the list path. ConfigMapKeySelector and SecretKeySelector are atomic in
	// the v1 schema; an added optional: true on a required reference must not
	// be skipped while the marker is fresh.
	configMapKeyRefPath = "spec.template.spec.containers.env.valueFrom.configMapKeyRef"
	secretKeyRefPath    = "spec.template.spec.containers.env.valueFrom.secretKeyRef"
	// The env valueFrom Downward API selectors. Atomic in the v1 schema, but
	// unlike the members above they carry optional fields the control plane
	// gives defaults to, so their comparison applies those defaults first
	// (atomicValuesEqual).
	resourceFieldRefPath = "spec.template.spec.containers.env.valueFrom.resourceFieldRef"
	fieldRefPath         = "spec.template.spec.containers.env.valueFrom.fieldRef"
)

var atomicFieldPaths = map[string]bool{
	selectorPath:        true,
	secretItemsPath:     true,
	configMapKeyRefPath: true,
	secretKeyRefPath:    true,
	// Downward API env selectors (see the doc above): a second manager adding
	// containerName to a desired resource reference must not be skipped while
	// the marker is fresh — under the Recreate strategy a bad name can stop the
	// replacement pod from starting.
	resourceFieldRefPath: true,
	fieldRefPath:         true,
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
// The one exception is a field the API server treats as atomic (see
// atomicFieldPaths): there the subset check is unsafe because an EXTRA live
// entry changes the field's meaning, so those paths demand exact equality —
// for the two Downward API env selectors, exact equality with the Kubernetes
// default semantics applied to both sides first (see atomicValuesEqual). Four
// cases matter — Service/Deployment spec.selector (a hand-added selector key
// that matches no pod would otherwise be skipped forever, leaving the Service
// with zero endpoints, review vllmop-189-nla P1), the credential projection
// volumes[].secret.items (a second manager adding an item mode 0777 would
// otherwise leave the token file world-readable, review vllmop-189-nlb P2),
// the env valueFrom ConfigMap/Secret key references (a second manager adding
// optional: true to a required reference would otherwise let a new pod start
// without required configuration, review vllmop-189-nld P2), and the env
// valueFrom Downward API resource/field selectors (a second manager adding
// containerName to a desired resource reference would otherwise let a
// replacement pod fail to start under the Recreate strategy, review
// vllmop-189-nle P2).
//
// The comparison is deliberately conservative in the safe direction: anything
// it cannot prove satisfied reads as "apply needed" (an idempotent SSA apply,
// i.e. the pre-fix behaviour), never as "skip a change that is needed".
//
// Marker annotations are not asserted content: applyIfChanged strips them from
// the desired side (contentWithoutMarkers) before calling this, so the
// operational desiredHashAnnotation / lastApplyTimeAnnotation markers — which
// change on every apply — never masquerade as drift here.
//
// Note on subtractive renders: "desired ⊆ live" alone cannot see a field an
// earlier render asserted and the current one no longer does (the stale live
// value simply is not walked). That case is covered one layer up:
// applyIfChanged gates the skip on the desiredHashAnnotation as well, and any
// content change — a cleared memoryRequest/memoryLimit override, a probe
// removed from a preset, a builder that stops rendering a field — changes the
// hash, forcing exactly one corrective apply. satisfiedBy only has to prove
// the positive case: every field this render asserts is present in live.
func satisfiedBy(live, desired map[string]any) bool {
	return satisfiedMap("", live, desired)
}

// satisfiedMap reports whether live satisfies every asserted field of desired.
// path is the dot-separated path of this map from the object root; it is only
// used to recognize atomic fields (atomicFieldPaths).
func satisfiedMap(path string, live, desired map[string]any) bool {
	for k, dv := range desired {
		childPath := k
		if path != "" {
			childPath = path + "." + k
		}
		lv, present := live[k]
		if dv == nil {
			// Operator asserts no value for this field; don't care.
			continue
		}
		if atomicFieldPaths[childPath] {
			// Atomic field: the whole value must be identical. An extra or
			// missing live entry is a real difference, not a server default to
			// tolerate (see atomicFieldPaths). The two Downward API selectors
			// carry control-plane defaults, so their comparison applies those
			// defaults to both sides first (atomicValuesEqual).
			if !present {
				if isEmptyContainer(dv) {
					continue
				}
				return false
			}
			if !atomicValuesEqual(childPath, lv, dv) {
				return false
			}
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
		if !satisfiedValue(childPath, lv, dv) {
			return false
		}
	}
	return true
}

// satisfiedValue reports whether live satisfies desired for a single JSON
// value (map, list, or scalar). path is the dot-separated path of the value
// from the object root (list elements inherit the list's path; no atomic field
// lives inside a list, so the index is not significant).
func satisfiedValue(path string, live, desired any) bool {
	if desired == nil {
		return true
	}
	switch d := desired.(type) {
	case map[string]any:
		l, ok := live.(map[string]any)
		if !ok {
			return false
		}
		return satisfiedMap(path, l, d)
	case []any:
		l, ok := live.([]any)
		if !ok {
			return false
		}
		if len(l) != len(d) {
			return false
		}
		for i := range d {
			if !satisfiedValue(path, l[i], d[i]) {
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

// atomicValuesEqual reports whether the live and desired values of an atomic
// field are equal. Most atomic fields (spec.selector, the credential projection
// items, the env key references) take no server or kubelet defaults, so exact
// equality is the right test. The two Downward API env selectors do: a
// ResourceFieldSelector divisor the render leaves unset means the default "1"
// to the kubelet, and an ObjectFieldSelector apiVersion the render leaves empty
// is defaulted to "v1" on write. Their comparison applies those defaults to
// BOTH sides before the exact comparison, so a healthy object — live carrying
// the default the render never asked for — still skips, while any real
// difference (a containerName pointing at another or a nonexistent container,
// a changed divisor, a changed fieldPath) reads as apply needed.
func atomicValuesEqual(path string, live, desired any) bool {
	switch path {
	case resourceFieldRefPath:
		return resourceFieldSelectorsEqual(live, desired)
	case fieldRefPath:
		return objectFieldSelectorsEqual(live, desired)
	default:
		return reflect.DeepEqual(live, desired)
	}
}

// resourceFieldSelectorsEqual compares two unstructured
// ResourceFieldSelector values with Kubernetes default semantics.
//
// containerName and resource are compared exactly. An empty containerName means
// "the container running this variable" and takes no default: the API's
// env-selector validation accepts any name without checking membership, and the
// kubelet resolves a nonempty name against the pod and fails the pod when it
// cannot find it — so a live containerName the render does not assert is real
// drift, in either direction.
//
// The divisor is compared by Quantity value with the documented default applied:
// an unset divisor (missing, empty, or the zero quantity the converter
// serializes it as, "0") means "1" — the kubelet substitutes exactly that
// (pkg/api/v1/resource/helpers.go ExtractContainerResourceValue) and the API
// server's validation treats zero as unset — so it compares equal to an
// explicit "1". Any other pair of divisors must be numerically equal ("1024Ki"
// equals "1Mi"); a divisor that does not parse reads as unequal (apply needed —
// the conservative direction).
func resourceFieldSelectorsEqual(live, desired any) bool {
	lm, lok := live.(map[string]any)
	dm, dok := desired.(map[string]any)
	if !lok || !dok {
		return reflect.DeepEqual(live, desired)
	}
	if unstructuredString(lm["containerName"]) != unstructuredString(dm["containerName"]) {
		return false
	}
	if unstructuredString(lm["resource"]) != unstructuredString(dm["resource"]) {
		return false
	}
	return divisorsEqual(lm["divisor"], dm["divisor"])
}

// objectFieldSelectorsEqual compares two unstructured ObjectFieldSelector values
// with Kubernetes default semantics: fieldPath is compared exactly, and
// apiVersion with the API server's default applied — an empty apiVersion is
// defaulted to "v1" on write (SetDefaults_ObjectFieldSelector), so an unset
// apiVersion compares equal to an explicit "v1".
func objectFieldSelectorsEqual(live, desired any) bool {
	lm, lok := live.(map[string]any)
	dm, dok := desired.(map[string]any)
	if !lok || !dok {
		return reflect.DeepEqual(live, desired)
	}
	if unstructuredString(lm["fieldPath"]) != unstructuredString(dm["fieldPath"]) {
		return false
	}
	la, da := unstructuredString(lm["apiVersion"]), unstructuredString(dm["apiVersion"])
	if la == "" {
		la = "v1"
	}
	if da == "" {
		da = "v1"
	}
	return la == da
}

// unstructuredString reads a map value as a string. A missing key or a
// non-string value reads as the empty string — the JSON serialization of an
// unset optional string (omitempty) — so an unset field compares equal to an
// empty one.
func unstructuredString(v any) string {
	s, _ := v.(string)
	return s
}

// divisorsEqual compares two unstructured divisor values by Quantity value. An
// unset divisor — missing, empty, or the zero quantity "0" the converter
// serializes an unset resource.Quantity as — is the documented default "1" (see
// resourceFieldSelectorsEqual). Otherwise the quantities must be numerically
// equal. A present value that does not parse as a Quantity reads as unequal,
// falling back to exact equality (apply needed).
func divisorsEqual(live, desired any) bool {
	lq, lok := parseDivisor(live)
	dq, dok := parseDivisor(desired)
	if !lok || !dok {
		return reflect.DeepEqual(live, desired)
	}
	if lq.Sign() == 0 {
		lq = resource.MustParse("1")
	}
	if dq.Sign() == 0 {
		dq = resource.MustParse("1")
	}
	return lq.Cmp(dq) == 0
}

// parseDivisor normalizes an unstructured divisor value: a missing or empty
// value is the unset divisor, the zero Quantity. The bool is false when a
// present value is not a string or does not parse as a Quantity.
func parseDivisor(v any) (resource.Quantity, bool) {
	s, ok := v.(string)
	if !ok || s == "" {
		return resource.Quantity{}, true
	}
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return resource.Quantity{}, false
	}
	return q, true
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
