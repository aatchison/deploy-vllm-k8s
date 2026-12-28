package controllers

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	vllmv1alpha1 "github.com/aatchison/deploy-vllm-k8s/operator/api/v1alpha1"
	"github.com/aatchison/deploy-vllm-k8s/operator/internal/vllm"
)

// writeCounter tallies the three write paths a reconcile can take: SSA Apply
// (Deployment + Service), status SubResourcePatch (the CR status), and a plain
// Patch (defensive — the instance controllers do not issue one directly, but an
// SSA apply can be routed through Patch by some client implementations). Every
// interceptor calls through, so the counter observes real writes without
// changing behaviour.
type writeCounter struct {
	applies       int
	statusPatches int
	patches       int
}

func (wc *writeCounter) total() int { return wc.applies + wc.statusPatches + wc.patches }

func (wc *writeCounter) funcs() interceptor.Funcs {
	return interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			wc.applies++
			return c.Apply(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			wc.statusPatches++
			return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			wc.patches++
			return c.Patch(ctx, obj, patch, opts...)
		},
	}
}

// ---------------------------------------------------------------------------
// satisfiedBy unit tests
// ---------------------------------------------------------------------------

// TestSatisfiedBy pins the comparison that gates the SSA apply. The properties
// that matter for the churn fix:
//  1. Extra live fields (server defaults, status, API-server metadata) are
//     ignored — the operator only asserts what it renders.
//  2. A null/empty desired value ("operator makes no claim") is satisfied by
//     anything, so API-server defaults can't masquerade as permanent drift.
//  3. Any field the operator DID render and that differs reads as "apply
//     needed", never as "skip" — including inside list elements, where the
//     API server injects its own defaults.
func TestSatisfiedBy(t *testing.T) {
	tests := []struct {
		name    string
		live    map[string]any
		desired map[string]any
		want    bool
	}{
		{
			name:    "identical scalars and nested maps",
			live:    map[string]any{"spec": map[string]any{"replicas": int64(1), "type": "ClusterIP"}},
			desired: map[string]any{"spec": map[string]any{"replicas": int64(1), "type": "ClusterIP"}},
			want:    true,
		},
		{
			name: "live carries extra server-managed fields — ignored",
			live: map[string]any{
				"metadata":      map[string]any{"name": "x", "resourceVersion": "99", "uid": "abc"},
				"spec":          map[string]any{"replicas": int64(1), "revisionHistoryLimit": int64(10)},
				"status":        map[string]any{"readyReplicas": int64(1)},
				"apiVersion":    "apps/v1",
				"kind":          "Deployment",
				"managedFields": []any{},
			},
			desired: map[string]any{
				"metadata":   map[string]any{"name": "x"},
				"spec":       map[string]any{"replicas": int64(1)},
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
			},
			want: true,
		},
		{
			name:    "a rendered scalar that differs — apply needed",
			live:    map[string]any{"spec": map[string]any{"replicas": int64(2)}},
			desired: map[string]any{"spec": map[string]any{"replicas": int64(1)}},
			want:    false,
		},
		{
			name:    "a rendered field missing from live — apply needed",
			live:    map[string]any{"spec": map[string]any{}},
			desired: map[string]any{"spec": map[string]any{"replicas": int64(1)}},
			want:    false,
		},
		{
			name:    "nested map missing a leaf — apply needed",
			live:    map[string]any{"spec": map[string]any{"template": map[string]any{"labels": map[string]any{"app": "x"}}}},
			desired: map[string]any{"spec": map[string]any{"template": map[string]any{"labels": map[string]any{"app": "y"}}}},
			want:    false,
		},
		{
			name:    "desired null, live populated — satisfied (operator asserts nothing)",
			live:    map[string]any{"spec": map[string]any{"progressDeadlineSeconds": int64(600)}},
			desired: map[string]any{"spec": map[string]any{"progressDeadlineSeconds": nil}},
			want:    true,
		},
		{
			name:    "desired null, live absent — satisfied",
			live:    map[string]any{"spec": map[string]any{}},
			desired: map[string]any{"spec": map[string]any{"nodePort": nil}},
			want:    true,
		},
		{
			name:    "list element gains an API-server default — satisfied (per-element subset)",
			live:    map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "vllm", "image": "vllm:test", "terminationMessagePath": "/dev/termination-log"}}}},
			desired: map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "vllm", "image": "vllm:test"}}}},
			want:    true,
		},
		{
			name:    "list element rendered field drifts — apply needed",
			live:    map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "vllm", "image": "evil:latest"}}}},
			desired: map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "vllm", "image": "vllm:test"}}}},
			want:    false,
		},
		{
			name:    "list length differs — apply needed",
			live:    map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "vllm"}, map[string]any{"name": "sidecar"}}}},
			desired: map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "vllm"}}}},
			want:    false,
		},
		{
			name:    "identical lists — satisfied",
			live:    map[string]any{"spec": map[string]any{"args": []any{"--model", "m", "--port", "8000"}}},
			desired: map[string]any{"spec": map[string]any{"args": []any{"--model", "m", "--port", "8000"}}},
			want:    true,
		},
		{
			name:    "empty desired map satisfied by any live map",
			live:    map[string]any{"spec": map[string]any{"strategy": map[string]any{"type": "Recreate"}}},
			desired: map[string]any{"spec": map[string]any{"strategy": map[string]any{}}},
			want:    true,
		},
		{
			name:    "empty desired list, live absent — satisfied",
			live:    map[string]any{"spec": map[string]any{}},
			desired: map[string]any{"spec": map[string]any{"tolerations": []any{}}},
			want:    true,
		},
		{
			name:    "empty desired — trivially satisfied",
			live:    map[string]any{"spec": map[string]any{"replicas": int64(5)}},
			desired: map[string]any{},
			want:    true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := satisfiedBy(tc.live, tc.desired); got != tc.want {
				t.Errorf("satisfiedBy = %v, want %v", got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// applyIfChanged tests (real builders, fake client)
// ---------------------------------------------------------------------------

// testEffectiveConfig mirrors the fields longContextPresetSpec/presetSpec set,
// so buildTestDeployment exercises the real BuildDeployment output.
func testEffectiveConfig() vllm.EffectiveConfig {
	return vllm.EffectiveConfig{
		ModelID:                 "google/gemma-test",
		Image:                   "vllm:test",
		ImagePullPolicy:         "IfNotPresent",
		MIGResource:             "nvidia.com/mig-1g.5gb",
		MIGResourceCount:        1,
		MaxModelLen:             1024,
		GPUMemoryUtilization:    "0.9",
		TensorParallelSize:      1,
		SHMSizeLimit:            "1Gi",
		ProgressDeadlineSeconds: 600,
	}
}

func buildTestDeployment(name, namespace string, replicas int32) *appsv1.Deployment {
	return vllm.BuildDeployment(name, namespace, replicas, testEffectiveConfig(), "pvc",
		corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "hf"}, Key: "token"},
		nil,
		metav1.OwnerReference{APIVersion: "vllm.aatchison.io/v1alpha1", Kind: "LongContextInstance", Name: name, UID: "owner-uid"},
	)
}

// TestApplyIfChanged_SkipsWhenLiveSatisfies is the headline regression for the
// churn fix: once the live object already realizes the desired state, a
// repeated applyIfChanged must NOT issue another SSA apply. Before the fix,
// every reconcile re-applied unconditionally, producing a write request per
// reconcile even though the object never changed.
func TestApplyIfChanged_SkipsWhenLiveSatisfies(t *testing.T) {
	scheme := fullScheme(t)
	dep := buildTestDeployment("vi", "ns", 1)
	ac, err := toApplyConfiguration(dep)
	if err != nil {
		t.Fatalf("toApplyConfiguration: %v", err)
	}
	ctx := context.Background()

	var wc writeCounter
	cl := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(wc.funcs()).Build()

	// Seed: the first apply creates the object. Note the fake client refills
	// the apply configuration from the stored object after Apply (stale
	// resourceVersion and all), so the comparison below must use a freshly
	// rebuilt configuration — exactly what a real reconcile does.
	if err := cl.Apply(ctx, ac, fieldOwner, client.ForceOwnership); err != nil {
		t.Fatalf("seed Apply: %v", err)
	}
	seeded := wc.applies
	if seeded != 1 {
		t.Fatalf("seed Apply issued %d applies, want 1", seeded)
	}
	ac, err = toApplyConfiguration(buildTestDeployment("vi", "ns", 1))
	if err != nil {
		t.Fatalf("rebuild apply configuration: %v", err)
	}

	// The second applyIfChanged against the identical desired state must skip.
	var live appsv1.Deployment
	if err := applyIfChanged(ctx, cl, &live, dep, ac); err != nil {
		t.Fatalf("applyIfChanged: %v", err)
	}
	if wc.applies != seeded {
		t.Errorf("applyIfChanged issued %d apply call(s) against an already-satisfied live object; want 0 (skip)", wc.applies-seeded)
	}
}

// TestApplyIfChanged_RobustToServerDefaults verifies the skip survives the
// fields a real API server adds that the fake client's tracker does not:
// defaults inside list elements (container terminationMessagePath/Policy),
// server-defaulted scalars (revisionHistoryLimit), and a status block. This is
// the production realism guard — exact comparison would fail here and re-apply
// forever.
func TestApplyIfChanged_RobustToServerDefaults(t *testing.T) {
	scheme := fullScheme(t)
	dep := buildTestDeployment("vi", "ns", 1)
	ac, err := toApplyConfiguration(dep)
	if err != nil {
		t.Fatalf("toApplyConfiguration: %v", err)
	}
	ctx := context.Background()

	var wc writeCounter
	cl := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(wc.funcs()).Build()
	if err := cl.Apply(ctx, ac, fieldOwner, client.ForceOwnership); err != nil {
		t.Fatalf("seed Apply: %v", err)
	}

	// Inject API-server-style defaults into the stored object, the way a real
	// apiserver + admission chain would. Keep the resourceVersion Get returned
	// so the Update passes optimistic concurrency; only add fields the operator
	// never asserted.
	var live appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(dep), &live); err != nil {
		t.Fatalf("Get: %v", err)
	}
	c := &live.Spec.Template.Spec.Containers[0]
	c.TerminationMessagePath = "/dev/termination-log"
	c.TerminationMessagePolicy = "File"
	live.Spec.RevisionHistoryLimit = ptr(int32(10))
	live.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, ReadyReplicas: 1}
	if err := cl.Update(ctx, &live); err != nil {
		t.Fatalf("Update defaults: %v", err)
	}

	// Rebuild the desired configuration fresh (the fake client refilled the
	// seeded one with a stale resourceVersion) and assert the skip holds.
	freshDep := buildTestDeployment("vi", "ns", 1)
	freshAC, err := toApplyConfiguration(freshDep)
	if err != nil {
		t.Fatalf("toApplyConfiguration: %v", err)
	}
	seeded := wc.applies
	var probe appsv1.Deployment
	if err := applyIfChanged(ctx, cl, &probe, freshDep, freshAC); err != nil {
		t.Fatalf("applyIfChanged: %v", err)
	}
	if wc.applies != seeded {
		t.Errorf("applyIfChanged issued %d apply call(s) against a live object carrying server defaults; want 0 (skip)", wc.applies-seeded)
	}
}

// TestApplyIfChanged_AppliesWhenDrifted verifies drift correction survives the
// skip: if a rendered field differs on the live object, applyIfChanged must
// re-apply, and the apply must restore the desired value.
func TestApplyIfChanged_AppliesWhenDrifted(t *testing.T) {
	scheme := fullScheme(t)
	dep := buildTestDeployment("vi", "ns", 1)
	ac, err := toApplyConfiguration(dep)
	if err != nil {
		t.Fatalf("toApplyConfiguration: %v", err)
	}
	ctx := context.Background()

	var wc writeCounter
	cl := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(wc.funcs()).Build()
	if err := cl.Apply(ctx, ac, fieldOwner, client.ForceOwnership); err != nil {
		t.Fatalf("seed Apply: %v", err)
	}

	// Drift: change a rendered field (the container image) out-of-band.
	var live appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(dep), &live); err != nil {
		t.Fatalf("Get: %v", err)
	}
	live.Spec.Template.Spec.Containers[0].Image = "drifted:latest"
	if err := cl.Update(ctx, &live); err != nil {
		t.Fatalf("Update drift: %v", err)
	}

	// Rebuild the desired configuration fresh (the fake client refilled the
	// seeded one with a stale resourceVersion, which would conflict).
	freshDep := buildTestDeployment("vi", "ns", 1)
	freshAC, err := toApplyConfiguration(freshDep)
	if err != nil {
		t.Fatalf("toApplyConfiguration: %v", err)
	}

	before := wc.applies
	var probe appsv1.Deployment
	if err := applyIfChanged(ctx, cl, &probe, freshDep, freshAC); err != nil {
		t.Fatalf("applyIfChanged: %v", err)
	}
	if wc.applies == before {
		t.Fatal("applyIfChanged skipped despite drifted live image; want a corrective apply")
	}

	// The corrective apply must have restored the desired image.
	var got appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(freshDep), &got); err != nil {
		t.Fatalf("Get after corrective apply: %v", err)
	}
	if got.Spec.Template.Spec.Containers[0].Image != freshDep.Spec.Template.Spec.Containers[0].Image {
		t.Errorf("image after corrective apply = %q, want %q",
			got.Spec.Template.Spec.Containers[0].Image, freshDep.Spec.Template.Spec.Containers[0].Image)
	}
}

// TestApplyIfChanged_AppliesWhenMissing verifies the create path: when the live
// object does not exist, applyIfChanged must apply (creating it).
func TestApplyIfChanged_AppliesWhenMissing(t *testing.T) {
	scheme := fullScheme(t)
	dep := buildTestDeployment("vi", "ns", 1)
	ac, err := toApplyConfiguration(dep)
	if err != nil {
		t.Fatalf("toApplyConfiguration: %v", err)
	}
	ctx := context.Background()

	var wc writeCounter
	cl := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(wc.funcs()).Build()

	var probe appsv1.Deployment
	if err := applyIfChanged(ctx, cl, &probe, dep, ac); err != nil {
		t.Fatalf("applyIfChanged: %v", err)
	}
	if wc.applies != 1 {
		t.Errorf("apply calls = %d, want 1 (missing object must be created)", wc.applies)
	}
	var got appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(dep), &got); err != nil {
		t.Fatalf("Get after create: %v", err)
	}
}

// ---------------------------------------------------------------------------
// patchStatus skip tests
// ---------------------------------------------------------------------------

// TestPatchStatus_SkipsNoOpStatusPatch verifies both controllers skip the
// status API call when the staged status deep-equals the snapshot taken at the
// top of Reconcile. controller-runtime sends the request even for an empty
// merge patch, and every request passes through admission — so skipping is
// what removes the steady-state status write.
func TestPatchStatus_SkipsNoOpStatusPatch(t *testing.T) {
	t.Run("VLLMInstance", func(t *testing.T) {
		scheme := fullScheme(t)
		inst := &vllmv1alpha1.VLLMInstance{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", Generation: 3}}
		var wc writeCounter
		cl := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(inst).
			WithObjects(inst).
			WithInterceptorFuncs(wc.funcs()).Build()
		r := &VLLMInstanceReconciler{Client: cl, Scheme: scheme}

		var got vllmv1alpha1.VLLMInstance
		if err := cl.Get(context.Background(), client.ObjectKeyFromObject(inst), &got); err != nil {
			t.Fatalf("Get: %v", err)
		}
		orig := got.DeepCopy()

		// No staged change → must skip, and preserve the caller's requeue.
		res, err := r.patchStatus(context.Background(), &got, orig, ctrl.Result{RequeueAfter: 30 * time.Second})
		if err != nil {
			t.Fatalf("patchStatus: %v", err)
		}
		if wc.statusPatches != 0 {
			t.Errorf("statusPatches = %d, want 0 for an unchanged status", wc.statusPatches)
		}
		if res.RequeueAfter != 30*time.Second {
			t.Errorf("Result = %+v, want the caller's requeue preserved", res)
		}

		// Stage a real change → must patch.
		setVLLMCondition(&got, vllmv1alpha1.ConditionReady, metav1.ConditionTrue, vllmv1alpha1.ReasonAllReady, "ready")
		if _, err := r.patchStatus(context.Background(), &got, orig, ctrl.Result{}); err != nil {
			t.Fatalf("patchStatus (change): %v", err)
		}
		if wc.statusPatches != 1 {
			t.Errorf("statusPatches = %d, want 1 for a changed status", wc.statusPatches)
		}
	})

	t.Run("LongContextInstance", func(t *testing.T) {
		scheme := fullScheme(t)
		inst := &vllmv1alpha1.LongContextInstance{ObjectMeta: metav1.ObjectMeta{Name: "lci", Namespace: "ns", Generation: 3}}
		var wc writeCounter
		cl := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(inst).
			WithObjects(inst).
			WithInterceptorFuncs(wc.funcs()).Build()
		r := &LongContextInstanceReconciler{Client: cl, Scheme: scheme}

		var got vllmv1alpha1.LongContextInstance
		if err := cl.Get(context.Background(), client.ObjectKeyFromObject(inst), &got); err != nil {
			t.Fatalf("Get: %v", err)
		}
		orig := got.DeepCopy()

		res, err := r.patchStatus(context.Background(), &got, orig, ctrl.Result{RequeueAfter: 30 * time.Second})
		if err != nil {
			t.Fatalf("patchStatus: %v", err)
		}
		if wc.statusPatches != 0 {
			t.Errorf("statusPatches = %d, want 0 for an unchanged status", wc.statusPatches)
		}
		if res.RequeueAfter != 30*time.Second {
			t.Errorf("Result = %+v, want the caller's requeue preserved", res)
		}

		setLongContextCondition(&got, vllmv1alpha1.ConditionReady, metav1.ConditionTrue, vllmv1alpha1.ReasonAllReady, "ready")
		if _, err := r.patchStatus(context.Background(), &got, orig, ctrl.Result{}); err != nil {
			t.Fatalf("patchStatus (change): %v", err)
		}
		if wc.statusPatches != 1 {
			t.Errorf("statusPatches = %d, want 1 for a changed status", wc.statusPatches)
		}
	})
}

// ---------------------------------------------------------------------------
// End-to-end: steady-state reconcile issues zero writes
// ---------------------------------------------------------------------------

// TestReconcileLongContext_SteadyStateScaledToZero_ZeroWrites is the headline
// end-to-end regression for item 250. A scaled-to-zero LongContextInstance in
// a steady state must, on every reconcile after the first, issue ZERO write
// requests (no Deployment/Service SSA apply, no status patch). Before the fix,
// each reconcile issued three write requests that were storage-level no-ops but
// still passed through admission — the source of the cluster's report churn.
// Drift correction is preserved: changing a rendered field re-issues exactly
// one corrective apply.
func TestReconcileLongContext_SteadyStateScaledToZero_ZeroWrites(t *testing.T) {
	scheme := fullScheme(t)

	lcPreset := &vllmv1alpha1.LongContextPreset{
		ObjectMeta: metav1.ObjectMeta{Name: "lcp", Namespace: "ns"},
		Spec:       longContextPresetSpec(),
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pvc", Namespace: "ns"}}
	inst := &vllmv1alpha1.LongContextInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "lci", Namespace: "ns", Generation: 1},
		Spec: vllmv1alpha1.LongContextInstanceSpec{
			PresetRef: &vllmv1alpha1.LongContextPresetReference{Name: "lcp"},
			PVCName:   "pvc",
			HFToken:   corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "hf"}, Key: "token"},
			Replicas:  ptr(int32(0)),
		},
	}

	var wc writeCounter
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(inst).
		WithObjects(lcPreset, pvc, inst).
		WithInterceptorFuncs(wc.funcs()).
		Build()
	r := &LongContextInstanceReconciler{Client: cl, Scheme: scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(inst)}
	ctx := context.Background()

	// Reconcile #1: creates the Deployment + Service and flushes status.
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile #1: %v", err)
	}
	first := wc.total()
	if first == 0 {
		t.Fatalf("Reconcile #1 issued 0 writes; want it to create the Deployment, Service, and status")
	}
	t.Logf("Reconcile #1: applies=%d statusPatches=%d patches=%d (total %d)", wc.applies, wc.statusPatches, wc.patches, first)

	// Verify the Deployment and Service were actually created.
	var dep appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKey{Name: inst.Name, Namespace: inst.Namespace}, &dep); err != nil {
		t.Fatalf("Get Deployment after Reconcile #1: %v", err)
	}
	var svc corev1.Service
	if err := cl.Get(ctx, client.ObjectKey{Name: "svc-" + inst.Name, Namespace: inst.Namespace}, &svc); err != nil {
		t.Fatalf("Get Service after Reconcile #1: %v", err)
	}

	// Reconcile #2: the steady state. ZERO writes.
	before := wc.total()
	res, err := r.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("Reconcile #2: %v", err)
	}
	if delta := wc.total() - before; delta != 0 {
		t.Errorf("Reconcile #2 issued %d write(s) against an unchanged steady state; want 0 (applies=%d statusPatches=%d patches=%d)",
			delta, wc.applies, wc.statusPatches, wc.patches)
	}
	if res.RequeueAfter != time.Minute {
		t.Errorf("Reconcile #2 Result = %+v, want RequeueAfter=1m (write-free requeue preserved)", res)
	}

	// Drift the Deployment image out-of-band, then reconcile again: exactly one
	// corrective apply, and the image is restored.
	var drifted appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(&dep), &drifted); err != nil {
		t.Fatalf("Get Deployment for drift: %v", err)
	}
	drifted.Spec.Template.Spec.Containers[0].Image = "drifted:latest"
	if err := cl.Update(ctx, &drifted); err != nil {
		t.Fatalf("Update drift: %v", err)
	}

	beforeDrift := wc.applies
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile #3 (drift): %v", err)
	}
	if wc.applies != beforeDrift+1 {
		t.Errorf("Reconcile #3 issued %d apply call(s) after drift; want exactly 1 corrective apply", wc.applies-beforeDrift)
	}
	var restored appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(&dep), &restored); err != nil {
		t.Fatalf("Get Deployment after drift reconcile: %v", err)
	}
	if restored.Spec.Template.Spec.Containers[0].Image != dep.Spec.Template.Spec.Containers[0].Image {
		t.Errorf("image after drift reconcile = %q, want restored %q",
			restored.Spec.Template.Spec.Containers[0].Image, dep.Spec.Template.Spec.Containers[0].Image)
	}
}

// TestReconcileVLLMInstance_SteadyStateScaledToZero_ZeroWrites mirrors the
// LongContext end-to-end for the VLLMInstance controller, which carries the
// identical fix.
func TestReconcileVLLMInstance_SteadyStateScaledToZero_ZeroWrites(t *testing.T) {
	scheme := fullScheme(t)

	preset := &vllmv1alpha1.ModelPreset{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"},
		Spec:       presetSpec(),
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pvc", Namespace: "ns"}}
	inst := &vllmv1alpha1.VLLMInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", Generation: 1},
		Spec: vllmv1alpha1.VLLMInstanceSpec{
			PresetRef: &vllmv1alpha1.PresetReference{Name: "p"},
			PVCName:   "pvc",
			HFToken:   corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "hf"}, Key: "token"},
			Replicas:  ptr(int32(0)),
		},
	}

	var wc writeCounter
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(inst).
		WithObjects(preset, pvc, inst).
		WithInterceptorFuncs(wc.funcs()).
		Build()
	r := &VLLMInstanceReconciler{Client: cl, Scheme: scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(inst)}
	ctx := context.Background()

	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile #1: %v", err)
	}
	if wc.total() == 0 {
		t.Fatalf("Reconcile #1 issued 0 writes; want it to create the Deployment, Service, and status")
	}

	before := wc.total()
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile #2: %v", err)
	}
	if delta := wc.total() - before; delta != 0 {
		t.Errorf("Reconcile #2 issued %d write(s) against an unchanged steady state; want 0 (applies=%d statusPatches=%d patches=%d)",
			delta, wc.applies, wc.statusPatches, wc.patches)
	}
}
