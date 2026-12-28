package controllers

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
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
		{
			name:    "atomic spec.selector identical — satisfied",
			live:    map[string]any{"spec": map[string]any{"selector": map[string]any{"app": "vi"}}},
			desired: map[string]any{"spec": map[string]any{"selector": map[string]any{"app": "vi"}}},
			want:    true,
		},
		{
			name:    "atomic spec.selector with an extra live key — apply needed (P1 regression: a hand-added selector key that matches no pod empties endpoints)",
			live:    map[string]any{"spec": map[string]any{"selector": map[string]any{"app": "vi", "track": "absent"}}},
			desired: map[string]any{"spec": map[string]any{"selector": map[string]any{"app": "vi"}}},
			want:    false,
		},
		{
			name:    "atomic spec.selector missing a desired key — apply needed",
			live:    map[string]any{"spec": map[string]any{"selector": map[string]any{}}},
			desired: map[string]any{"spec": map[string]any{"selector": map[string]any{"app": "vi"}}},
			want:    false,
		},
		{
			name:    "non-atomic spec field still tolerates extra live keys (subset unchanged)",
			live:    map[string]any{"spec": map[string]any{"selector": map[string]any{"app": "vi"}, "nodeSelector": map[string]any{"disk": "ssd", "extra": "added-by-someone"}}},
			desired: map[string]any{"spec": map[string]any{"selector": map[string]any{"app": "vi"}, "nodeSelector": map[string]any{"disk": "ssd"}}},
			want:    true,
		},
		{
			name: "atomic credential-projection items identical — satisfied",
			live: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"volumes": []any{map[string]any{"name": "hf-token", "secret": map[string]any{
					"secretName": "hf", "defaultMode": int64(256),
					"items": []any{map[string]any{"key": "token", "path": "token"}},
				}}},
			}}}},
			desired: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"volumes": []any{map[string]any{"name": "hf-token", "secret": map[string]any{
					"secretName": "hf", "defaultMode": int64(256),
					"items": []any{map[string]any{"key": "token", "path": "token"}},
				}}},
			}}}},
			want: true,
		},
		{
			name: "atomic credential-projection item gains a mode — apply needed (P2 regression: a second manager adding mode 0777 leaves the credential file world-readable; the subset check cannot see the extra per-item key)",
			live: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"volumes": []any{map[string]any{"name": "hf-token", "secret": map[string]any{
					"secretName": "hf", "defaultMode": int64(256),
					"items": []any{map[string]any{"key": "token", "path": "token", "mode": int64(511)}},
				}}},
			}}}},
			desired: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"volumes": []any{map[string]any{"name": "hf-token", "secret": map[string]any{
					"secretName": "hf", "defaultMode": int64(256),
					"items": []any{map[string]any{"key": "token", "path": "token"}},
				}}},
			}}}},
			want: false,
		},
		{
			name: "atomic resourceFieldRef identical — satisfied",
			live: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "vllm", "env": []any{map[string]any{
					"name": "MEM_LIMIT",
					"valueFrom": map[string]any{"resourceFieldRef": map[string]any{
						"resource": "limits.memory", "divisor": "1Mi",
					}},
				}}}},
			}}}},
			desired: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "vllm", "env": []any{map[string]any{
					"name": "MEM_LIMIT",
					"valueFrom": map[string]any{"resourceFieldRef": map[string]any{
						"resource": "limits.memory", "divisor": "1Mi",
					}},
				}}}},
			}}}},
			want: true,
		},
		{
			name: "atomic resourceFieldRef gains a containerName — apply needed (P2 regression: a second manager adding containerName to a desired reference passes the subset gate, and under the Recreate strategy a name the pod does not contain stops the replacement pod from starting)",
			live: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "vllm", "env": []any{map[string]any{
					"name": "MEM_LIMIT",
					"valueFrom": map[string]any{"resourceFieldRef": map[string]any{
						"resource": "limits.memory", "divisor": "1Mi", "containerName": "not-in-this-pod",
					}},
				}}}},
			}}}},
			desired: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "vllm", "env": []any{map[string]any{
					"name": "MEM_LIMIT",
					"valueFrom": map[string]any{"resourceFieldRef": map[string]any{
						"resource": "limits.memory", "divisor": "1Mi",
					}},
				}}}},
			}}}},
			want: false,
		},
		{
			name: "atomic resourceFieldRef unset divisor equals the default — satisfied (the render serializes an unset divisor as the zero quantity \"0\"; the control plane treats it as \"1\", so a live \"1\" is not drift)",
			live: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "vllm", "env": []any{map[string]any{
					"name": "MEM_LIMIT",
					"valueFrom": map[string]any{"resourceFieldRef": map[string]any{
						"resource": "limits.memory", "divisor": "1",
					}},
				}}}},
			}}}},
			desired: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "vllm", "env": []any{map[string]any{
					"name": "MEM_LIMIT",
					"valueFrom": map[string]any{"resourceFieldRef": map[string]any{
						"resource": "limits.memory", "divisor": "0",
					}},
				}}}},
			}}}},
			want: true,
		},
		{
			name: "atomic resourceFieldRef equivalent divisors in different forms — satisfied (Quantity value equality: 1024Ki is 1Mi)",
			live: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "vllm", "env": []any{map[string]any{
					"name": "MEM_LIMIT",
					"valueFrom": map[string]any{"resourceFieldRef": map[string]any{
						"resource": "limits.memory", "divisor": "1024Ki",
					}},
				}}}},
			}}}},
			desired: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "vllm", "env": []any{map[string]any{
					"name": "MEM_LIMIT",
					"valueFrom": map[string]any{"resourceFieldRef": map[string]any{
						"resource": "limits.memory", "divisor": "1Mi",
					}},
				}}}},
			}}}},
			want: true,
		},
		{
			name: "atomic resourceFieldRef divisor drifts — apply needed",
			live: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "vllm", "env": []any{map[string]any{
					"name": "MEM_LIMIT",
					"valueFrom": map[string]any{"resourceFieldRef": map[string]any{
						"resource": "limits.memory", "divisor": "1Gi",
					}},
				}}}},
			}}}},
			desired: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "vllm", "env": []any{map[string]any{
					"name": "MEM_LIMIT",
					"valueFrom": map[string]any{"resourceFieldRef": map[string]any{
						"resource": "limits.memory", "divisor": "1Mi",
					}},
				}}}},
			}}}},
			want: false,
		},
		{
			name: "atomic fieldRef unset apiVersion equals the server default — satisfied (an empty apiVersion is defaulted to \"v1\" on write, so a live \"v1\" against a render that asserts none is not drift)",
			live: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "vllm", "env": []any{map[string]any{
					"name": "POD_NAME",
					"valueFrom": map[string]any{"fieldRef": map[string]any{
						"apiVersion": "v1", "fieldPath": "metadata.name",
					}},
				}}}},
			}}}},
			desired: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "vllm", "env": []any{map[string]any{
					"name": "POD_NAME",
					"valueFrom": map[string]any{"fieldRef": map[string]any{
						"fieldPath": "metadata.name",
					}},
				}}}},
			}}}},
			want: true,
		},
		{
			name: "atomic fieldRef fieldPath drifts — apply needed",
			live: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "vllm", "env": []any{map[string]any{
					"name": "POD_NAME",
					"valueFrom": map[string]any{"fieldRef": map[string]any{
						"apiVersion": "v1", "fieldPath": "metadata.namespace",
					}},
				}}}},
			}}}},
			desired: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "vllm", "env": []any{map[string]any{
					"name": "POD_NAME",
					"valueFrom": map[string]any{"fieldRef": map[string]any{
						"fieldPath": "metadata.name",
					}},
				}}}},
			}}}},
			want: false,
		},
		{
			name: "granular container list still tolerates an extra live key inside an element (subset unchanged — server defaults)",
			live: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "vllm", "image": "vllm:test", "terminationMessagePath": "/dev/termination-log"}},
			}}}},
			desired: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "vllm", "image": "vllm:test"}},
			}}}},
			want: true,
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
	return buildDeploymentWith(testEffectiveConfig(), name, namespace, replicas)
}

// buildDeploymentWith renders via the real builder with a caller-chosen
// EffectiveConfig, so tests can model config edits (cleared overrides, removed
// probes) as successive renders of the same object.
func buildDeploymentWith(e vllm.EffectiveConfig, name, namespace string, replicas int32) *appsv1.Deployment {
	return vllm.BuildDeployment(name, namespace, replicas, e, "pvc",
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

	// Seed through applyIfChanged itself, so the create stamps the annotation
	// exactly like the first reconcile after a rollout. (The fake client
	// refills the apply configuration after Apply, so the comparison below
	// rebuilds it fresh — also like a real reconcile.)
	var live0 appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &live0, dep, ac); err != nil {
		t.Fatalf("seed applyIfChanged: %v", err)
	}
	if wc.applies != 1 {
		t.Fatalf("seed applyIfChanged issued %d applies, want 1 (create)", wc.applies)
	}
	ac, err = toApplyConfiguration(buildTestDeployment("vi", "ns", 1))
	if err != nil {
		t.Fatalf("rebuild apply configuration: %v", err)
	}

	// The second applyIfChanged against the identical desired state must skip.
	var live appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &live, dep, ac); err != nil {
		t.Fatalf("applyIfChanged: %v", err)
	}
	if wc.applies != 1 {
		t.Errorf("applyIfChanged issued %d apply call(s) against an already-satisfied live object; want the seed create only (1)", wc.applies)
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
	// Seed through applyIfChanged so the create stamps the annotation.
	var live0 appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &live0, dep, ac); err != nil {
		t.Fatalf("seed applyIfChanged: %v", err)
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
	if _, err := applyIfChanged(ctx, cl, &probe, freshDep, freshAC); err != nil {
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
	// Seed through applyIfChanged so the create stamps the annotation; the
	// drift below must then be caught by the subset gate, not the hash gate.
	var live0 appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &live0, dep, ac); err != nil {
		t.Fatalf("seed applyIfChanged: %v", err)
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
	if _, err := applyIfChanged(ctx, cl, &probe, freshDep, freshAC); err != nil {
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
	if _, err := applyIfChanged(ctx, cl, &probe, dep, ac); err != nil {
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

// TestDesiredContentHash pins the fixed-point and sensitivity properties of
// the annotation that catches subtractive renders.
func TestDesiredContentHash(t *testing.T) {
	u := map[string]any{
		"metadata": map[string]any{"name": "x", "namespace": "ns"},
		"spec":     map[string]any{"replicas": int64(1)},
	}
	h1, err := desiredContentHash(u)
	if err != nil {
		t.Fatalf("desiredContentHash: %v", err)
	}
	if h1 == "" {
		t.Fatal("empty hash")
	}

	// Deterministic: identical content hashes identically.
	h2, err := desiredContentHash(u)
	if err != nil {
		t.Fatalf("desiredContentHash: %v", err)
	}
	if h1 != h2 {
		t.Errorf("hash not deterministic: %s != %s", h1, h2)
	}

	// Fixed point: hashing content that already carries the stamped annotation
	// yields the same hash (the annotation is excluded from the digest).
	stampDesiredHash(u, h1)
	h3, err := desiredContentHash(u)
	if err != nil {
		t.Fatalf("desiredContentHash after stamp: %v", err)
	}
	if h3 != h1 {
		t.Errorf("hash not a fixed point after stamping: %s != %s", h3, h1)
	}
	got, ok := desiredHashOf(u)
	if !ok || got != h1 {
		t.Errorf("desiredHashOf = %q, %v; want %q, true", got, ok, h1)
	}

	// Sensitive: any content change changes the hash — including a SUBTRACTIVE
	// one (a key the render no longer asserts).
	if spec, ok := u["spec"].(map[string]any); ok {
		delete(spec, "replicas")
	}
	h4, err := desiredContentHash(u)
	if err != nil {
		t.Fatalf("desiredContentHash after removal: %v", err)
	}
	if h4 == h1 {
		t.Error("subtractive content change did not change the hash")
	}

	// Missing annotation reads as absent, never as a match.
	if _, ok := desiredHashOf(map[string]any{"metadata": map[string]any{"name": "y"}}); ok {
		t.Error("desiredHashOf reported an annotation on an object without one")
	}
}

// TestApplyIfChanged_AppliesWhenDesiredContentShrinks is the regression for
// the subtractive-render gap: when a config edit makes the builder OMIT fields
// it previously rendered — e.g. the memoryRequest/memoryLimit overrides are
// cleared to "" — the subset comparison alone still passes (desired no longer
// mentions the stale fields, and no list changes length), so the skip would
// strand the old settings forever. The desiredHashAnnotation gate catches it:
// the render's content hash changed, the live annotation is stale, and exactly
// one corrective apply is re-issued. (The fake client approximates SSA with a
// strategic merge patch and does not model field REMOVAL on the real server;
// the operator-side contract under test is that the apply is re-issued.)
func TestApplyIfChanged_AppliesWhenDesiredContentShrinks(t *testing.T) {
	scheme := fullScheme(t)
	ctx := context.Background()

	// Render 1: memory request/limit set.
	e1 := testEffectiveConfig()
	e1.MemoryRequest = "64Gi"
	e1.MemoryLimit = "64Gi"
	dep1 := buildDeploymentWith(e1, "vi", "ns", 1)
	ac1, err := toApplyConfiguration(dep1)
	if err != nil {
		t.Fatalf("toApplyConfiguration: %v", err)
	}

	var wc writeCounter
	cl := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(wc.funcs()).Build()
	// Seed through applyIfChanged so the create stamps render 1's hash; the
	// subtractive render below must then be caught by the hash gate (the
	// subset gate alone would pass, which is the gap being regressed).
	var live0 appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &live0, dep1, ac1); err != nil {
		t.Fatalf("seed applyIfChanged: %v", err)
	}
	if wc.applies != 1 {
		t.Fatalf("seed applyIfChanged issued %d applies, want 1 (create)", wc.applies)
	}

	// Render 2: both overrides cleared — the builder omits the memory keys.
	e2 := testEffectiveConfig()
	dep2 := buildDeploymentWith(e2, "vi", "ns", 1)
	ac2, err := toApplyConfiguration(dep2)
	if err != nil {
		t.Fatalf("toApplyConfiguration: %v", err)
	}

	before := wc.applies
	var probe appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &probe, dep2, ac2); err != nil {
		t.Fatalf("applyIfChanged: %v", err)
	}
	if wc.applies != before+1 {
		t.Errorf("applyIfChanged issued %d apply call(s) for a subtractive render (memory cleared); want exactly 1 corrective apply", wc.applies-before)
	}

	// The corrective apply stamped the new content hash; a reconcile with the
	// same (shrunk) content now skips.
	ac3, err := toApplyConfiguration(buildDeploymentWith(e2, "vi", "ns", 1))
	if err != nil {
		t.Fatalf("toApplyConfiguration: %v", err)
	}
	before2 := wc.applies
	var probe2 appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &probe2, dep2, ac3); err != nil {
		t.Fatalf("applyIfChanged: %v", err)
	}
	if wc.applies != before2 {
		t.Errorf("applyIfChanged issued %d apply call(s) after the subtractive render was applied; want 0 (skip)", wc.applies-before2)
	}
}

// TestApplyIfChanged_AppliesWhenProbeRemoved mirrors the memory regression for
// a probe removed through a preset edit: the startupProbe key disappears from
// the render, the subset comparison would skip, and the hash gate must not.
func TestApplyIfChanged_AppliesWhenProbeRemoved(t *testing.T) {
	scheme := fullScheme(t)
	ctx := context.Background()

	// Render 1: startup probe configured.
	e1 := testEffectiveConfig()
	e1.StartupProbe = &vllmv1alpha1.ProbeConfig{InitialDelaySeconds: 30, PeriodSeconds: 10, FailureThreshold: 3}
	dep1 := buildDeploymentWith(e1, "vi", "ns", 1)
	ac1, err := toApplyConfiguration(dep1)
	if err != nil {
		t.Fatalf("toApplyConfiguration: %v", err)
	}

	var wc writeCounter
	cl := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(wc.funcs()).Build()
	// Seed through applyIfChanged so the create stamps render 1's hash; the
	// subtractive render below must then be caught by the hash gate (the
	// subset gate alone would pass, which is the gap being regressed).
	var live0 appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &live0, dep1, ac1); err != nil {
		t.Fatalf("seed applyIfChanged: %v", err)
	}
	if wc.applies != 1 {
		t.Fatalf("seed applyIfChanged issued %d applies, want 1 (create)", wc.applies)
	}

	// Render 2: probe removed (nil StartupProbe renders no startupProbe key).
	e2 := testEffectiveConfig()
	dep2 := buildDeploymentWith(e2, "vi", "ns", 1)
	ac2, err := toApplyConfiguration(dep2)
	if err != nil {
		t.Fatalf("toApplyConfiguration: %v", err)
	}

	before := wc.applies
	var probe appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &probe, dep2, ac2); err != nil {
		t.Fatalf("applyIfChanged: %v", err)
	}
	if wc.applies != before+1 {
		t.Errorf("applyIfChanged issued %d apply call(s) for a subtractive render (probe removed); want exactly 1 corrective apply", wc.applies-before)
	}
}

// TestApplyIfChanged_ServiceSelectorAtomic is the regression for review
// vllmop-189-nla P1: Service spec.selector is an atomic field. The old subset
// comparison treated an extra live selector key as "satisfied" (desired {app}
// is a subset of live {app, track}), so a hand-added key that matches no pod —
// which empties the Service's endpoints — was never corrected: every reconcile
// skipped and the Service stayed broken. Atomic fields now demand exact
// equality: the extra key forces exactly one corrective apply, whose forced SSA
// restores the whole selector map, and the next reconcile skips.
func TestApplyIfChanged_ServiceSelectorAtomic(t *testing.T) {
	scheme := fullScheme(t)
	ctx := context.Background()
	ownerRef := metav1.OwnerReference{
		APIVersion: "vllm.aatchison.io/v1alpha1",
		Kind:       "LongContextInstance",
		Name:       "vi",
		UID:        "owner-uid",
	}
	buildSvc := func() *corev1.Service {
		return vllm.BuildService("vi", "ns", corev1.ServiceTypeClusterIP, nil, ownerRef)
	}

	var wc writeCounter
	cl := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(wc.funcs()).Build()

	// Seed: the first applyIfChanged creates the Service and stamps the hash.
	svc := buildSvc()
	ac, err := toApplyConfiguration(svc)
	if err != nil {
		t.Fatalf("toApplyConfiguration (seed): %v", err)
	}
	var live0 corev1.Service
	if _, err := applyIfChanged(ctx, cl, &live0, svc, ac); err != nil {
		t.Fatalf("seed applyIfChanged: %v", err)
	}
	if wc.applies != 1 {
		t.Fatalf("seed issued %d applies, want 1 (create)", wc.applies)
	}

	// Someone else adds a selector key that matches no pod (a different field
	// manager, so the operator's next apply is what must restore the field).
	var got corev1.Service
	if err := cl.Get(ctx, client.ObjectKeyFromObject(svc), &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	got.Spec.Selector["track"] = "absent"
	if err := cl.Update(ctx, &got, client.FieldOwner("kubectl")); err != nil {
		t.Fatalf("Update (add unmatched selector key): %v", err)
	}

	// Same desired render: the atomic gate must detect the mismatch and issue
	// exactly one corrective apply, which restores the selector.
	ac2, err := toApplyConfiguration(buildSvc())
	if err != nil {
		t.Fatalf("toApplyConfiguration #2: %v", err)
	}
	var live1 corev1.Service
	if _, err := applyIfChanged(ctx, cl, &live1, svc, ac2); err != nil {
		t.Fatalf("applyIfChanged #1: %v", err)
	}
	if wc.applies != 2 {
		t.Errorf("after an unmatched selector key was added, applyIfChanged issued %d total applies; want 2 (seed + exactly 1 corrective)", wc.applies)
	}
	var afterFix corev1.Service
	if err := cl.Get(ctx, client.ObjectKeyFromObject(svc), &afterFix); err != nil {
		t.Fatalf("Get after corrective apply: %v", err)
	}
	if len(afterFix.Spec.Selector) != 1 || afterFix.Spec.Selector["app"] != "vi" {
		t.Errorf("selector after corrective apply = %v, want exactly {app: vi} (atomic field restored)", afterFix.Spec.Selector)
	}

	// The next reconcile skips (0 writes).
	ac3, err := toApplyConfiguration(buildSvc())
	if err != nil {
		t.Fatalf("toApplyConfiguration #3: %v", err)
	}
	before := wc.applies
	var live2 corev1.Service
	if _, err := applyIfChanged(ctx, cl, &live2, svc, ac3); err != nil {
		t.Fatalf("applyIfChanged #2: %v", err)
	}
	if wc.applies != before {
		t.Errorf("next reconcile issued %d apply(s) against a restored atomic selector; want 0 (skip)", wc.applies-before)
	}
}

// TestApplyIfChanged_CredentialProjectionItemsAtomic is the regression for
// review vllmop-189-nlb P2. Both instance controllers render a Deployment whose
// HF-token (and optional API-key) volume is a SecretVolumeSource whose Items the
// builder emits as a complete []KeyToPath{key, path} — no per-item Mode, which
// the projected file inherits from the volume's DefaultMode (0400). The v1
// OpenAPI schema marks SecretVolumeSource.Items atomic, and the API server
// injects no per-item default, so an item's optional Mode is an EXTRA live key
// the old one-way subset comparison could not see: a second field manager adding
// mode 0777 left the desired hash, list length, key, path and volume default
// unchanged, so every reconcile skipped and the credential file stayed
// world-readable. Atomic items now demand exact equality: the override forces
// exactly one corrective apply, whose forced SSA restores the rendered items
// (dropping the override), and the next reconcile skips. Both projections are
// exercised.
func TestApplyIfChanged_CredentialProjectionItemsAtomic(t *testing.T) {
	scheme := fullScheme(t)
	ctx := context.Background()
	ownerRef := metav1.OwnerReference{
		APIVersion: "vllm.aatchison.io/v1alpha1",
		Kind:       "LongContextInstance",
		Name:       "vi",
		UID:        "owner-uid",
	}
	hfToken := corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "hf"}, Key: "token"}
	apiKey := &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "ak"}, Key: "key"}
	// Render through the real builder WITH an API key so both credential
	// projections (hf-token and vllm-api-key) are present.
	build := func() *appsv1.Deployment {
		return vllm.BuildDeployment("vi", "ns", 1, testEffectiveConfig(), "pvc", hfToken, apiKey, ownerRef)
	}

	var wc writeCounter
	cl := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(wc.funcs()).Build()

	// Seed: the first applyIfChanged creates the Deployment and stamps the hash
	// plus a fresh last-applied-at marker.
	dep := build()
	ac, err := toApplyConfiguration(dep)
	if err != nil {
		t.Fatalf("toApplyConfiguration (seed): %v", err)
	}
	var live0 appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &live0, dep, ac); err != nil {
		t.Fatalf("seed applyIfChanged: %v", err)
	}
	if wc.applies != 1 {
		t.Fatalf("seed issued %d applies, want 1 (create)", wc.applies)
	}
	// Sanity: the builder really emits items with key+path and no per-item mode.
	if m := secretItemModes(build(), vllm.HFTokenVolumeName); len(m) == 0 || m[0] != nil {
		t.Fatalf("seed render hf-token item modes = %v, want exactly one nil mode", m)
	}

	// A second field manager adds mode 0777 to BOTH credential projections'
	// items. The builder emitted only key+path, so this is an extra live key.
	var live appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(dep), &live); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !setSecretItemModes(&live, vllm.HFTokenVolumeName, int32(0o777)) ||
		!setSecretItemModes(&live, vllm.APIKeyVolumeName, int32(0o777)) {
		t.Fatalf("could not locate a credential volume to drift")
	}
	if err := cl.Update(ctx, &live, client.FieldOwner("kubectl")); err != nil {
		t.Fatalf("Update (add item mode): %v", err)
	}

	// Same desired render: the atomic items gate must detect the mismatch and
	// issue exactly one corrective apply.
	ac2, err := toApplyConfiguration(build())
	if err != nil {
		t.Fatalf("toApplyConfiguration #2: %v", err)
	}
	var live1 appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &live1, dep, ac2); err != nil {
		t.Fatalf("applyIfChanged #1: %v", err)
	}
	if wc.applies != 2 {
		t.Errorf("after an item mode override was added, applyIfChanged issued %d total applies; want 2 (seed + exactly 1 corrective)", wc.applies)
	}

	// The corrective apply must have restored the rendered items — no per-item
	// mode on either projection — so the files go back to the inherited 0400.
	var afterFix appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(dep), &afterFix); err != nil {
		t.Fatalf("Get after corrective apply: %v", err)
	}
	for _, vol := range []string{vllm.HFTokenVolumeName, vllm.APIKeyVolumeName} {
		for _, m := range secretItemModes(&afterFix, vol) {
			if m != nil {
				t.Errorf("volume %q item still has mode %d after corrective apply; want nil (inherited 0400)", vol, *m)
			}
		}
	}

	// The next reconcile skips (0 writes).
	ac3, err := toApplyConfiguration(build())
	if err != nil {
		t.Fatalf("toApplyConfiguration #3: %v", err)
	}
	before := wc.applies
	var live2 appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &live2, dep, ac3); err != nil {
		t.Fatalf("applyIfChanged #2: %v", err)
	}
	if wc.applies != before {
		t.Errorf("next reconcile issued %d apply(s) against restored credential items; want 0 (skip)", wc.applies-before)
	}
}

// secretItemModes returns the per-item Mode of a named Secret volume (nil for
// every item when the builder emitted key+path only). It fails the test's
// assumptions by returning an empty slice when the volume is absent.
func secretItemModes(dep *appsv1.Deployment, volName string) []*int32 {
	for i := range dep.Spec.Template.Spec.Volumes {
		v := &dep.Spec.Template.Spec.Volumes[i]
		if v.Name == volName && v.Secret != nil {
			modes := make([]*int32, 0, len(v.Secret.Items))
			for j := range v.Secret.Items {
				modes = append(modes, v.Secret.Items[j].Mode)
			}
			return modes
		}
	}
	return nil
}

// setSecretItemModes sets Mode on every item of a named Secret volume, reporting
// whether the volume was found.
func setSecretItemModes(dep *appsv1.Deployment, volName string, mode int32) bool {
	found := false
	for i := range dep.Spec.Template.Spec.Volumes {
		v := &dep.Spec.Template.Spec.Volumes[i]
		if v.Name == volName && v.Secret != nil {
			found = true
			for j := range v.Secret.Items {
				v.Secret.Items[j].Mode = ptr(mode)
			}
		}
	}
	return found
}

// TestApplyIfChanged_ResyncSafetyNet is the regression for the bounded safety
// net (review vllmop-189-nlb fix 2). The subset comparison is one-way: it proves
// every field this render asserts is present in live, but cannot see every way
// live can differ, so a false skip could strand drift forever. The resync net
// forces an apply once applyResyncPeriod has elapsed since the last apply, so
// any missed drift is corrected within the period while steady-state writes drop
// from one per reconcile to one per period. This test pins the timing: a fresh
// marker skips, an overdue marker applies even though the hash matches and the
// subset comparison passes, and the forced apply re-stamps a fresh marker so the
// next reconcile skips again.
func TestApplyIfChanged_ResyncSafetyNet(t *testing.T) {
	scheme := fullScheme(t)
	ctx := context.Background()
	dep := buildTestDeployment("vi", "ns", 1)

	var wc writeCounter
	cl := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(wc.funcs()).Build()

	// Seed: creates the Deployment and stamps a fresh last-applied-at marker.
	ac, err := toApplyConfiguration(dep)
	if err != nil {
		t.Fatalf("toApplyConfiguration (seed): %v", err)
	}
	var live0 appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &live0, dep, ac); err != nil {
		t.Fatalf("seed applyIfChanged: %v", err)
	}
	if wc.applies != 1 {
		t.Fatalf("seed issued %d applies, want 1 (create)", wc.applies)
	}

	// Steady state with a fresh marker: hash matches, subset passes => skip.
	freshAC, err := toApplyConfiguration(buildTestDeployment("vi", "ns", 1))
	if err != nil {
		t.Fatalf("toApplyConfiguration (fresh): %v", err)
	}
	var probeFresh appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &probeFresh, dep, freshAC); err != nil {
		t.Fatalf("applyIfChanged (fresh): %v", err)
	}
	if wc.applies != 1 {
		t.Errorf("fresh-marker reconcile issued %d apply(s); want 0 (skip)", wc.applies-1)
	}

	// Backdate the marker beyond the resync period. The hash and the rendered
	// content are unchanged, so only the resync net can motivate an apply here.
	var live appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(dep), &live); err != nil {
		t.Fatalf("Get: %v", err)
	}
	overdue := time.Now().Add(-applyResyncPeriod - time.Minute).UTC().Format(time.RFC3339)
	if live.Annotations == nil {
		live.Annotations = map[string]string{}
	}
	live.Annotations[lastApplyTimeAnnotation] = overdue
	if err := cl.Update(ctx, &live); err != nil {
		t.Fatalf("Update (backdate marker): %v", err)
	}

	// Overdue marker: the resync net must fire and issue exactly one apply even
	// though the hash matches and the subset comparison would pass.
	overdueAC, err := toApplyConfiguration(buildTestDeployment("vi", "ns", 1))
	if err != nil {
		t.Fatalf("toApplyConfiguration (overdue): %v", err)
	}
	var probeOverdue appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &probeOverdue, dep, overdueAC); err != nil {
		t.Fatalf("applyIfChanged (overdue): %v", err)
	}
	if wc.applies != 2 {
		t.Errorf("overdue-marker reconcile issued %d apply(s); want exactly 1 (resync safety net)", wc.applies-1)
	}

	// The forced apply re-stamped a fresh marker; the next reconcile skips.
	afterAC, err := toApplyConfiguration(buildTestDeployment("vi", "ns", 1))
	if err != nil {
		t.Fatalf("toApplyConfiguration (after): %v", err)
	}
	var probeAfter appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &probeAfter, dep, afterAC); err != nil {
		t.Fatalf("applyIfChanged (after): %v", err)
	}
	if wc.applies != 2 {
		t.Errorf("post-resync reconcile issued %d apply(s); want 0 (skip, marker refreshed)", wc.applies-2)
	}
}

// ---------------------------------------------------------------------------
// resync deadline scheduling (review vllmop-189-nlc P2)
// ---------------------------------------------------------------------------

// TestNextResyncIn pins the helper that turns child resync deadlines into a
// RequeueAfter. The contract the controllers rely on: the earliest non-zero
// deadline wins; a deadline that is due or has passed yields resyncRetryDelay — a
// short, strictly positive delay, NEVER 0, because controller-runtime forgets a
// request whose RequeueAfter is 0 (a quiet Ready key would go unscheduled past the
// ten-minute promise, review vllmop-189-nld P2); a deadline beyond the period — or
// no deadline at all — yields the full period, so a stray future marker can never
// push the safety net out further than one period.
func TestNextResyncIn(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	period := applyResyncPeriod

	tests := []struct {
		name      string
		deadlines []time.Time
		want      time.Duration
	}{
		{"no deadlines → full period", nil, period},
		{"all zero → full period", []time.Time{{}, {}}, period},
		{"earliest wins", []time.Time{now.Add(7 * time.Minute), now.Add(3 * time.Minute), now.Add(9 * time.Minute)}, 3 * time.Minute},
		{"past deadline → short positive retry, never 0", []time.Time{now.Add(-time.Minute)}, resyncRetryDelay},
		{"deadline exactly now → short positive retry, never 0", []time.Time{now}, resyncRetryDelay},
		{"earliest past wins over later future", []time.Time{now.Add(5 * time.Minute), now.Add(-2 * time.Second)}, resyncRetryDelay},
		{"future beyond period clamps to period", []time.Time{now.Add(30 * time.Minute)}, period},
		{"exact deadline preserved", []time.Time{now.Add(5 * time.Minute)}, 5 * time.Minute},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := nextResyncIn(now, tc.deadlines...)
			if got != tc.want {
				t.Errorf("nextResyncIn(%v) = %v, want %v", tc.deadlines, got, tc.want)
			}
			// The lost-wake-up invariant: a scheduled resync must never be 0 or
			// negative, or controller-runtime drops the request.
			if got <= 0 {
				t.Errorf("nextResyncIn(%v) = %v, want a strictly positive delay (0 is forgotten by the workqueue)", tc.deadlines, got)
			}
		})
	}
}

// TestResyncOverdue_FutureAndUnparseable pins the round-c hardening of the resync
// gate: a marker in the FUTURE (clock skew or a hand-edit) or one that does not
// parse is treated as overdue, so the net re-applies and re-stamps now instead of
// letting the future timestamp push the next deadline out by the skew. A missing
// marker is overdue too; a fresh marker is not.
func TestResyncOverdue_FutureAndUnparseable(t *testing.T) {
	marker := func(s string) map[string]any {
		return map[string]any{"metadata": map[string]any{"annotations": map[string]any{lastApplyTimeAnnotation: s}}}
	}
	tests := []struct {
		name  string
		liveU map[string]any
		want  bool
	}{
		{"missing marker → overdue", map[string]any{}, true},
		{"unparseable marker → overdue", marker("not-a-timestamp"), true},
		{"future marker → overdue", marker(time.Now().Add(1 * time.Hour).UTC().Format(time.RFC3339)), true},
		{"fresh marker → not overdue", marker(time.Now().Add(-1 * time.Minute).UTC().Format(time.RFC3339)), false},
		{"older than period → overdue", marker(time.Now().Add(-applyResyncPeriod - time.Minute).UTC().Format(time.RFC3339)), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resyncOverdue(tc.liveU); got != tc.want {
				t.Errorf("resyncOverdue = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestApplyIfChanged_ReturnsResyncDeadline pins the round-c change: applyIfChanged
// returns the next resync deadline so the controllers can schedule a reconcile by
// the EARLIEST child deadline. An apply returns applyTime + period; a skip returns
// the LIVE marker's time + period — critically NOT now + period, so a skip does not
// restart the full period on every reconcile (which would strand a workload whose
// marker is, say, 9 minutes old for another full period). The skip assertion pins
// the deadline to the backdated marker's time + period, which a "restart the full
// period" regression would miss by five minutes.
func TestApplyIfChanged_ReturnsResyncDeadline(t *testing.T) {
	scheme := fullScheme(t)
	ctx := context.Background()
	dep := buildTestDeployment("vi", "ns", 1)

	var wc writeCounter
	cl := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(wc.funcs()).Build()

	// Apply path (seed): returns applyTime + period.
	ac, err := toApplyConfiguration(dep)
	if err != nil {
		t.Fatalf("toApplyConfiguration (seed): %v", err)
	}
	var live0 appsv1.Deployment
	deadline, err := applyIfChanged(ctx, cl, &live0, dep, ac)
	if err != nil {
		t.Fatalf("seed applyIfChanged: %v", err)
	}
	now := time.Now()
	if deadline.IsZero() || deadline.Before(now) || deadline.After(now.Add(applyResyncPeriod)) {
		t.Errorf("apply deadline = %v, want within (now, now+%v]", deadline, applyResyncPeriod)
	}

	// Skip path with a KNOWN backdated marker (5 minutes old — still fresh, so the
	// skip gates pass). The returned deadline must be marker + period, i.e. ~now +
	// 5min, NOT now + period. A skip that restarted the full period would return
	// ~now + 10min and fail this assertion.
	backdate := time.Now().Add(-5 * time.Minute)
	var cur appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(dep), &cur); err != nil {
		t.Fatalf("Get (backdate): %v", err)
	}
	if cur.Annotations == nil {
		cur.Annotations = map[string]string{}
	}
	cur.Annotations[lastApplyTimeAnnotation] = backdate.UTC().Format(time.RFC3339)
	if err := cl.Update(ctx, &cur); err != nil {
		t.Fatalf("Update (backdate marker): %v", err)
	}
	// Read the stored marker back (RFC3339 carries second precision) so the
	// expected deadline is computed from exactly what the comparator will parse.
	var stored appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(dep), &stored); err != nil {
		t.Fatalf("Get (stored marker): %v", err)
	}
	storedMarker, err := time.Parse(time.RFC3339, stored.Annotations[lastApplyTimeAnnotation])
	if err != nil {
		t.Fatalf("parse stored marker %q: %v", stored.Annotations[lastApplyTimeAnnotation], err)
	}

	freshAC, err := toApplyConfiguration(buildTestDeployment("vi", "ns", 1))
	if err != nil {
		t.Fatalf("toApplyConfiguration (fresh): %v", err)
	}
	var probe appsv1.Deployment
	before := wc.applies
	deadline2, err := applyIfChanged(ctx, cl, &probe, dep, freshAC)
	if err != nil {
		t.Fatalf("applyIfChanged (backdated fresh): %v", err)
	}
	if wc.applies != before {
		t.Fatalf("backdated-marker reconcile issued %d apply(s); want 0 (skip, marker still fresh)", wc.applies-before)
	}
	wantDeadline := storedMarker.Add(applyResyncPeriod)
	if diff := deadline2.Sub(wantDeadline); diff > 2*time.Second || diff < -2*time.Second {
		t.Errorf("skip deadline = %v, want marker+period = %v (±2s); a skip that restarts the full period would return ~now+%v instead",
			deadline2, wantDeadline, applyResyncPeriod)
	}
}

// configMapEnvConfig returns an EffectiveConfig whose container carries one
// EnvVar sourced from a ConfigMap key (name + key, optional unset), modelling a
// preset-supplied reference the builder merges into the Deployment.
func configMapEnvConfig() vllm.EffectiveConfig {
	e := testEffectiveConfig()
	e.Env = []corev1.EnvVar{{
		Name: "CONFIG_FILE",
		ValueFrom: &corev1.EnvVarSource{
			ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "preset-config"},
				Key:                  "config.yaml",
			},
		},
	}}
	return e
}

// setConfigMapRefOptional sets Optional on the named env var's ConfigMapKeyRef,
// reporting whether the var was found.
func setConfigMapRefOptional(dep *appsv1.Deployment, envName string, optional bool) bool {
	for i := range dep.Spec.Template.Spec.Containers {
		c := &dep.Spec.Template.Spec.Containers[i]
		for j := range c.Env {
			if c.Env[j].Name == envName && c.Env[j].ValueFrom != nil && c.Env[j].ValueFrom.ConfigMapKeyRef != nil {
				c.Env[j].ValueFrom.ConfigMapKeyRef.Optional = ptr(optional)
				return true
			}
		}
	}
	return false
}

// configMapRefOptional reads back the Optional field of the named env var's
// ConfigMapKeyRef: nil means the reference is required (the key must exist), a
// non-nil pointer is whatever value the live object carries. It fails the test's
// assumptions by returning ok=false when the var or reference is absent.
func configMapRefOptional(dep *appsv1.Deployment, envName string) (optional *bool, ok bool) {
	for i := range dep.Spec.Template.Spec.Containers {
		c := &dep.Spec.Template.Spec.Containers[i]
		for j := range c.Env {
			if c.Env[j].Name == envName && c.Env[j].ValueFrom != nil && c.Env[j].ValueFrom.ConfigMapKeyRef != nil {
				return c.Env[j].ValueFrom.ConfigMapKeyRef.Optional, true
			}
		}
	}
	return nil, false
}

// TestApplyIfChanged_ConfigMapRefDriftCorrected is the round-d regression for the
// required ConfigMap key becoming optional (review vllmop-189-nld P2). A preset
// renders a ConfigMap key reference (name + key, required). ConfigMapKeySelector
// is atomic in the schema, so the reference is compared as a whole value: a second
// manager adding optional: true — an EXTRA live key the one-way subset comparison
// cannot see — is caught on the drift event itself, not deferred to the resync
// period. The corrective forced SSA apply restores the required reference (drops
// the added optional), and the next reconcile skips. The round-c version of this
// test only proved the resync net eventually fired after a manual backdate; this
// one proves the atomic comparison corrects immediately and reads the reference
// back.
func TestApplyIfChanged_ConfigMapRefDriftCorrected(t *testing.T) {
	scheme := fullScheme(t)
	ctx := context.Background()
	build := func() *appsv1.Deployment {
		return buildDeploymentWith(configMapEnvConfig(), "vi", "ns", 1)
	}

	var wc writeCounter
	cl := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(wc.funcs()).Build()

	// Seed: creates the Deployment and stamps hash + fresh marker. The reference
	// is required (optional unset).
	dep := build()
	ac, err := toApplyConfiguration(dep)
	if err != nil {
		t.Fatalf("toApplyConfiguration (seed): %v", err)
	}
	var live0 appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &live0, dep, ac); err != nil {
		t.Fatalf("seed applyIfChanged: %v", err)
	}
	if wc.applies != 1 {
		t.Fatalf("seed issued %d applies, want 1 (create)", wc.applies)
	}
	// The created reference is required (optional unset). live0 is not populated on
	// the create path (Get returned NotFound), so read the live object back.
	var seeded appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(dep), &seeded); err != nil {
		t.Fatalf("Get after seed: %v", err)
	}
	if opt, ok := configMapRefOptional(&seeded, "CONFIG_FILE"); !ok || opt != nil {
		t.Fatalf("seed reference optional = %v (ok=%v), want nil (required)", opt, ok)
	}

	// A second field manager adds optional: true to the ConfigMap reference — an
	// extra live key on an atomic field.
	var live appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(dep), &live); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !setConfigMapRefOptional(&live, "CONFIG_FILE", true) {
		t.Fatalf("could not locate the ConfigMap env reference to drift")
	}
	if err := cl.Update(ctx, &live, client.FieldOwner("kubectl")); err != nil {
		t.Fatalf("Update (add optional): %v", err)
	}

	// The drift event itself: the marker is still fresh, but the atomic key
	// reference comparison demands exact equality, so the subset blind spot does
	// NOT apply. applyIfChanged must issue exactly one corrective apply NOW.
	ac2, err := toApplyConfiguration(build())
	if err != nil {
		t.Fatalf("toApplyConfiguration #2: %v", err)
	}
	var probeDrift appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &probeDrift, dep, ac2); err != nil {
		t.Fatalf("applyIfChanged (drift event): %v", err)
	}
	if wc.applies != 2 {
		t.Errorf("drift-event reconcile issued %d total applies; want 2 (seed + exactly 1 corrective, caught immediately)", wc.applies)
	}

	// Read the live object back: the corrective apply must have RESTORED the
	// required reference (dropped the added optional: true), not just refreshed
	// the timestamp. A refreshed timestamp alone would not fix pod-startup
	// semantics.
	var restored appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(dep), &restored); err != nil {
		t.Fatalf("Get after corrective apply: %v", err)
	}
	opt, ok := configMapRefOptional(&restored, "CONFIG_FILE")
	if !ok {
		t.Fatalf("CONFIG_FILE reference missing after corrective apply")
	}
	if opt != nil {
		t.Errorf("reference still optional=%v after corrective apply; want nil (required restored)", *opt)
	}

	// The next reconcile skips: the marker is fresh and the reference is restored,
	// so the atomic comparison passes and no further apply is issued.
	ac3, err := toApplyConfiguration(build())
	if err != nil {
		t.Fatalf("toApplyConfiguration #3: %v", err)
	}
	var probeAfter appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &probeAfter, dep, ac3); err != nil {
		t.Fatalf("applyIfChanged (after): %v", err)
	}
	if wc.applies != 2 {
		t.Errorf("post-correction reconcile issued %d apply(s); want 0 (skip, reference restored + marker fresh)", wc.applies-2)
	}
}

// resourceFieldEnvConfig returns an EffectiveConfig whose container carries one
// EnvVar sourced from a Downward API resource field reference — limits.memory
// with an explicit 1Mi divisor and containerName unset, so the reference
// implicitly selects the container running the variable. It models a
// preset-supplied reference the builder merges into the Deployment.
func resourceFieldEnvConfig() vllm.EffectiveConfig {
	e := testEffectiveConfig()
	e.Env = []corev1.EnvVar{{
		Name: "MEM_LIMIT",
		ValueFrom: &corev1.EnvVarSource{
			ResourceFieldRef: &corev1.ResourceFieldSelector{
				Resource: "limits.memory",
				Divisor:  resource.MustParse("1Mi"),
			},
		},
	}}
	return e
}

// unsetDivisorResourceFieldEnvConfig is resourceFieldEnvConfig with the divisor
// left unset: the render serializes it as the zero quantity "0", which the
// control plane treats as the default "1".
func unsetDivisorResourceFieldEnvConfig() vllm.EffectiveConfig {
	e := testEffectiveConfig()
	e.Env = []corev1.EnvVar{{
		Name: "MEM_LIMIT",
		ValueFrom: &corev1.EnvVarSource{
			ResourceFieldRef: &corev1.ResourceFieldSelector{
				Resource: "limits.memory",
			},
		},
	}}
	return e
}

// setResourceFieldRefContainerName sets ContainerName on the named env var's
// ResourceFieldRef, reporting whether the var was found.
func setResourceFieldRefContainerName(dep *appsv1.Deployment, envName, containerName string) bool {
	for i := range dep.Spec.Template.Spec.Containers {
		c := &dep.Spec.Template.Spec.Containers[i]
		for j := range c.Env {
			if c.Env[j].Name == envName && c.Env[j].ValueFrom != nil && c.Env[j].ValueFrom.ResourceFieldRef != nil {
				c.Env[j].ValueFrom.ResourceFieldRef.ContainerName = containerName
				return true
			}
		}
	}
	return false
}

// setResourceFieldRefDivisor sets Divisor on the named env var's
// ResourceFieldRef, reporting whether the var was found.
func setResourceFieldRefDivisor(dep *appsv1.Deployment, envName string, divisor resource.Quantity) bool {
	for i := range dep.Spec.Template.Spec.Containers {
		c := &dep.Spec.Template.Spec.Containers[i]
		for j := range c.Env {
			if c.Env[j].Name == envName && c.Env[j].ValueFrom != nil && c.Env[j].ValueFrom.ResourceFieldRef != nil {
				c.Env[j].ValueFrom.ResourceFieldRef.Divisor = divisor
				return true
			}
		}
	}
	return false
}

// resourceFieldRef reads back the named env var's ResourceFieldRef. It fails
// the test's assumptions by returning ok=false when the var or reference is
// absent.
func resourceFieldRef(dep *appsv1.Deployment, envName string) (*corev1.ResourceFieldSelector, bool) {
	for i := range dep.Spec.Template.Spec.Containers {
		c := &dep.Spec.Template.Spec.Containers[i]
		for j := range c.Env {
			if c.Env[j].Name == envName && c.Env[j].ValueFrom != nil && c.Env[j].ValueFrom.ResourceFieldRef != nil {
				return c.Env[j].ValueFrom.ResourceFieldRef, true
			}
		}
	}
	return nil, false
}

// TestApplyIfChanged_ResourceFieldRefDriftCorrected is the round-e regression
// for the Downward API resource reference drift (review vllmop-189-nle P2). A
// preset renders a resourceFieldRef selecting limits.memory with an explicit
// 1Mi divisor and no containerName, implicitly selecting the current container.
// ResourceFieldSelector is atomic in the schema, so the selector is compared as
// a whole value: a second manager adding ONLY containerName — pointing at a
// container that is not in the pod, or at a sidecar whose resources would be
// read instead — is caught on the drift event itself, not deferred to the
// resync period. The builder uses the Recreate strategy, so an unrepaired bad
// name can stop the replacement pod from starting while the existing serving
// pod is already down. The corrective forced SSA apply restores the whole
// selector (containerName unset again), and the next reconcile skips.
func TestApplyIfChanged_ResourceFieldRefDriftCorrected(t *testing.T) {
	scheme := fullScheme(t)
	ctx := context.Background()
	build := func() *appsv1.Deployment {
		return buildDeploymentWith(resourceFieldEnvConfig(), "vi", "ns", 1)
	}

	var wc writeCounter
	cl := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(wc.funcs()).Build()

	// Seed: creates the Deployment and stamps hash + fresh marker. The
	// reference carries no containerName (the current container).
	dep := build()
	ac, err := toApplyConfiguration(dep)
	if err != nil {
		t.Fatalf("toApplyConfiguration (seed): %v", err)
	}
	var live0 appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &live0, dep, ac); err != nil {
		t.Fatalf("seed applyIfChanged: %v", err)
	}
	if wc.applies != 1 {
		t.Fatalf("seed issued %d applies, want 1 (create)", wc.applies)
	}
	// live0 is not populated on the create path (Get returned NotFound), so
	// read the seeded object back.
	var seeded appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(dep), &seeded); err != nil {
		t.Fatalf("Get after seed: %v", err)
	}
	ref, ok := resourceFieldRef(&seeded, "MEM_LIMIT")
	if !ok {
		t.Fatalf("MEM_LIMIT resourceFieldRef missing after seed")
	}
	if ref.ContainerName != "" {
		t.Fatalf("seed reference containerName = %q, want empty (current container)", ref.ContainerName)
	}

	// A second field manager adds only containerName to the desired reference:
	// an EXTRA live key inside an atomic field that the one-way subset
	// comparison cannot see, since it walks only the keys the render asserts.
	var live appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(dep), &live); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !setResourceFieldRefContainerName(&live, "MEM_LIMIT", "not-in-this-pod") {
		t.Fatalf("could not locate the resourceFieldRef to drift")
	}
	if err := cl.Update(ctx, &live, client.FieldOwner("kubectl")); err != nil {
		t.Fatalf("Update (add containerName): %v", err)
	}

	// The drift event itself: the marker is still fresh, but the atomic
	// selector comparison demands the whole value to match (default semantics
	// applied), so the subset blind spot does NOT apply. applyIfChanged must
	// issue exactly one corrective apply NOW.
	ac2, err := toApplyConfiguration(build())
	if err != nil {
		t.Fatalf("toApplyConfiguration #2: %v", err)
	}
	var probeDrift appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &probeDrift, dep, ac2); err != nil {
		t.Fatalf("applyIfChanged (drift event): %v", err)
	}
	if wc.applies != 2 {
		t.Errorf("drift-event reconcile issued %d total applies; want 2 (seed + exactly 1 corrective, caught immediately)", wc.applies)
	}

	// Read the live object back: the corrective apply must have RESTORED the
	// whole selector — containerName unset again — not just refreshed the
	// timestamp. A refreshed timestamp alone would not fix pod-startup
	// semantics: under the Recreate strategy the replacement pod would still
	// fail to resolve the added name.
	var restored appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(dep), &restored); err != nil {
		t.Fatalf("Get after corrective apply: %v", err)
	}
	ref, ok = resourceFieldRef(&restored, "MEM_LIMIT")
	if !ok {
		t.Fatalf("MEM_LIMIT resourceFieldRef missing after corrective apply")
	}
	if ref.ContainerName != "" {
		t.Errorf("reference still containerName=%q after corrective apply; want empty (whole selector restored)", ref.ContainerName)
	}
	if ref.Resource != "limits.memory" {
		t.Errorf("reference resource = %q after corrective apply; want limits.memory", ref.Resource)
	}
	if ref.Divisor.Cmp(resource.MustParse("1Mi")) != 0 {
		t.Errorf("reference divisor = %q after corrective apply; want 1Mi", ref.Divisor.String())
	}

	// The next reconcile skips: the marker is fresh and the selector is
	// restored, so the atomic comparison passes and no further apply is issued.
	ac3, err := toApplyConfiguration(build())
	if err != nil {
		t.Fatalf("toApplyConfiguration #3: %v", err)
	}
	var probeAfter appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &probeAfter, dep, ac3); err != nil {
		t.Fatalf("applyIfChanged (after): %v", err)
	}
	if wc.applies != 2 {
		t.Errorf("post-correction reconcile issued %d apply(s); want 0 (skip, selector restored + marker fresh)", wc.applies-2)
	}
}

// TestApplyIfChanged_ResourceFieldRefDefaultDivisorSkips pins the healthy side
// of the same comparison (review vllmop-189-nle P2): a render that leaves the
// divisor unset serializes it as the zero quantity "0", while a live object may
// carry the default "1" — the value the control plane gives an unset divisor
// (the kubelet substitutes exactly that, and validation treats zero as unset).
// "0" and "1" are the same effective divisor, so the defaulted live object must
// SKIP, never re-apply. The fake client applies no API-server defaulting, so
// the live divisor is set to "1" by hand to model the defaulted live object.
func TestApplyIfChanged_ResourceFieldRefDefaultDivisorSkips(t *testing.T) {
	scheme := fullScheme(t)
	ctx := context.Background()
	build := func() *appsv1.Deployment {
		return buildDeploymentWith(unsetDivisorResourceFieldEnvConfig(), "vi", "ns", 1)
	}

	var wc writeCounter
	cl := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(wc.funcs()).Build()

	// Seed: the render's unset divisor serializes as "0"; the seeded live
	// object carries the same "0".
	dep := build()
	ac, err := toApplyConfiguration(dep)
	if err != nil {
		t.Fatalf("toApplyConfiguration (seed): %v", err)
	}
	var live0 appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &live0, dep, ac); err != nil {
		t.Fatalf("seed applyIfChanged: %v", err)
	}
	if wc.applies != 1 {
		t.Fatalf("seed issued %d applies, want 1 (create)", wc.applies)
	}
	var seeded appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(dep), &seeded); err != nil {
		t.Fatalf("Get after seed: %v", err)
	}
	ref, ok := resourceFieldRef(&seeded, "MEM_LIMIT")
	if !ok {
		t.Fatalf("MEM_LIMIT resourceFieldRef missing after seed")
	}
	if ref.Divisor.Cmp(resource.MustParse("0")) != 0 {
		t.Fatalf("seed reference divisor = %q, want 0 (the render's serialization of an unset divisor)", ref.Divisor.String())
	}

	// Sanity: the skip already holds with the render's own serialization on
	// both sides ("0" vs "0") — an unset divisor must never be drift against
	// itself.
	acSame, err := toApplyConfiguration(build())
	if err != nil {
		t.Fatalf("toApplyConfiguration (same): %v", err)
	}
	var probeSame appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &probeSame, dep, acSame); err != nil {
		t.Fatalf("applyIfChanged (same divisor): %v", err)
	}
	if wc.applies != 1 {
		t.Errorf("same-divisor reconcile issued %d apply(s); want 0 (skip)", wc.applies-1)
	}

	// Model the defaulted live object: the divisor the control plane gives an
	// unset divisor is "1". (The fake client does not default, so set it by
	// hand the way an API-server-defaulted object would carry it.)
	var live appsv1.Deployment
	if err := cl.Get(ctx, client.ObjectKeyFromObject(dep), &live); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !setResourceFieldRefDivisor(&live, "MEM_LIMIT", resource.MustParse("1")) {
		t.Fatalf("could not locate the resourceFieldRef to default")
	}
	if err := cl.Update(ctx, &live, client.FieldOwner("kubectl")); err != nil {
		t.Fatalf("Update (default divisor): %v", err)
	}

	// The defaulted live object must skip: "0" (unset) and "1" (the default)
	// are the same effective divisor — Kubernetes default semantics, not drift.
	// Without the default-normalizing comparison this mismatches and re-applies
	// forever (the very churn the skip gate exists to cut).
	acDefaulted, err := toApplyConfiguration(build())
	if err != nil {
		t.Fatalf("toApplyConfiguration (defaulted): %v", err)
	}
	var probeDefaulted appsv1.Deployment
	if _, err := applyIfChanged(ctx, cl, &probeDefaulted, dep, acDefaulted); err != nil {
		t.Fatalf("applyIfChanged (defaulted divisor): %v", err)
	}
	if wc.applies != 1 {
		t.Errorf("defaulted-divisor reconcile issued %d apply(s); want 0 (unset divisor \"0\" equals the default \"1\")", wc.applies-1)
	}
}

// noApplyInterceptor no-ops SSA Apply so a pre-seeded Deployment/Service stub
// (carrying the status the Ready path reads) survives the reconcile unchanged.
// The Ready-state test only cares about the controller's returned RequeueAfter,
// not about the apply mutating the object.
var noApplyInterceptor = interceptor.Funcs{
	Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
		return nil
	},
}

// TestReconcile_ReadyStateSetsResyncRequeue is the round-c regression for the
// "Ready workload has no scheduled requeue" finding (review vllmop-189-nlc P2).
// Before the fix a Ready VLLMInstance returned an empty ctrl.Result, so the
// resync safety net only fired when some unrelated event woke the controller and
// drift could survive past the period. Now every successful reconcile — Ready or
// not — schedules a requeue at the earliest child resync deadline, so the net
// fires on its own within the period.
func TestReconcile_ReadyStateSetsResyncRequeue(t *testing.T) {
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
			Replicas:  ptr(int32(1)),
		},
	}
	// Pre-seed a Deployment stub that already reports Ready, plus the Service, so
	// Reconcile reaches the Ready exit. Apply is no-op'd (noApplyInterceptor), so
	// the stub and its status survive the reconcile untouched.
	depStub := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: inst.Name, Namespace: inst.Namespace, Generation: 1},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 1,
			ReadyReplicas:      1,
			Conditions: []appsv1.DeploymentCondition{{
				Type:   appsv1.DeploymentAvailable,
				Status: corev1.ConditionTrue,
			}},
		},
	}
	svcStub := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-" + inst.Name, Namespace: inst.Namespace},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&vllmv1alpha1.VLLMInstance{}).
		WithObjects(preset, pvc, inst, depStub, svcStub).
		WithInterceptorFuncs(noApplyInterceptor).
		Build()

	r := &VLLMInstanceReconciler{Client: cl, Scheme: scheme}
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(inst)})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// The regression: a Ready workload must now requeue on its own, at the resync
	// deadline (capped at the period), instead of returning an empty result.
	if res.RequeueAfter == 0 {
		t.Errorf("Ready reconcile returned RequeueAfter=0; want a non-zero resync requeue")
	}
	if res.RequeueAfter > applyResyncPeriod {
		t.Errorf("Ready reconcile RequeueAfter=%v exceeds the resync period %v (future marker must not push it out)", res.RequeueAfter, applyResyncPeriod)
	}
	if res.RequeueAfter <= applyResyncPeriod/2 {
		t.Errorf("Ready reconcile RequeueAfter=%v is far below the resync period %v; want the next resync deadline", res.RequeueAfter, applyResyncPeriod)
	}

	// Sanity: the instance really is Ready (the test exercised the Ready exit).
	var got vllmv1alpha1.VLLMInstance
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(inst), &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, vllmv1alpha1.ConditionReady)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("expected Ready=True to exercise the Ready exit; got %+v", cond)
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
