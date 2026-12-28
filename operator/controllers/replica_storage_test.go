package controllers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	appsv1apply "k8s.io/client-go/applyconfigurations/apps/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	vllmv1alpha1 "github.com/aatchison/deploy-vllm-k8s/operator/api/v1alpha1"
	"github.com/aatchison/deploy-vllm-k8s/operator/internal/vllm"
)

func TestValidateReplicaStorage(t *testing.T) {
	tests := []struct {
		name     string
		mode     corev1.PersistentVolumeAccessMode
		replicas int32
		readOnly bool
		wantErr  bool
	}{
		{"single RWO allowed", corev1.ReadWriteOnce, 1, false, false},
		{"two RWX allowed", corev1.ReadWriteMany, 2, false, false},
		{"two ROX read-only allowed", corev1.ReadOnlyMany, 2, true, false},
		{"two ROX writable rejected", corev1.ReadOnlyMany, 2, false, true},
		{"two RWO rejected", corev1.ReadWriteOnce, 2, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pvc := &corev1.PersistentVolumeClaim{Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{tt.mode}}}
			if gotErr := validateReplicaStorage(pvc, tt.replicas, tt.readOnly); (gotErr != nil) != tt.wantErr {
				t.Fatalf("error=%v, wantErr=%v", gotErr, tt.wantErr)
			}
		})
	}
}

func TestValidateReplicaStorageUnknownMixedAndBoundaries(t *testing.T) {
	unknown := corev1.PersistentVolumeAccessMode("ReadWriteOncePod")
	mixed := []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce, corev1.ReadWriteMany}
	cases := []struct {
		name     string
		modes    []corev1.PersistentVolumeAccessMode
		replicas int32
		readOnly bool
		wantErr  bool
	}{
		{"zero replicas with unknown mode", []corev1.PersistentVolumeAccessMode{unknown}, 0, false, false},
		{"one replica with unknown mode", []corev1.PersistentVolumeAccessMode{unknown}, 1, false, false},
		{"two replicas unknown mode", []corev1.PersistentVolumeAccessMode{unknown}, 2, false, true},
		{"mixed mode RWX wins", mixed, 2, false, false},
		{"mixed mode without RWX rejects", []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce, unknown}, 2, false, true},
		{"negative replicas are harmless to gate", []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, -1, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pvc := &corev1.PersistentVolumeClaim{Spec: corev1.PersistentVolumeClaimSpec{AccessModes: tc.modes}}
			if got := validateReplicaStorage(pvc, tc.replicas, tc.readOnly); (got != nil) != tc.wantErr {
				t.Fatalf("error=%v, wantErr=%v", got, tc.wantErr)
			}
		})
	}
}

func TestReplicaStorageGateRejectsBeforeApplyForBothKinds(t *testing.T) {
	tests := []struct {
		name           string
		object         client.Object
		preset         client.Object
		makeReconciler func(client.Client) reconcileRunner
		getCondition   func(client.Object) *metav1.Condition
	}{
		{"VLLMInstance", &vllmv1alpha1.VLLMInstance{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", Generation: 1}, Spec: vllmv1alpha1.VLLMInstanceSpec{PresetRef: &vllmv1alpha1.PresetReference{Name: "p"}, PVCName: "pvc", HFToken: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "hf"}, Key: "token"}, Replicas: ptr(int32(2))}}, &vllmv1alpha1.ModelPreset{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"}, Spec: presetSpec()}, func(c client.Client) reconcileRunner { return &VLLMInstanceReconciler{Client: c, APIReader: c} }, func(o client.Object) *metav1.Condition {
			instance, ok := o.(*vllmv1alpha1.VLLMInstance)
			if !ok {
				return nil
			}
			return findStorageCondition(instance.Status.Conditions)
		}},
		{"LongContextInstance", &vllmv1alpha1.LongContextInstance{ObjectMeta: metav1.ObjectMeta{Name: "lci", Namespace: "ns", Generation: 1}, Spec: vllmv1alpha1.LongContextInstanceSpec{PresetRef: &vllmv1alpha1.LongContextPresetReference{Name: "p"}, PVCName: "pvc", HFToken: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "hf"}, Key: "token"}, Replicas: ptr(int32(2))}}, &vllmv1alpha1.LongContextPreset{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"}, Spec: longContextPresetSpec()}, func(c client.Client) reconcileRunner { return &LongContextInstanceReconciler{Client: c, APIReader: c} }, func(o client.Object) *metav1.Condition {
			instance, ok := o.(*vllmv1alpha1.LongContextInstance)
			if !ok {
				return nil
			}
			return findStorageCondition(instance.Status.Conditions)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var applies int
			inter := interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				applies++
				return nil
			}}
			pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pvc", Namespace: "ns"}, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}}}
			cl := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithStatusSubresource(tc.object).WithObjects(tc.object, tc.preset, pvc).WithInterceptorFuncs(inter).Build()
			if _, err := tc.makeReconciler(cl).Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc.object)}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if applies != 0 {
				t.Fatalf("apply calls=%d, want 0", applies)
			}
			var got client.Object
			if tc.name == "VLLMInstance" {
				got = &vllmv1alpha1.VLLMInstance{}
			} else {
				got = &vllmv1alpha1.LongContextInstance{}
			}
			if err := cl.Get(context.Background(), client.ObjectKeyFromObject(tc.object), got); err != nil {
				t.Fatal(err)
			}
			cond := tc.getCondition(got)
			if cond == nil {
				t.Fatal("StorageReady condition not found")
			}
			if cond.Status != metav1.ConditionFalse || cond.Reason != vllmv1alpha1.ReasonReplicaStorageUnsafe {
				t.Fatalf("StorageReady=%+v", cond)
			}
			if cond.Message != "replicas=2 requires PVC access mode ReadWriteMany (or ReadOnlyMany with pvcReadOnly=true); got [ReadWriteOnce]" {
				t.Fatalf("message=%q", cond.Message)
			}
			if err := cl.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: tc.object.GetName()}, &appsv1.Deployment{}); err == nil {
				t.Fatal("Deployment unexpectedly exists")
			}
			if err := cl.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "svc-" + tc.object.GetName()}, &corev1.Service{}); err == nil {
				t.Fatal("Service unexpectedly exists")
			}
		})
	}
}

func findStorageCondition(conditions []metav1.Condition) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == vllmv1alpha1.ConditionStorageReady {
			return &conditions[i]
		}
	}
	return nil
}

type reconcileRunner interface {
	Reconcile(context.Context, ctrl.Request) (ctrl.Result, error)
}

type orderingReader struct {
	client.Reader
	applyStarted *bool
	postApply    *appsv1.Deployment
	gets         int
}

func (r *orderingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.gets++
	if *r.applyStarted {
		if r.postApply != nil {
			dep, ok := obj.(*appsv1.Deployment)
			if !ok {
				return fmt.Errorf("unexpected readback type %T", obj)
			}
			copy := r.postApply.DeepCopy()
			*dep = *copy
			return nil
		}
		return fmt.Errorf("authoritative read occurred after Apply")
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func TestRemediateChecksAuthoritativeOwnershipBeforeApply(t *testing.T) {
	owner := &vllmv1alpha1.VLLMInstance{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", UID: types.UID("owner-uid")}}
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", UID: types.UID("dep-uid"), ResourceVersion: "7", OwnerReferences: []metav1.OwnerReference{{UID: owner.GetUID(), Controller: ptrBool(true)}}}, Spec: appsv1.DeploymentSpec{Replicas: ptr(int32(2))}}
	applyStarted := false
	cl := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithObjects(dep).WithInterceptorFuncs(interceptor.Funcs{Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
		applyStarted = true
		return nil
	}}).Build()
	post := dep.DeepCopy()
	post.Spec.Replicas = ptr(int32(1))
	reader := &orderingReader{Reader: cl, applyStarted: &applyStarted, postApply: post}
	if _, err := remediateUnsafeDeployment(context.Background(), cl, reader, owner); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if reader.gets != 2 {
		t.Fatalf("authoritative reader calls=%d, want pre-Apply and post-Apply reads", reader.gets)
	}
}

func TestReplicaStorageControllerUsesAuthoritativeReader(t *testing.T) {
	obj, preset := storageTestObjects(t, "VLLMInstance", ptr(int32(2)), nil, nil)
	obj.SetUID(types.UID("owner-uid"))
	cachedDep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: obj.GetName(), Namespace: obj.GetNamespace(), UID: types.UID("dep-uid"), OwnerReferences: []metav1.OwnerReference{{UID: obj.GetUID(), Controller: ptrBool(true)}}}, Spec: appsv1.DeploymentSpec{Replicas: ptr(int32(2))}}
	authoritativeDep := cachedDep.DeepCopy()
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pvc", Namespace: "ns"}, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}}}
	authoritative := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithObjects(authoritativeDep).Build()
	applies := 0
	inter := interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
		applies++
		authoritativeDep.Spec.Replicas = ptr(int32(1))
		return authoritative.Update(ctx, authoritativeDep)
	}}
	cached := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithStatusSubresource(obj).WithObjects(obj, preset, pvc, cachedDep).WithInterceptorFuncs(inter).Build()
	if _, err := (&VLLMInstanceReconciler{Client: cached, APIReader: authoritative}).Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if applies != 1 {
		t.Fatalf("apply calls=%d, want one remediation apply", applies)
	}
}

func TestReplicaStorageControllerRemediatesExistingUnsafeDeployment(t *testing.T) {
	for _, kind := range []string{"VLLMInstance", "LongContextInstance"} {
		t.Run(kind, func(t *testing.T) {
			obj, preset := storageTestObjects(t, kind, ptr(int32(2)), nil, nil)
			obj.SetUID(types.UID("owner-uid"))
			dep := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: obj.GetName(), Namespace: obj.GetNamespace(), OwnerReferences: []metav1.OwnerReference{{UID: obj.GetUID(), Controller: ptrBool(true)}}},
				Spec:       appsv1.DeploymentSpec{Replicas: ptr(int32(2))},
			}
			pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pvc", Namespace: "ns"}, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}}}
			var applied []runtime.ApplyConfiguration
			inter := interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				applied = append(applied, obj)
				dep.Spec.Replicas = ptr(int32(1))
				return c.Update(ctx, dep)
			}}
			cl := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithStatusSubresource(obj).WithObjects(obj, preset, pvc, dep).WithInterceptorFuncs(inter).Build()
			if _, err := reconcileStorageTestObject(cl, kind, obj); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if len(applied) != 1 {
				t.Fatalf("apply calls=%d, want one corrective Deployment apply", len(applied))
			}
			config, ok := applied[0].(*appsv1apply.DeploymentApplyConfiguration)
			if !ok {
				t.Fatalf("unexpected apply config type %T", applied[0])
			}
			if config.Spec == nil || config.Spec.Replicas == nil || *config.Spec.Replicas != 1 {
				t.Fatalf("corrective replicas=%v, want 1", config.Spec)
			}
			got := newStorageTestObject(kind)
			if err := cl.Get(context.Background(), client.ObjectKeyFromObject(obj), got); err != nil {
				t.Fatal(err)
			}
			storage, ready := storageAndReady(got)
			for _, cond := range []*metav1.Condition{storage, ready} {
				if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != vllmv1alpha1.ReasonReplicaStorageUnsafe {
					t.Fatalf("condition=%+v, want False/%s", cond, vllmv1alpha1.ReasonReplicaStorageUnsafe)
				}
			}
			if storage.Message != ready.Message || !strings.Contains(storage.Message, "existing Deployment remediated to replicas=1") {
				t.Fatalf("remediation messages differ or omit outcome: storage=%q ready=%q", storage.Message, ready.Message)
			}
		})
	}
}

func TestRemediateExistingUnsafeDeployment(t *testing.T) {
	for _, kind := range []string{"VLLMInstance", "LongContextInstance"} {
		t.Run(kind, func(t *testing.T) {
			var owner client.Object
			if kind == "VLLMInstance" {
				owner = &vllmv1alpha1.VLLMInstance{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", UID: types.UID("owner-uid")}}
			} else {
				owner = &vllmv1alpha1.LongContextInstance{ObjectMeta: metav1.ObjectMeta{Name: "lci", Namespace: "ns", UID: types.UID("owner-uid")}}
			}
			dep := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: owner.GetName(), Namespace: owner.GetNamespace(), OwnerReferences: []metav1.OwnerReference{{UID: owner.GetUID(), Controller: ptrBool(true)}}},
				Spec:       appsv1.DeploymentSpec{Replicas: ptr(int32(2))},
			}
			var applied runtime.ApplyConfiguration
			inter := interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				applied = obj
				dep.Spec.Replicas = ptr(int32(1))
				return c.Update(ctx, dep)
			}}
			cl := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithObjects(dep).WithInterceptorFuncs(inter).Build()
			changed, err := remediateUnsafeDeployment(context.Background(), cl, cl, owner)
			if err != nil || !changed {
				t.Fatalf("remediate changed=%v err=%v, want changed with no error", changed, err)
			}
			if applied == nil {
				t.Fatal("corrective Deployment apply was not captured")
			}
			config, ok := applied.(*appsv1apply.DeploymentApplyConfiguration)
			if !ok {
				t.Fatalf("unexpected apply config type %T", applied)
			}
			if config.Spec == nil || config.Spec.Replicas == nil || *config.Spec.Replicas != 1 {
				t.Fatalf("applied replicas=%v, want 1", config.Spec)
			}
		})
	}
}

func TestRemediateUsesAuthoritativeReader(t *testing.T) {
	owner := &vllmv1alpha1.VLLMInstance{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", UID: types.UID("owner-uid")}}
	cachedDep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", UID: types.UID("dep-uid"), OwnerReferences: []metav1.OwnerReference{{UID: owner.GetUID(), Controller: ptrBool(true)}}}, Spec: appsv1.DeploymentSpec{Replicas: ptr(int32(2))}}
	authoritativeDep := cachedDep.DeepCopy()
	var applies int
	authoritative := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithObjects(authoritativeDep).Build()
	inter := interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
		applies++
		authoritativeDep.Spec.Replicas = ptr(int32(1))
		return authoritative.Update(ctx, authoritativeDep)
	}}
	cached := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithObjects(cachedDep).WithInterceptorFuncs(inter).Build()
	changed, err := remediateUnsafeDeployment(context.Background(), cached, authoritative, owner)
	if err != nil || !changed || applies != 1 {
		t.Fatalf("changed=%v applies=%d err=%v, want authoritative readback success", changed, applies, err)
	}
}

func TestRemediateRejectsReplacedDeploymentOnAuthoritativeReadback(t *testing.T) {
	owner := &vllmv1alpha1.VLLMInstance{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", UID: types.UID("owner-uid")}}
	cached := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", UID: types.UID("old-dep"), ResourceVersion: "7", OwnerReferences: []metav1.OwnerReference{{UID: owner.GetUID(), Controller: ptrBool(true)}}}, Spec: appsv1.DeploymentSpec{Replicas: ptr(int32(2))}}
	replaced := cached.DeepCopy()
	replaced.UID = types.UID("new-dep")
	replaced.OwnerReferences = []metav1.OwnerReference{{UID: types.UID("other-owner"), Controller: ptrBool(true)}}
	replaced.Spec.Replicas = ptr(int32(1))
	cachedClient := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithObjects(cached).WithInterceptorFuncs(interceptor.Funcs{Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
		return nil
	}}).Build()
	authoritative := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithObjects(replaced).Build()
	changed, err := remediateUnsafeDeployment(context.Background(), cachedClient, authoritative, owner)
	if changed || err == nil || !strings.Contains(err.Error(), "identity or ownership changed") {
		t.Fatalf("changed=%v err=%v, want replacement identity error", changed, err)
	}
}

func TestRemediateRejectsReplacementAfterAuthoritativePreRead(t *testing.T) {
	owner := &vllmv1alpha1.VLLMInstance{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", UID: types.UID("owner-uid")}}
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", UID: types.UID("dep-uid"), ResourceVersion: "7", OwnerReferences: []metav1.OwnerReference{{UID: owner.GetUID(), Controller: ptrBool(true)}}}, Spec: appsv1.DeploymentSpec{Replicas: ptr(int32(2))}}
	replaced := dep.DeepCopy()
	replaced.UID = types.UID("replacement-uid")
	replaced.OwnerReferences = []metav1.OwnerReference{{UID: types.UID("other-owner"), Controller: ptrBool(true)}}
	replaced.Spec.Replicas = ptr(int32(1))
	applyStarted := false
	cl := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithObjects(dep).WithInterceptorFuncs(interceptor.Funcs{Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
		applyStarted = true
		return nil
	}}).Build()
	reader := &orderingReader{Reader: cl, applyStarted: &applyStarted, postApply: replaced}
	changed, err := remediateUnsafeDeployment(context.Background(), cl, reader, owner)
	if changed || err == nil || !strings.Contains(err.Error(), "read back remediated Deployment identity or ownership changed") {
		t.Fatalf("changed=%v err=%v, want post-Apply replacement error", changed, err)
	}
	if reader.gets != 2 {
		t.Fatalf("authoritative reader calls=%d, want pre-Apply and post-Apply reads", reader.gets)
	}
}

func TestRemediateRequiresAuthoritativeReaderBeforeApply(t *testing.T) {
	owner := &vllmv1alpha1.VLLMInstance{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", UID: types.UID("owner-uid")}}
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", OwnerReferences: []metav1.OwnerReference{{UID: owner.GetUID(), Controller: ptrBool(true)}}}, Spec: appsv1.DeploymentSpec{Replicas: ptr(int32(2))}}
	applies := 0
	cl := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithObjects(dep).WithInterceptorFuncs(interceptor.Funcs{Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
		applies++
		return nil
	}}).Build()
	changed, err := remediateUnsafeDeployment(context.Background(), cl, nil, owner)
	if changed || err == nil || !strings.Contains(err.Error(), "authoritative API reader is required") {
		t.Fatalf("changed=%v err=%v, want required-reader error", changed, err)
	}
	if applies != 0 {
		t.Fatalf("apply calls=%d, want 0 when reader is nil", applies)
	}
}

func TestRemediateRejectsIdentityAndOwnerChangesIndependently(t *testing.T) {
	for _, tc := range []struct {
		name  string
		uid   types.UID
		owner types.UID
	}{
		{"uid changed", types.UID("new-dep"), types.UID("owner-uid")},
		{"owner changed", types.UID("dep-uid"), types.UID("other-owner")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := &vllmv1alpha1.VLLMInstance{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", UID: types.UID("owner-uid")}}
			cached := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", UID: types.UID("dep-uid"), OwnerReferences: []metav1.OwnerReference{{UID: owner.GetUID(), Controller: ptrBool(true)}}}, Spec: appsv1.DeploymentSpec{Replicas: ptr(int32(2))}}
			replaced := cached.DeepCopy()
			replaced.UID, replaced.OwnerReferences[0].UID, replaced.Spec.Replicas = tc.uid, tc.owner, ptr(int32(1))
			cachedClient := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithObjects(cached).WithInterceptorFuncs(interceptor.Funcs{Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
				return nil
			}}).Build()
			authoritative := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithObjects(replaced).Build()
			changed, err := remediateUnsafeDeployment(context.Background(), cachedClient, authoritative, owner)
			if changed || err == nil || !strings.Contains(err.Error(), "identity or ownership changed") {
				t.Fatalf("changed=%v err=%v, want identity/ownership error", changed, err)
			}
		})
	}
}

func TestRemediateUnsafeDeploymentConflictAndReadbackErrors(t *testing.T) {
	newFixture := func(t *testing.T) (client.Object, *appsv1.Deployment) {
		t.Helper()
		owner := &vllmv1alpha1.VLLMInstance{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", UID: types.UID("owner-uid")}}
		dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", OwnerReferences: []metav1.OwnerReference{{UID: owner.GetUID(), Controller: ptrBool(true)}}}, Spec: appsv1.DeploymentSpec{Replicas: ptr(int32(2))}}
		return owner, dep
	}
	for _, tc := range []struct {
		name  string
		apply interceptor.Funcs
		want  string
	}{
		{"conflict", interceptor.Funcs{Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
			return apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"}, "vi", errors.New("replicas owned"))
		}}, "apply Deployment remediation"},
		{"readback mismatch", interceptor.Funcs{Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
			return nil
		}}, "read back remediated Deployment replicas=2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, dep := newFixture(t)
			cl := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithObjects(dep).WithInterceptorFuncs(tc.apply).Build()
			changed, err := remediateUnsafeDeployment(context.Background(), cl, cl, owner)
			if changed || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("changed=%v err=%v, want error containing %q", changed, err, tc.want)
			}
		})
	}
}

func TestReplicaStorageScaleDownRecovery(t *testing.T) {
	for _, kind := range []string{"VLLMInstance", "LongContextInstance"} {
		t.Run(kind, func(t *testing.T) {
			pvc := &corev1.PersistentVolumeClaim{Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}}}
			if err := validateReplicaStorage(pvc, 2, false); err == nil {
				t.Fatal("replicas=2 on RWO must be rejected")
			}
			for _, replicas := range []int32{0, 1} {
				if err := validateReplicaStorage(pvc, replicas, false); err != nil {
					t.Fatalf("replicas=%d after scale-down: %v", replicas, err)
				}
			}
		})
	}
}

func TestReplicaStoragePositiveMountModesForBothKinds(t *testing.T) {
	cfg := presetSpec()
	effective, _, err := vllm.Resolve(&cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"VLLMInstance", "LongContextInstance"} {
		for _, tc := range []struct {
			name         string
			mode         corev1.PersistentVolumeAccessMode
			readOnly     bool
			wantReadOnly bool
		}{
			{"RWX", corev1.ReadWriteMany, false, false},
			{"ROX-read-only", corev1.ReadOnlyMany, true, true},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				pvc := &corev1.PersistentVolumeClaim{Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{tc.mode}}}
				if err := validateReplicaStorage(pvc, 2, tc.readOnly); err != nil {
					t.Fatalf("storage gate: %v", err)
				}
				effective.PVCReadOnly = tc.readOnly
				dep := vllm.BuildDeployment("instance", "ns", 2, effective, "models", corev1.SecretKeySelector{}, nil, metav1.OwnerReference{})
				var got *corev1.VolumeMount
				for _, m := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
					if m.Name == "models" {
						got = &m
						break
					}
				}
				if got == nil {
					t.Fatal("/models mount missing")
				}
				if got.ReadOnly != tc.wantReadOnly {
					t.Fatalf("/models readOnly=%v, want %v", got.ReadOnly, tc.wantReadOnly)
				}
			})
		}
	}
}

// TestReplicaStorageControllerRejectsEveryUnsafeMode verifies both controllers
// stop before either SSA apply and publish the exact storage-gate diagnosis.
func TestReplicaStorageControllerRejectsEveryUnsafeMode(t *testing.T) {
	cases := []struct {
		name  string
		modes []corev1.PersistentVolumeAccessMode
	}{
		{"RWO", []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}},
		{"RWO-Pod/unknown", []corev1.PersistentVolumeAccessMode{"ReadWriteOncePod"}},
		{"empty", nil},
		{"ROX-writable", []corev1.PersistentVolumeAccessMode{corev1.ReadOnlyMany}},
	}
	for _, kind := range []string{"VLLMInstance", "LongContextInstance"} {
		for _, tc := range cases {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				obj, preset := storageTestObjects(t, kind, ptr(int32(2)), nil, nil)
				pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pvc", Namespace: "ns"}, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: tc.modes}}
				var applies int
				inter := interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
					applies++
					return nil
				}}
				cl := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithStatusSubresource(obj).WithObjects(obj, preset, pvc).WithInterceptorFuncs(inter).Build()
				if _, err := reconcileStorageTestObject(cl, kind, obj); err != nil {
					t.Fatalf("Reconcile: %v", err)
				}
				if applies != 0 {
					t.Fatalf("apply calls=%d, want 0", applies)
				}
				got := newStorageTestObject(kind)
				if err := cl.Get(context.Background(), client.ObjectKeyFromObject(obj), got); err != nil {
					t.Fatal(err)
				}
				wantMsg := fmt.Sprintf("replicas=2 requires PVC access mode ReadWriteMany (or ReadOnlyMany with pvcReadOnly=true); got %v", tc.modes)
				storage, ready := storageAndReady(got)
				for _, cond := range []*metav1.Condition{storage, ready} {
					if cond == nil {
						t.Fatal("expected StorageReady and Ready conditions")
					}
					if cond.Status != metav1.ConditionFalse || cond.Reason != vllmv1alpha1.ReasonReplicaStorageUnsafe || cond.Message != wantMsg {
						t.Fatalf("condition=%+v, want False/%s/%q", cond, vllmv1alpha1.ReasonReplicaStorageUnsafe, wantMsg)
					}
				}
				if err := cl.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: obj.GetName()}, &appsv1.Deployment{}); err == nil {
					t.Fatal("Deployment unexpectedly exists")
				}
				if err := cl.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "svc-" + obj.GetName()}, &corev1.Service{}); err == nil {
					t.Fatal("Service unexpectedly exists")
				}
			})
		}
	}
}

// TestReplicaStorageControllerRendersMountAndHonorsOverride covers the
// controller path for both CR kinds. The spec-level true is overridden by the
// explicit effective-config override false; ROX read-only is checked separately.
func TestReplicaStorageControllerRendersMountAndHonorsOverride(t *testing.T) {
	for _, kind := range []string{"VLLMInstance", "LongContextInstance"} {
		for _, tc := range []struct {
			name                       string
			mode                       corev1.PersistentVolumeAccessMode
			specRO, overrideRO, wantRO bool
		}{
			{"RWX-writable", corev1.ReadWriteMany, true, false, false},
			{"ROX-read-only", corev1.ReadOnlyMany, false, true, true},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				obj, preset := storageTestObjects(t, kind, ptr(int32(2)), ptr(tc.specRO), ptr(tc.overrideRO))
				pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pvc", Namespace: "ns"}, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{tc.mode}}}
				var applied runtime.ApplyConfiguration
				var applyCalls int
				inter := interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
					applyCalls++
					if applied == nil {
						applied = obj
					}
					return nil
				}}
				cl := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithStatusSubresource(obj).WithObjects(obj, preset, pvc,
					&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: obj.GetName(), Namespace: "ns"}},
					&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc-" + obj.GetName(), Namespace: "ns"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{NodePort: 32000}}}},
				).WithInterceptorFuncs(inter).Build()
				if _, err := reconcileStorageTestObject(cl, kind, obj); err != nil {
					t.Fatalf("Reconcile: %v", err)
				}
				if applied == nil {
					t.Fatalf("Deployment apply was not captured (apply calls=%d)", applyCalls)
				}
				uProvider, ok := applied.(interface{ UnstructuredContent() map[string]any })
				if !ok {
					t.Fatalf("unexpected apply config type %T", applied)
				}
				u := uProvider.UnstructuredContent()
				mount := findModelsMount(u)
				if mount == nil {
					t.Fatal("/models mount missing from applied Deployment")
				}
				if got, _ := mount["readOnly"].(bool); got != tc.wantRO {
					t.Fatalf("mount readOnly=%v, want %v", got, tc.wantRO)
				}
			})
		}
	}
}

// TestReplicaStorageControllerRecoversAfterScaleDown proves an unsafe RWO
// multi-replica state becomes reconcilable at one replica for both controllers.
func TestReplicaStorageControllerRecoversAfterScaleDown(t *testing.T) {
	for _, kind := range []string{"VLLMInstance", "LongContextInstance"} {
		t.Run(kind, func(t *testing.T) {
			obj, preset := storageTestObjects(t, kind, ptr(int32(2)), nil, nil)
			pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pvc", Namespace: "ns"}, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}}}
			var applies int
			inter := interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				applies++
				return nil
			}}
			cl := fake.NewClientBuilder().WithScheme(fullScheme(t)).WithStatusSubresource(obj).WithObjects(obj, preset, pvc,
				&appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{Name: obj.GetName(), Namespace: "ns", Generation: 1},
					Status:     appsv1.DeploymentStatus{ObservedGeneration: 1, ReadyReplicas: 1, Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "Available", Message: "deployment available"}}},
				},
				&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc-" + obj.GetName(), Namespace: "ns"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{NodePort: 32000}}}},
			).WithInterceptorFuncs(inter).Build()
			if _, err := reconcileStorageTestObject(cl, kind, obj); err != nil {
				t.Fatal(err)
			}
			if applies != 0 {
				t.Fatalf("unsafe state applied %d resources", applies)
			}
			unsafe := newStorageTestObject(kind)
			if err := cl.Get(context.Background(), client.ObjectKeyFromObject(obj), unsafe); err != nil {
				t.Fatal(err)
			}
			storage, ready := storageAndReady(unsafe)
			if storage == nil || ready == nil || storage.Reason != vllmv1alpha1.ReasonReplicaStorageUnsafe || ready.Reason != vllmv1alpha1.ReasonReplicaStorageUnsafe {
				t.Fatalf("initial unsafe conditions: StorageReady=%+v Ready=%+v", storage, ready)
			}
			fresh := newStorageTestObject(kind)
			if err := cl.Get(context.Background(), client.ObjectKeyFromObject(obj), fresh); err != nil {
				t.Fatal(err)
			}
			setReplicas(fresh, 1)
			if err := cl.Update(context.Background(), fresh); err != nil {
				t.Fatal(err)
			}
			if _, err := reconcileStorageTestObject(cl, kind, obj); err != nil {
				t.Fatal(err)
			}
			if applies != 2 {
				t.Fatalf("recovered state apply calls=%d, want Deployment and Service", applies)
			}
			recovered := newStorageTestObject(kind)
			if err := cl.Get(context.Background(), client.ObjectKeyFromObject(obj), recovered); err != nil {
				t.Fatal(err)
			}
			storage, ready = storageAndReady(recovered)
			if storage == nil || storage.Status != metav1.ConditionTrue || storage.Reason != vllmv1alpha1.ReasonPVCFound || storage.Message != "PVC exists" {
				t.Fatalf("recovered StorageReady=%+v, want True/PVCFound/PVC exists", storage)
			}
			if ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != vllmv1alpha1.ReasonAllReady || ready.Message != "Deployment available, pods ready" {
				t.Fatalf("recovered Ready=%+v, want True/AllReady/Deployment available, pods ready", ready)
			}
			if storage.Reason == vllmv1alpha1.ReasonReplicaStorageUnsafe || ready.Reason == vllmv1alpha1.ReasonReplicaStorageUnsafe {
				t.Fatal("prior unsafe condition was not cleared")
			}
		})
	}
}

func newStorageTestObject(kind string) client.Object {
	if kind == "VLLMInstance" {
		return &vllmv1alpha1.VLLMInstance{}
	}
	return &vllmv1alpha1.LongContextInstance{}
}
func storageAndReady(obj client.Object) (*metav1.Condition, *metav1.Condition) {
	if x, ok := obj.(*vllmv1alpha1.VLLMInstance); ok {
		return findStorageCondition(x.Status.Conditions), findCond(x.Status.Conditions, vllmv1alpha1.ConditionReady)
	}
	x, ok := obj.(*vllmv1alpha1.LongContextInstance)
	if !ok {
		panic(fmt.Sprintf("unexpected object type %T", obj))
	}
	return findStorageCondition(x.Status.Conditions), findCond(x.Status.Conditions, vllmv1alpha1.ConditionReady)
}
func findModelsMount(u map[string]interface{}) map[string]interface{} {
	spec, _ := u["spec"].(map[string]interface{})
	tpl, _ := spec["template"].(map[string]interface{})
	ps, _ := tpl["spec"].(map[string]interface{})
	cs, _ := ps["containers"].([]interface{})
	if len(cs) == 0 {
		return nil
	}
	c, _ := cs[0].(map[string]interface{})
	ms, _ := c["volumeMounts"].([]interface{})
	for _, v := range ms {
		m, _ := v.(map[string]interface{})
		if m["name"] == "models" {
			return m
		}
	}
	return nil
}

func storageTestObjects(t *testing.T, kind string, replicas *int32, specRO, overrideRO *bool) (client.Object, client.Object) {
	count := int32(2)
	if replicas != nil {
		count = *replicas
	}
	if kind == "VLLMInstance" {
		o := &vllmv1alpha1.VLLMInstance{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", Generation: 1}, Spec: vllmv1alpha1.VLLMInstanceSpec{PresetRef: &vllmv1alpha1.PresetReference{Name: "p"}, PVCName: "pvc", Replicas: &count}}
		if specRO != nil {
			o.Spec.PVCReadOnly = specRO
		}
		if overrideRO != nil {
			o.Spec.Overrides = &vllmv1alpha1.ModelConfigOverrides{PVCReadOnly: overrideRO}
		}
		return o, &vllmv1alpha1.ModelPreset{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"}, Spec: presetSpec()}
	}
	o := &vllmv1alpha1.LongContextInstance{ObjectMeta: metav1.ObjectMeta{Name: "lci", Namespace: "ns", Generation: 1}, Spec: vllmv1alpha1.LongContextInstanceSpec{PresetRef: &vllmv1alpha1.LongContextPresetReference{Name: "p"}, PVCName: "pvc", Replicas: &count}}
	if specRO != nil {
		o.Spec.PVCReadOnly = specRO
	}
	if overrideRO != nil {
		o.Spec.Overrides = &vllmv1alpha1.LongContextOverrides{PVCReadOnly: overrideRO}
	}
	return o, &vllmv1alpha1.LongContextPreset{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"}, Spec: longContextPresetSpec()}
}

func reconcileStorageTestObject(cl client.Client, kind string, obj client.Object) (ctrl.Result, error) {
	key := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}
	if kind == "VLLMInstance" {
		return (&VLLMInstanceReconciler{Client: cl, APIReader: cl}).Reconcile(context.Background(), key)
	}
	return (&LongContextInstanceReconciler{Client: cl, APIReader: cl}).Reconcile(context.Background(), key)
}

func setReplicas(obj client.Object, replicas int32) {
	if x, ok := obj.(*vllmv1alpha1.VLLMInstance); ok {
		x.Spec.Replicas = &replicas
		return
	}
	x, ok := obj.(*vllmv1alpha1.LongContextInstance)
	if !ok {
		panic(fmt.Sprintf("unexpected object type %T", obj))
	}
	x.Spec.Replicas = &replicas
}

// TestReconcileStorageReadyConditionStableOnRepeatedUnsafeConfig is the
// regression for review vllmop-189-nla P2. A persistently unsafe
// replica/storage configuration used to refresh the StorageReady condition's
// LastTransitionTime on every reconcile: the controller staged
// StorageReady=True as soon as the PVC existed and then staged False when
// replica/storage validation failed, so apimeta.SetStatusCondition saw two
// transitions (False->True->False) per reconcile and minted a fresh
// LastTransitionTime each time. The status deep-equal skip therefore never
// fired (every reconcile re-wrote the status) and the timestamp misstated when
// the unsafe condition began. The fix stages StorageReady=True only after
// validation succeeds, so with a pre-existing False condition two consecutive
// failed validations leave LastTransitionTime unchanged and issue no status
// write.
func TestReconcileStorageReadyConditionStableOnRepeatedUnsafeConfig(t *testing.T) {
	tests := []struct {
		name           string
		object         client.Object
		preset         client.Object
		newObject      func() client.Object
		makeReconciler func(client.Client) reconcileRunner
		getCondition   func(client.Object) *metav1.Condition
	}{
		{
			name:      "VLLMInstance",
			object:    &vllmv1alpha1.VLLMInstance{ObjectMeta: metav1.ObjectMeta{Name: "vi", Namespace: "ns", Generation: 1}, Spec: vllmv1alpha1.VLLMInstanceSpec{PresetRef: &vllmv1alpha1.PresetReference{Name: "p"}, PVCName: "pvc", HFToken: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "hf"}, Key: "token"}, Replicas: ptr(int32(2))}},
			preset:    &vllmv1alpha1.ModelPreset{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"}, Spec: presetSpec()},
			newObject: func() client.Object { return &vllmv1alpha1.VLLMInstance{} },
			makeReconciler: func(c client.Client) reconcileRunner {
				return &VLLMInstanceReconciler{Client: c, APIReader: c}
			},
			getCondition: func(o client.Object) *metav1.Condition {
				instance, ok := o.(*vllmv1alpha1.VLLMInstance)
				if !ok {
					return nil
				}
				return findStorageCondition(instance.Status.Conditions)
			},
		},
		{
			name:      "LongContextInstance",
			object:    &vllmv1alpha1.LongContextInstance{ObjectMeta: metav1.ObjectMeta{Name: "lci", Namespace: "ns", Generation: 1}, Spec: vllmv1alpha1.LongContextInstanceSpec{PresetRef: &vllmv1alpha1.LongContextPresetReference{Name: "p"}, PVCName: "pvc", HFToken: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "hf"}, Key: "token"}, Replicas: ptr(int32(2))}},
			preset:    &vllmv1alpha1.LongContextPreset{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"}, Spec: longContextPresetSpec()},
			newObject: func() client.Object { return &vllmv1alpha1.LongContextInstance{} },
			makeReconciler: func(c client.Client) reconcileRunner {
				return &LongContextInstanceReconciler{Client: c, APIReader: c}
			},
			getCondition: func(o client.Object) *metav1.Condition {
				instance, ok := o.(*vllmv1alpha1.LongContextInstance)
				if !ok {
					return nil
				}
				return findStorageCondition(instance.Status.Conditions)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var wc writeCounter
			// RWO PVC + replicas=2 is persistently unsafe, and there is no
			// existing Deployment, so remediation is a no-op and the condition
			// message is stable across reconciles.
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "pvc", Namespace: "ns"},
				Spec:       corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}},
			}
			cl := fake.NewClientBuilder().
				WithScheme(fullScheme(t)).
				WithStatusSubresource(tc.object).
				WithObjects(tc.object, tc.preset, pvc).
				WithInterceptorFuncs(wc.funcs()).
				Build()
			r := tc.makeReconciler(cl)
			ctx := context.Background()
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc.object)}

			// Reconcile #1 establishes the pre-existing False condition.
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatalf("Reconcile #1: %v", err)
			}
			got := tc.newObject()
			if err := cl.Get(ctx, req.NamespacedName, got); err != nil {
				t.Fatalf("Get after Reconcile #1: %v", err)
			}
			cond1 := tc.getCondition(got)
			if cond1 == nil || cond1.Status != metav1.ConditionFalse || cond1.Reason != vllmv1alpha1.ReasonReplicaStorageUnsafe {
				t.Fatalf("StorageReady after Reconcile #1 = %+v, want False/%s", cond1, vllmv1alpha1.ReasonReplicaStorageUnsafe)
			}
			ltt1 := cond1.LastTransitionTime

			// Two consecutive failed validations against the pre-existing False
			// condition: the status skip must fire (0 writes) and
			// LastTransitionTime must not move.
			for i := 2; i <= 3; i++ {
				before := wc.total()
				if _, err := r.Reconcile(ctx, req); err != nil {
					t.Fatalf("Reconcile #%d: %v", i, err)
				}
				if delta := wc.total() - before; delta != 0 {
					t.Errorf("Reconcile #%d issued %d write(s) against an unchanged unsafe config; want 0 (the status skip must fire)", i, delta)
				}
				gotN := tc.newObject()
				if err := cl.Get(ctx, req.NamespacedName, gotN); err != nil {
					t.Fatalf("Get after Reconcile #%d: %v", i, err)
				}
				condN := tc.getCondition(gotN)
				if condN == nil {
					t.Fatalf("StorageReady condition missing after Reconcile #%d", i)
				}
				if !condN.LastTransitionTime.Time.Equal(ltt1.Time) {
					t.Errorf("StorageReady LastTransitionTime refreshed on Reconcile #%d: %v -> %v (want unchanged; it misstates when the unsafe condition began)",
						i, ltt1.Format("15:04:05.000000"), condN.LastTransitionTime.Format("15:04:05.000000"))
				}
			}
		})
	}
}
