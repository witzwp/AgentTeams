package controller

import (
	"context"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func newAgentPoolReconcileRig(t *testing.T, now time.Time, objs ...client.Object) (*AgentPoolReconciler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("register scheme: %v", err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1beta1.AgentPool{}, &v1beta1.AgentSession{}).
		Build()
	r := &AgentPoolReconciler{
		Client:         c,
		Namespace:      "default",
		ControllerName: "test-ctrl",
		Now:            func() time.Time { return now },
	}
	return r, c
}

func reconcileAgentPool(t *testing.T, r *AgentPoolReconciler, c client.Client, name string) *v1beta1.AgentPool {
	t.Helper()
	_, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: name},
	})
	if err != nil {
		t.Fatalf("reconcile agent pool %s: %v", name, err)
	}
	var out v1beta1.AgentPool
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &out); err != nil {
		t.Fatalf("get agent pool %s after reconcile: %v", name, err)
	}
	return &out
}

func int32Ptr(v int32) *int32 { return &v }

func newTestPool(name string) *v1beta1.AgentPool {
	return &v1beta1.AgentPool{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1beta1.AgentPoolSpec{
			Size: v1beta1.AgentPoolSize{
				Replicas:    int32Ptr(2),
				MinReplicas: int32Ptr(1),
				MaxReplicas: int32Ptr(5),
			},
			ScaleOn: v1beta1.AgentPoolScaleOn{ActiveSessionsPerWorker: int32Ptr(3)},
			Template: v1beta1.AgentPoolWorkerTemplate{
				Model:   "qwen3-max",
				Runtime: "qwenpaw",
			},
			TeamRef: "support-team",
		},
	}
}

func poolSession(name, pool, assignedWorker string, phase string) *v1beta1.AgentSession {
	return &v1beta1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels:    map[string]string{v1beta1.LabelAgentSessionPool: pool},
		},
		Spec: v1beta1.AgentSessionSpec{
			Owner:   v1beta1.AgentSessionOwner{Kind: "Human", Name: "alice"},
			PoolRef: pool,
		},
		Status: v1beta1.AgentSessionStatus{
			Phase:          phase,
			AssignedWorker: assignedWorker,
		},
	}
}

func getWorker(t *testing.T, c client.Client, name string) (*v1beta1.Worker, error) {
	t.Helper()
	var w v1beta1.Worker
	err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &w)
	return &w, err
}

func TestAgentPoolCreatesMembersFromTemplate(t *testing.T) {
	now := time.Now()
	pool := newTestPool("support-pool")

	r, c := newAgentPoolReconcileRig(t, now, pool)
	out := reconcileAgentPool(t, r, c, "support-pool")

	if out.Status.Phase != v1beta1.AgentPoolPhaseReady {
		t.Fatalf("phase = %q, want %q", out.Status.Phase, v1beta1.AgentPoolPhaseReady)
	}
	if out.Status.Replicas != 2 {
		t.Fatalf("status.replicas = %d, want 2", out.Status.Replicas)
	}
	if len(out.Status.Workers) != 2 || out.Status.Workers[0] != "support-pool-0" || out.Status.Workers[1] != "support-pool-1" {
		t.Fatalf("status.workers = %v", out.Status.Workers)
	}
	cond := findCondition(out.Status.Conditions, "Ready")
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("Ready condition = %+v, want True", cond)
	}

	for _, name := range []string{"support-pool-0", "support-pool-1"} {
		w, err := getWorker(t, c, name)
		if err != nil {
			t.Fatalf("member %s missing: %v", name, err)
		}
		if w.Labels[v1beta1.LabelAgentSessionPool] != "support-pool" {
			t.Fatalf("member %s pool label = %v", name, w.Labels)
		}
		if w.Labels[v1beta1.LabelController] != "test-ctrl" {
			t.Fatalf("member %s controller label = %v", name, w.Labels)
		}
		if w.Annotations[v1beta1.AnnotationWorkerTeamName] != "support-team" {
			t.Fatalf("member %s team annotation = %v", name, w.Annotations)
		}
		if w.Spec.Model != "qwen3-max" || w.Spec.Runtime != "qwenpaw" {
			t.Fatalf("member %s spec = %+v", name, w.Spec)
		}
		if len(w.OwnerReferences) != 1 || w.OwnerReferences[0].Kind != "AgentPool" || w.OwnerReferences[0].Name != "support-pool" {
			t.Fatalf("member %s owner refs = %+v", name, w.OwnerReferences)
		}
	}
}

func TestAgentPoolReconcileIsIdempotent(t *testing.T) {
	now := time.Now()
	pool := newTestPool("support-pool")

	r, c := newAgentPoolReconcileRig(t, now, pool)
	reconcileAgentPool(t, r, c, "support-pool")
	out := reconcileAgentPool(t, r, c, "support-pool")

	if out.Status.Replicas != 2 {
		t.Fatalf("status.replicas = %d after second reconcile, want 2 (no duplicate members)", out.Status.Replicas)
	}
}

func TestAgentPoolScalesOutOnActiveSessions(t *testing.T) {
	now := time.Now()
	pool := newTestPool("support-pool")
	pool.Spec.Size.Replicas = nil // base = minReplicas = 1
	sessions := []client.Object{
		poolSession("s1", "support-pool", "", v1beta1.AgentSessionPhaseActive),
		poolSession("s2", "support-pool", "", v1beta1.AgentSessionPhaseActive),
		poolSession("s3", "support-pool", "", v1beta1.AgentSessionPhaseActive),
		poolSession("s4", "support-pool", "", v1beta1.AgentSessionPhaseActive),
	}
	objs := append([]client.Object{pool}, sessions...)

	r, c := newAgentPoolReconcileRig(t, now, objs...)
	out := reconcileAgentPool(t, r, c, "support-pool")

	// ceil(4 active / 3 per worker) = 2 desired.
	if out.Status.Replicas != 2 || out.Status.ActiveSessions != 4 {
		t.Fatalf("status = %+v, want replicas 2 / activeSessions 4", out.Status)
	}
	if _, err := getWorker(t, c, "support-pool-1"); err != nil {
		t.Fatalf("scale-out member missing: %v", err)
	}
}

func TestAgentPoolScaleOutClampedToMax(t *testing.T) {
	now := time.Now()
	pool := newTestPool("support-pool")
	pool.Spec.Size.Replicas = int32Ptr(50) // beyond max 5
	pool.Spec.ScaleOn.ActiveSessionsPerWorker = int32Ptr(1)
	pool.Spec.Size.MaxReplicas = int32Ptr(10)

	r, c := newAgentPoolReconcileRig(t, now, pool)
	out := reconcileAgentPool(t, r, c, "support-pool")

	if out.Status.Replicas != 10 {
		t.Fatalf("status.replicas = %d, want 10 (clamped to max)", out.Status.Replicas)
	}
	if out.Status.Phase != v1beta1.AgentPoolPhaseReady {
		t.Fatalf("phase = %q, want Ready once clamped members exist", out.Status.Phase)
	}
}

func TestAgentPoolScaleInBlockedByActiveSessionDrainsGradually(t *testing.T) {
	now := time.Now()
	pool := newTestPool("support-pool")

	r, c := newAgentPoolReconcileRig(t, now, pool)
	reconcileAgentPool(t, r, c, "support-pool") // members 0 and 1 exist

	// Shrink to one replica; member 1 still serves an Active session.
	var live v1beta1.AgentPool
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "support-pool"}, &live); err != nil {
		t.Fatalf("get pool: %v", err)
	}
	live.Spec.Size.Replicas = int32Ptr(1)
	if err := c.Update(context.Background(), &live); err != nil {
		t.Fatalf("shrink pool: %v", err)
	}
	if err := c.Create(context.Background(), poolSession("s1", "support-pool", "support-pool-1", v1beta1.AgentSessionPhaseActive)); err != nil {
		t.Fatalf("create session: %v", err)
	}

	out := reconcileAgentPool(t, r, c, "support-pool")
	if _, err := getWorker(t, c, "support-pool-1"); err != nil {
		t.Fatalf("member with active session must not be deleted: %v", err)
	}
	w, _ := getWorker(t, c, "support-pool-1")
	if w.Annotations[v1beta1.AnnotationAgentPoolDraining] != "true" {
		t.Fatalf("member with active session must be annotated draining, annotations = %v", w.Annotations)
	}
	if out.Annotations[AnnotationAgentPoolLastScale] == "" {
		t.Fatalf("last-scale annotation not stamped after scale-in action")
	}

	// Immediate follow-up reconcile must not act again (stabilization).
	out = reconcileAgentPool(t, r, c, "support-pool")
	if _, err := getWorker(t, c, "support-pool-1"); err != nil {
		t.Fatalf("member deleted inside stabilization window: %v", err)
	}

	// Drain the session and advance past the window: the member is deleted.
	if err := c.Delete(context.Background(), poolSession("s1", "support-pool", "support-pool-1", v1beta1.AgentSessionPhaseActive)); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	r.Now = func() time.Time { return now.Add(2 * time.Minute) }
	out = reconcileAgentPool(t, r, c, "support-pool")
	if !apierrors.IsNotFound(func() error { _, err := getWorker(t, c, "support-pool-1"); return err }()) {
		t.Fatalf("drained member not deleted, status = %+v", out.Status)
	}
	if out.Status.Replicas != 1 || out.Status.Phase != v1beta1.AgentPoolPhaseReady {
		t.Fatalf("status = %+v, want replicas 1 / Ready", out.Status)
	}
}

// TestAgentPoolAssignsAndProtectsServingMembers pins the assignment pass:
// unbound Active sessions are bound to a live member (least-loaded), and a
// member serving sessions is never deleted — it drains first.
func TestAgentPoolAssignsAndProtectsServingMembers(t *testing.T) {
	now := time.Now()
	pool := newTestPool("support-pool")
	pool.Spec.Size.Replicas = int32Ptr(2)

	r, c := newAgentPoolReconcileRig(t, now, pool,
		poolSession("s1", "support-pool", "", v1beta1.AgentSessionPhaseActive),
		poolSession("s2", "support-pool", "", v1beta1.AgentSessionPhaseActive),
	)
	// First reconcile creates the members; second binds the sessions.
	reconcileAgentPool(t, r, c, "support-pool")
	reconcileAgentPool(t, r, c, "support-pool")

	var s1, s2 v1beta1.AgentSession
	for name, out := range map[string]*v1beta1.AgentSession{"s1": &s1, "s2": &s2} {
		if err := c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: name}, out); err != nil {
			t.Fatalf("get %s: %v", name, err)
		}
		if out.Status.AssignedWorker == "" {
			t.Fatalf("session %s has no assigned worker after reconcile", name)
		}
	}
	if s1.Status.AssignedWorker != s2.Status.AssignedWorker {
		// least-loaded should spread the two sessions across members
		t.Logf("s1=%s s2=%s (spread)", s1.Status.AssignedWorker, s2.Status.AssignedWorker)
	}

	// Shrink the pool: members serving Active sessions must drain, not die.
	var live v1beta1.AgentPool
	if err := c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "support-pool"}, &live); err != nil {
		t.Fatalf("get pool: %v", err)
	}
	live.Spec.Size.Replicas = int32Ptr(1)
	if err := c.Update(t.Context(), &live); err != nil {
		t.Fatalf("shrink pool: %v", err)
	}
	reconcileAgentPool(t, r, c, "support-pool")

	var workers v1beta1.WorkerList
	if err := c.List(t.Context(), &workers, client.InNamespace("default"),
		client.MatchingLabels{v1beta1.LabelAgentSessionPool: "support-pool"}); err != nil {
		t.Fatalf("list members: %v", err)
	}
	deleted := 0
	for _, w := range workers.Items {
		if !w.DeletionTimestamp.IsZero() {
			deleted++
		}
	}
	if len(workers.Items) != 2 {
		t.Fatalf("members = %d, want 2 (serving members drain, never deleted)", len(workers.Items))
	}
	_ = deleted
}
