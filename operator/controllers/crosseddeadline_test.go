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

	vllmv1alpha1 "github.com/aatchison/deploy-vllm-k8s/operator/api/v1alpha1"
)

// ---------------------------------------------------------------------------
// Lost wake-up: a child resync deadline that crosses between the freshness check
// and the RequeueAfter calculation (review vllmop-189-nld P2)
// ---------------------------------------------------------------------------

// latencyRecorder is a record.EventRecorder that adds a fixed delay to every
// event emission. The instance controllers emit their only Normal event on the
// Ready False->True transition, which lands between the child re-reads and the
// nextResyncIn call — exactly the window where a real cluster's latency (an API
// server pause, a GC stop, a forward clock jump) lets a child resync deadline
// cross before the delay is computed. Sleeping here makes that crossing
// deterministic, so the regression is reproducible instead of a rare race.
type latencyRecorder struct {
	delay  time.Duration
	events int
}

func (r *latencyRecorder) note() {
	r.events++
	time.Sleep(r.delay)
}

func (r *latencyRecorder) Event(_ runtime.Object, _, _, _ string) { r.note() }
func (r *latencyRecorder) Eventf(_ runtime.Object, _, _, _ string, _ ...interface{}) {
	r.note()
}
func (r *latencyRecorder) AnnotatedEventf(_ runtime.Object, _ map[string]string, _, _, _ string, _ ...interface{}) {
	r.note()
}

const (
	// crossingDeadlineMargin positions the Deployment's resync deadline this far
	// in the future at the start of the crossing reconcile: the freshness gate
	// (Gate 2 in applyIfChanged) still sees the marker as fresh, so the child
	// skips. It must stay well above the reconcile's time-to-Gate-2 so the skip
	// is not timing-flaky.
	crossingDeadlineMargin = 500 * time.Millisecond
	// crossingEventLatency is the recorder delay that carries wall-clock time
	// past the deadline before nextResyncIn runs. It must exceed
	// crossingDeadlineMargin so the marker is also overdue on the following
	// reconcile (the "one due apply" step), and the deadline must fall inside the
	// crossing reconcile's window so the deadline is crossed, not merely due.
	crossingEventLatency = 1 * time.Second
)

// crossingReconciler is the slice of the reconciler contract the crossing cycle
// exercises; both instance controllers satisfy it.
type crossingReconciler interface {
	Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error)
}

// runCrossedDeadlineCycle drives the lost-wake-up regression for one controller
// kind, assuming Reconcile #1 has already created the Deployment and Service
// with current hashes and markers. It makes the Deployment Ready, backdates its
// last-apply marker so the resync deadline sits crossingDeadlineMargin ahead,
// then requires the three outcomes the review asks for:
//
//  1. a crossing reconcile that skips both children yet requeues at the short
//     positive retry — never 0, because controller-runtime forgets a request
//     whose RequeueAfter is 0 (the lost wake-up);
//  2. the next reconcile issuing exactly one corrective apply (the marker is now
//     overdue);
//  3. the reconcile after that returning to the regular resync cadence.
func runCrossedDeadlineCycle(t *testing.T, r crossingReconciler, cl client.Client, wc *writeCounter, rec *latencyRecorder, instName, instNS string) {
	t.Helper()
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: client.ObjectKey{Name: instName, Namespace: instNS}}
	depKey := client.ObjectKey{Name: instName, Namespace: instNS}

	// Make the Deployment Ready so the crossing reconcile reaches the Ready exit
	// and emits the single Normal event the latencyRecorder delays on. The
	// instance was not Ready after Reconcile #1 (the Deployment had no Ready
	// status yet), so this is a False->True transition and the event fires.
	var dep appsv1.Deployment
	if err := cl.Get(ctx, depKey, &dep); err != nil {
		t.Fatalf("Get Deployment: %v", err)
	}
	dep.Status.ObservedGeneration = dep.Generation
	dep.Status.ReadyReplicas = 1
	dep.Status.Conditions = []appsv1.DeploymentCondition{{
		Type:   appsv1.DeploymentAvailable,
		Status: corev1.ConditionTrue,
	}}
	if err := cl.Status().Update(ctx, &dep); err != nil {
		t.Fatalf("Deployment status update: %v", err)
	}

	// Backdate the Deployment's last-apply marker so its resync deadline is
	// crossingDeadlineMargin in the future. Sub-second precision (RFC3339Nano)
	// positions the deadline deterministically; time.Parse(RFC3339) accepts the
	// fractional seconds the controller reads back.
	marker := time.Now().Add(crossingDeadlineMargin - applyResyncPeriod)
	var cur appsv1.Deployment
	if err := cl.Get(ctx, depKey, &cur); err != nil {
		t.Fatalf("Get Deployment (backdate): %v", err)
	}
	if cur.Annotations == nil {
		cur.Annotations = map[string]string{}
	}
	cur.Annotations[lastApplyTimeAnnotation] = marker.UTC().Format(time.RFC3339Nano)
	if err := cl.Update(ctx, &cur); err != nil {
		t.Fatalf("Update (backdate marker): %v", err)
	}

	// 1. Crossing reconcile: both children skip (no apply), but the Deployment
	// deadline has crossed by the time nextResyncIn runs, so the requeue must be
	// the short positive retry — never 0.
	appliesBefore := wc.applies
	res, err := r.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("Reconcile (crossing): %v", err)
	}
	if rec.events < 1 {
		t.Errorf("crossing reconcile emitted %d event(s); want the Ready transition event — without it the reconcile is not delayed past the deadline and the crossing is not exercised", rec.events)
	}
	if d := wc.applies - appliesBefore; d != 0 {
		t.Errorf("crossing reconcile issued %d apply(s); want 0 (both children skip; only the deadline crossed)", d)
	}
	if res.RequeueAfter != resyncRetryDelay {
		t.Errorf("crossing reconcile RequeueAfter = %v, want resyncRetryDelay (%v): a deadline that crosses between the freshness check and the return must requeue positively, not 0 (lost wake-up)",
			res.RequeueAfter, resyncRetryDelay)
	}

	// 2. Due apply: the retry fires with the marker now overdue — exactly one
	// corrective apply re-stamps it.
	appliesBefore = wc.applies
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile (due apply): %v", err)
	}
	if d := wc.applies - appliesBefore; d != 1 {
		t.Errorf("due reconcile issued %d apply(s); want exactly 1 (overdue marker forces one corrective apply)", d)
	}

	// 3. Regular cadence: both children skip again, requeue at the resync period.
	appliesBefore = wc.applies
	res, err = r.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("Reconcile (cadence): %v", err)
	}
	if d := wc.applies - appliesBefore; d != 0 {
		t.Errorf("cadence reconcile issued %d apply(s); want 0 (steady state)", d)
	}
	if res.RequeueAfter <= applyResyncPeriod/2 {
		t.Errorf("cadence reconcile RequeueAfter = %v, want the regular resync period (> %v)", res.RequeueAfter, applyResyncPeriod/2)
	}
}

// TestReconcileVLLMInstance_CrossedDeadlineRetriesPositively is the VLLMInstance
// half of the round-d lost-wake-up regression (review vllmop-189-nld P2).
func TestReconcileVLLMInstance_CrossedDeadlineRetriesPositively(t *testing.T) {
	scheme := fullScheme(t)
	preset := &vllmv1alpha1.ModelPreset{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"}, Spec: presetSpec()}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pvc", Namespace: "ns"}}
	inst := &vllmv1alpha1.VLLMInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", Generation: 1},
		Spec: vllmv1alpha1.VLLMInstanceSpec{
			PresetRef: &vllmv1alpha1.PresetReference{Name: "p"},
			PVCName:   "pvc",
			HFToken:   corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "hf"}, Key: "token"},
			Replicas:  ptr(int32(1)),
		},
	}

	var wc writeCounter
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(inst).
		WithObjects(preset, pvc, inst).
		WithInterceptorFuncs(wc.funcs()).
		Build()
	rec := &latencyRecorder{delay: crossingEventLatency}
	r := &VLLMInstanceReconciler{Client: cl, Scheme: scheme, Recorder: rec}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(inst)}
	// Reconcile #1 creates the Deployment + Service and stamps current hashes.
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile #1: %v", err)
	}
	runCrossedDeadlineCycle(t, r, cl, &wc, rec, inst.Name, inst.Namespace)
}

// TestReconcileLongContextInstance_CrossedDeadlineRetriesPositively is the
// LongContextInstance half of the round-d lost-wake-up regression; the controller
// carries the identical nextResyncIn scheduling and Ready exit.
func TestReconcileLongContextInstance_CrossedDeadlineRetriesPositively(t *testing.T) {
	scheme := fullScheme(t)
	lcPreset := &vllmv1alpha1.LongContextPreset{ObjectMeta: metav1.ObjectMeta{Name: "lcp", Namespace: "ns"}, Spec: longContextPresetSpec()}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pvc", Namespace: "ns"}}
	inst := &vllmv1alpha1.LongContextInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "lci", Namespace: "ns", Generation: 1},
		Spec: vllmv1alpha1.LongContextInstanceSpec{
			PresetRef: &vllmv1alpha1.LongContextPresetReference{Name: "lcp"},
			PVCName:   "pvc",
			HFToken:   corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "hf"}, Key: "token"},
			Replicas:  ptr(int32(1)),
		},
	}

	var wc writeCounter
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(inst).
		WithObjects(lcPreset, pvc, inst).
		WithInterceptorFuncs(wc.funcs()).
		Build()
	rec := &latencyRecorder{delay: crossingEventLatency}
	r := &LongContextInstanceReconciler{Client: cl, Scheme: scheme, Recorder: rec}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(inst)}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile #1: %v", err)
	}
	runCrossedDeadlineCycle(t, r, cl, &wc, rec, inst.Name, inst.Namespace)
}
