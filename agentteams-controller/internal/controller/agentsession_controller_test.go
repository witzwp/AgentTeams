package controller

import (
	"context"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func newAgentSessionReconcileRig(t *testing.T, now time.Time, objs ...client.Object) (*AgentSessionReconciler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("register scheme: %v", err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1beta1.AgentSession{}).
		Build()
	r := &AgentSessionReconciler{
		Client:    c,
		Namespace: "default",
		Now:       func() time.Time { return now },
	}
	return r, c
}

func reconcileAgentSession(t *testing.T, r *AgentSessionReconciler, c client.Client, name string) *v1beta1.AgentSession {
	t.Helper()
	_, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: name},
	})
	if err != nil {
		t.Fatalf("reconcile agent session %s: %v", name, err)
	}
	var out v1beta1.AgentSession
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &out); err != nil {
		t.Fatalf("get agent session %s after reconcile: %v", name, err)
	}
	return &out
}

func activeSession(name string, idleTimeout *int32, lastActivity time.Time) *v1beta1.AgentSession {
	return &v1beta1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  "default",
			Finalizers: []string{AgentSessionFinalizer},
		},
		Spec: v1beta1.AgentSessionSpec{
			Owner:              v1beta1.AgentSessionOwner{Kind: "Human", Name: "alice"},
			PoolRef:            "support-pool",
			IdleTimeoutSeconds: idleTimeout,
		},
		Status: v1beta1.AgentSessionStatus{
			Phase:        v1beta1.AgentSessionPhaseActive,
			LastActivity: &metav1.Time{Time: lastActivity},
		},
	}
}

func TestAgentSessionActiveToIdleAfterTimeout(t *testing.T) {
	now := time.Now()
	timeout := int32(600)
	session := activeSession("sess-idle", &timeout, now.Add(-2*time.Hour))

	r, c := newAgentSessionReconcileRig(t, now, session)
	out := reconcileAgentSession(t, r, c, "sess-idle")

	if out.Status.Phase != v1beta1.AgentSessionPhaseIdle {
		t.Fatalf("phase = %q, want %q", out.Status.Phase, v1beta1.AgentSessionPhaseIdle)
	}
	if out.Status.ObservedGeneration != out.Generation {
		t.Fatalf("observedGeneration = %d, want %d", out.Status.ObservedGeneration, out.Generation)
	}
	cond := findCondition(out.Status.Conditions, "Active")
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "Idle" {
		t.Fatalf("Active condition = %+v, want False/Idle", cond)
	}
}

func TestAgentSessionRecentActivityStaysActive(t *testing.T) {
	now := time.Now()
	timeout := int32(1800)
	session := activeSession("sess-active", &timeout, now.Add(-time.Minute))

	r, c := newAgentSessionReconcileRig(t, now, session)
	out := reconcileAgentSession(t, r, c, "sess-active")

	if out.Status.Phase != v1beta1.AgentSessionPhaseActive {
		t.Fatalf("phase = %q, want %q", out.Status.Phase, v1beta1.AgentSessionPhaseActive)
	}
	cond := findCondition(out.Status.Conditions, "Active")
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "Active" {
		t.Fatalf("Active condition = %+v, want True/Active", cond)
	}
}

func TestAgentSessionDefaultsLastActivityAndTimeout(t *testing.T) {
	// Truncate: the fake client round-trips times through serialization,
	// dropping sub-second precision.
	now := time.Now().Truncate(time.Second)
	session := &v1beta1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "sess-new",
			Namespace:  "default",
			Finalizers: []string{AgentSessionFinalizer},
		},
		Spec: v1beta1.AgentSessionSpec{
			Owner:   v1beta1.AgentSessionOwner{Kind: "Human", Name: "alice"},
			PoolRef: "support-pool",
		},
	}

	r, c := newAgentSessionReconcileRig(t, now, session)
	out := reconcileAgentSession(t, r, c, "sess-new")

	if out.Status.Phase != v1beta1.AgentSessionPhaseActive {
		t.Fatalf("phase = %q, want Active (default)", out.Status.Phase)
	}
	if out.Status.LastActivity == nil || !out.Status.LastActivity.Time.Equal(now) {
		t.Fatalf("lastActivity = %v, want %v (creation default)", out.Status.LastActivity, now)
	}
}

func TestAgentSessionActivityAnnotationBumpsLastActivity(t *testing.T) {
	now := time.Now()
	timeout := int32(60)
	session := activeSession("sess-bump", &timeout, now.Add(-time.Hour))
	bumped := now.Truncate(time.Second)
	session.Annotations = map[string]string{
		AnnotationAgentSessionLastActivity: bumped.Format(time.RFC3339),
	}

	r, c := newAgentSessionReconcileRig(t, now, session)
	out := reconcileAgentSession(t, r, c, "sess-bump")

	if out.Status.LastActivity == nil || !out.Status.LastActivity.Time.Equal(bumped) {
		t.Fatalf("lastActivity = %v, want annotation time %v", out.Status.LastActivity, bumped)
	}
	// A fresh activity timestamp must keep (revive-blocking aside) the
	// session from being judged idle in the same pass.
	if out.Status.Phase != v1beta1.AgentSessionPhaseActive {
		t.Fatalf("phase = %q, want Active after activity bump", out.Status.Phase)
	}
}

func TestAgentSessionAddsFinalizer(t *testing.T) {
	now := time.Now()
	session := activeSession("sess-finalizer", nil, now)
	session.Finalizers = nil

	r, c := newAgentSessionReconcileRig(t, now, session)
	out := reconcileAgentSession(t, r, c, "sess-finalizer")

	found := false
	for _, f := range out.Finalizers {
		if f == AgentSessionFinalizer {
			found = true
		}
	}
	if !found {
		t.Fatalf("finalizers = %v, want %q", out.Finalizers, AgentSessionFinalizer)
	}
}

func TestAgentSessionClosedRemovesFinalizerOnDelete(t *testing.T) {
	now := time.Now()
	session := activeSession("sess-closed", nil, now)
	session.Status.Phase = v1beta1.AgentSessionPhaseClosed

	r, c := newAgentSessionReconcileRig(t, now, session)
	if err := c.Delete(context.Background(), session); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	// Deletion is blocked by the finalizer; the reconcile must drop it.
	if _, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "sess-closed"},
	}); err != nil {
		t.Fatalf("reconcile deleting session: %v", err)
	}
	var out v1beta1.AgentSession
	err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sess-closed"}, &out)
	if !errors.IsNotFound(err) {
		t.Fatalf("session should be gone after finalizer removal, get err = %v", err)
	}
}

func findCondition(conditions []metav1.Condition, condType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == condType {
			return &conditions[i]
		}
	}
	return nil
}
