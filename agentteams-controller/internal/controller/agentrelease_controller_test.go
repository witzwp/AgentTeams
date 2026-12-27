package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type arRig struct {
	t      *testing.T
	client client.Client
	r      *AgentReleaseReconciler
}

func newArRig(t *testing.T, objs ...client.Object) *arRig {
	t.Helper()
	scheme := newMaScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1beta1.AgentRelease{}).
		Build()
	return &arRig{t: t, client: c, r: &AgentReleaseReconciler{Client: c}}
}

func (rig *arRig) reconcile(name string) (reconcile.Result, error) {
	rig.t.Helper()
	return rig.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: name}})
}

func (rig *arRig) get(name string) *v1beta1.AgentRelease {
	rig.t.Helper()
	var rel v1beta1.AgentRelease
	if err := rig.client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &rel); err != nil {
		rig.t.Fatalf("get release %s: %v", name, err)
	}
	return &rel
}

func newWorkerForRelease(name string) *v1beta1.Worker {
	return &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{Model: "qwen3-max", WorkerName: name},
	}
}

func newRelease(name, workerRef, version string) *v1beta1.AgentRelease {
	return &v1beta1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1beta1.AgentReleaseSpec{
			WorkerRef: workerRef,
			Version:   version,
		},
	}
}

func workerSpecDigest(t *testing.T, spec v1beta1.WorkerSpec) string {
	t.Helper()
	buf, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal spec: %v", err)
	}
	sum := sha256.Sum256(buf)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestAgentRelease_SnapshotDigestOnFirstReconcile(t *testing.T) {
	worker := newWorkerForRelease("worker-a")
	rel := newRelease("worker-a-v1", "worker-a", "1.0.0")
	rig := newArRig(t, worker, rel)

	if _, err := rig.reconcile("worker-a-v1"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := rig.get("worker-a-v1")
	want := workerSpecDigest(t, worker.Spec)
	if got.Status.SnapshotDigest != want {
		t.Errorf("snapshotDigest = %q, want %q", got.Status.SnapshotDigest, want)
	}
	if got.Status.Phase != v1beta1.AgentReleasePhasePending {
		t.Errorf("phase = %q, want Pending (no endpoint references it)", got.Status.Phase)
	}
	if got.Status.DeployedAt != nil {
		t.Error("DeployedAt set before any deployment")
	}

	// The digest is write-once: mutating the worker afterwards must not
	// change it.
	worker.Spec.Model = "changed-model"
	if err := rig.client.Update(context.Background(), worker); err != nil {
		t.Fatalf("update worker: %v", err)
	}
	if _, err := rig.reconcile("worker-a-v1"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := rig.get("worker-a-v1"); got.Status.SnapshotDigest != want {
		t.Errorf("snapshotDigest changed after re-reconcile: %q", got.Status.SnapshotDigest)
	}
}

func TestAgentRelease_DeployedWhenEndpointReferencesIt(t *testing.T) {
	worker := newWorkerForRelease("worker-a")
	rel := newRelease("worker-a-v1", "worker-a", "1.0.0")
	ep := &v1beta1.AgentEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-a-prod", Namespace: "default"},
		Spec:       v1beta1.AgentEndpointSpec{ReleaseRef: "worker-a-v1"},
	}
	rig := newArRig(t, worker, rel, ep)

	if _, err := rig.reconcile("worker-a-v1"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := rig.get("worker-a-v1")
	if got.Status.Phase != v1beta1.AgentReleasePhaseDeployed {
		t.Errorf("phase = %q, want Deployed", got.Status.Phase)
	}
	if got.Status.DeployedAt == nil {
		t.Fatal("DeployedAt not set on first Deployed")
	}
	first := got.Status.DeployedAt.Time

	// deployedAt survives later reconciles (rollback does not rewrite it).
	if _, err := rig.reconcile("worker-a-v1"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := rig.get("worker-a-v1"); !got.Status.DeployedAt.Time.Equal(first) {
		t.Error("DeployedAt changed on second reconcile")
	}
}

func TestAgentRelease_SupersedesOlderReleaseOfSameSource(t *testing.T) {
	worker := newWorkerForRelease("worker-a")
	v1 := newRelease("worker-a-v1", "worker-a", "1.0.0")
	v2 := newRelease("worker-a-v2", "worker-a", "2.0.0")
	ep := &v1beta1.AgentEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-a-prod", Namespace: "default"},
		Spec:       v1beta1.AgentEndpointSpec{ReleaseRef: "worker-a-v1"},
	}
	rig := newArRig(t, worker, v1, v2, ep)

	// v1 becomes the active release.
	if _, err := rig.reconcile("worker-a-v1"); err != nil {
		t.Fatalf("reconcile v1: %v", err)
	}
	if got := rig.get("worker-a-v1"); got.Status.Phase != v1beta1.AgentReleasePhaseDeployed {
		t.Fatalf("v1 phase = %q, want Deployed", got.Status.Phase)
	}

	// Endpoint switches to v2; reconcile the new release.
	ep.Spec.ReleaseRef = "worker-a-v2"
	if err := rig.client.Update(context.Background(), ep); err != nil {
		t.Fatalf("update endpoint: %v", err)
	}
	if _, err := rig.reconcile("worker-a-v2"); err != nil {
		t.Fatalf("reconcile v2: %v", err)
	}
	if got := rig.get("worker-a-v2"); got.Status.Phase != v1beta1.AgentReleasePhaseDeployed {
		t.Errorf("v2 phase = %q, want Deployed", got.Status.Phase)
	}

	// The losing release is superseded — either by the v2 reconcile's
	// supersede pass or on its own next reconcile (both paths converge).
	if got := rig.get("worker-a-v1"); got.Status.Phase != v1beta1.AgentReleasePhaseSuperseded {
		if _, err := rig.reconcile("worker-a-v1"); err != nil {
			t.Fatalf("reconcile v1 after switch: %v", err)
		}
		if got := rig.get("worker-a-v1"); got.Status.Phase != v1beta1.AgentReleasePhaseSuperseded {
			t.Errorf("v1 phase = %q, want Superseded", got.Status.Phase)
		}
	}
}

func TestAgentRelease_BothSourceRefsFails(t *testing.T) {
	worker := newWorkerForRelease("worker-a")
	rel := newRelease("bad", "worker-a", "1.0.0")
	rel.Spec.ManagedAgentRef = "crm"
	rig := newArRig(t, worker, rel)

	if _, err := rig.reconcile("bad"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := rig.get("bad")
	if got.Status.Phase != v1beta1.AgentReleasePhaseFailed {
		t.Errorf("phase = %q, want Failed", got.Status.Phase)
	}
	cond := findEntCondition(got.Status.Conditions, "Valid")
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "InvalidSource" {
		t.Errorf("Valid condition = %+v", cond)
	}
	if got.Status.SnapshotDigest != "" {
		t.Error("failed release must not snapshot a digest")
	}
}

func TestAgentRelease_UnresolvableSourceFails(t *testing.T) {
	rel := newRelease("orphan", "ghost-worker", "1.0.0")
	rig := newArRig(t, rel)

	if _, err := rig.reconcile("orphan"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := rig.get("orphan")
	if got.Status.Phase != v1beta1.AgentReleasePhaseFailed {
		t.Errorf("phase = %q, want Failed", got.Status.Phase)
	}
}

func TestAgentRelease_EndpointWatchMapsToReleases(t *testing.T) {
	ep := &v1beta1.AgentEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "default"},
		Spec: v1beta1.AgentEndpointSpec{
			ReleaseRef: "v1",
			Canary:     &v1beta1.AgentEndpointCanary{ReleaseRef: "v2", Weight: 10},
		},
	}
	requests := agentReleaseEndpointRequests(context.Background(), ep)
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2 (active + canary)", len(requests))
	}
	names := map[string]bool{}
	for _, r := range requests {
		names[r.Name] = true
	}
	if !names["v1"] || !names["v2"] {
		t.Errorf("mapped requests = %v", names)
	}
}
