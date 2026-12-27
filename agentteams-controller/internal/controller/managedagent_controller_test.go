package controller

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/test/testutil/mocks"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// --- test doubles ---------------------------------------------------------

// maStubGateway implements gateway.Client for the ManagedAgent reconciler:
// only the five resources the reconciler touches are recorded.
type maStubGateway struct {
	deletedServiceSources []string
	gateway.Client
	mu               sync.Mutex
	serviceSources   []maServiceSourceCall
	routes           []maRouteCall
	consumers        []gateway.ConsumerRequest
	deletedRoutes    []string
	deletedConsumers []string
}

type maServiceSourceCall struct {
	Name, Domain, Protocol string
	Port                   int
}

type maRouteCall struct {
	Name, ServiceName, PathPrefix string
	Domains                       []string
	Port                          int
}

func (g *maStubGateway) DeleteServiceSource(_ context.Context, name string) error {
	g.deletedServiceSources = append(g.deletedServiceSources, name)
	return nil
}

func (g *maStubGateway) EnsureServiceSource(_ context.Context, name, domain string, port int, protocol string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.serviceSources = append(g.serviceSources, maServiceSourceCall{Name: name, Domain: domain, Port: port, Protocol: protocol})
	return nil
}

func (g *maStubGateway) EnsureRoute(_ context.Context, name string, domains []string, serviceName string, port int, pathPrefix string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.routes = append(g.routes, maRouteCall{Name: name, Domains: domains, ServiceName: serviceName, Port: port, PathPrefix: pathPrefix})
	return nil
}

func (g *maStubGateway) EnsureConsumer(_ context.Context, req gateway.ConsumerRequest) (*gateway.ConsumerResult, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.consumers = append(g.consumers, req)
	return &gateway.ConsumerResult{Status: "created", APIKey: req.CredentialKey}, nil
}

func (g *maStubGateway) DeleteRoute(_ context.Context, name string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deletedRoutes = append(g.deletedRoutes, name)
	return nil
}

func (g *maStubGateway) DeleteConsumer(_ context.Context, name string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deletedConsumers = append(g.deletedConsumers, name)
	return nil
}

// maMockProvisioner adds WorkerGatewayKey to the shared MockProvisioner so
// the consumer-ensure path can resolve a key.
type maMockProvisioner struct {
	*mocks.MockProvisioner
	key string
}

func (m *maMockProvisioner) WorkerGatewayKey(_ context.Context, name string) (string, error) {
	if m.key != "" {
		return m.key, nil
	}
	return "gw-key-" + name, nil
}

// --- rig ------------------------------------------------------------------

type maRig struct {
	t       *testing.T
	client  client.Client
	prov    *maMockProvisioner
	gw      *maStubGateway
	r       *ManagedAgentReconciler
	probeMu sync.Mutex
	probes  []string
}

func newMaScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := v1beta1.AddToScheme(s); err != nil {
		t.Fatalf("register scheme: %v", err)
	}
	return s
}

func newMaRig(t *testing.T, probeErr error, objs ...client.Object) *maRig {
	t.Helper()
	scheme := newMaScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1beta1.ManagedAgent{}).
		Build()
	rig := &maRig{t: t, client: c, prov: &maMockProvisioner{MockProvisioner: mocks.NewMockProvisioner()}, gw: &maStubGateway{}}
	rig.r = &ManagedAgentReconciler{
		Client:      c,
		Provisioner: rig.prov,
		Gateway:     rig.gw,
		Probe: func(_ context.Context, target string, _ time.Duration) error {
			rig.probeMu.Lock()
			rig.probes = append(rig.probes, target)
			rig.probeMu.Unlock()
			return probeErr
		},
	}
	return rig
}

func (rig *maRig) reconcile(name string) (reconcile.Result, error) {
	rig.t.Helper()
	return rig.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: name}})
}

func (rig *maRig) get(name string) *v1beta1.ManagedAgent {
	rig.t.Helper()
	var ma v1beta1.ManagedAgent
	if err := rig.client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &ma); err != nil {
		rig.t.Fatalf("get managed agent %s: %v", name, err)
	}
	return &ma
}

func newManagedAgent(name, endpoint string) *v1beta1.ManagedAgent {
	return &v1beta1.ManagedAgent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       v1beta1.ManagedAgentSpec{DisplayName: name, Endpoint: endpoint},
	}
}

// --- tests ------------------------------------------------------------------

func TestManagedAgent_ProvisionsIdentityAndGateway(t *testing.T) {
	ma := newManagedAgent("crm", "https://agent.example.com")
	rig := newMaRig(t, nil, ma)

	res, err := rig.reconcile("crm")
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res.RequeueAfter != managedAgentHealthIntervalDefault {
		t.Errorf("expected requeue after %s, got %s", managedAgentHealthIntervalDefault, res.RequeueAfter)
	}

	// Identity provisioning mirrors the Team member pattern.
	if len(rig.prov.Calls.ProvisionWorker) != 1 {
		t.Fatalf("expected 1 ProvisionWorker call, got %d", len(rig.prov.Calls.ProvisionWorker))
	}
	req := rig.prov.Calls.ProvisionWorker[0]
	if req.Name != "managed-crm" || req.Role != "worker" {
		t.Errorf("unexpected provision request: %+v", req)
	}

	got := rig.get("crm")
	if got.Status.Phase != v1beta1.ManagedAgentPhaseReady {
		t.Errorf("phase = %q, want Ready", got.Status.Phase)
	}
	if got.Status.MatrixUserID != "@managed-crm:localhost" {
		t.Errorf("matrixUserID = %q", got.Status.MatrixUserID)
	}
	if got.Status.RoomID != "!room-managed-crm:localhost" {
		t.Errorf("roomID = %q", got.Status.RoomID)
	}
	// ConsumerName references the provisioner-created "worker-" consumer
	// (ProvisionWorker creates it with the agent's credential; the
	// reconciler must not ensure a duplicate — the console rejects a
	// second consumer carrying the same key).
	if got.Status.ConsumerName != "worker-managed-crm" || got.Status.RouteName != "managed-crm" {
		t.Errorf("consumer/route = %q/%q", got.Status.ConsumerName, got.Status.RouteName)
	}
	if got.Status.LastSeen == nil {
		t.Error("LastSeen not set after successful probe")
	}
	if got.Status.ConsecutiveFailures != 0 {
		t.Errorf("ConsecutiveFailures = %d, want 0", got.Status.ConsecutiveFailures)
	}
	if got.Status.ObservedGeneration != got.Generation {
		t.Errorf("observedGeneration = %d, want %d", got.Status.ObservedGeneration, got.Generation)
	}
	cond := findEntCondition(got.Status.Conditions, "Ready")
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("Ready condition = %+v, want True", cond)
	}

	// Gateway resources: DNS source for the endpoint host + route on the
	// managed domain + platform consumer.
	if len(rig.gw.serviceSources) != 1 {
		t.Fatalf("service sources = %d, want 1", len(rig.gw.serviceSources))
	}
	ss := rig.gw.serviceSources[0]
	if ss.Name != "managed-crm" || ss.Domain != "agent.example.com" || ss.Port != 443 || ss.Protocol != "https" {
		t.Errorf("service source = %+v", ss)
	}
	if len(rig.gw.routes) != 1 || rig.gw.routes[0].Name != "managed-crm" ||
		len(rig.gw.routes[0].Domains) != 1 || rig.gw.routes[0].Domains[0] != "managed-crm.agentteams.io" {
		t.Errorf("routes = %+v", rig.gw.routes)
	}
	if len(rig.gw.consumers) != 0 {
		t.Errorf("consumers = %+v, want none (provisioner-created consumer is referenced, not duplicated)", rig.gw.consumers)
	}

	// Probe used the default path against the endpoint.
	rig.probeMu.Lock()
	defer rig.probeMu.Unlock()
	if len(rig.probes) != 1 || rig.probes[0] != "https://agent.example.com/healthz" {
		t.Errorf("probes = %v", rig.probes)
	}
}

func TestManagedAgent_HealthCheckDefaultsAndCustomPath(t *testing.T) {
	ma := newManagedAgent("crm", "http://agent.internal:8080")
	interval := int32(10)
	ma.Spec.HealthCheck = &v1beta1.ManagedAgentHealthCheck{Path: "/ping", IntervalSeconds: &interval}
	rig := newMaRig(t, nil, ma)

	res, err := rig.reconcile("crm")
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res.RequeueAfter != 10*time.Second {
		t.Errorf("requeue = %s, want 10s", res.RequeueAfter)
	}
	rig.probeMu.Lock()
	defer rig.probeMu.Unlock()
	if len(rig.probes) != 1 || rig.probes[0] != "http://agent.internal:8080/ping" {
		t.Errorf("probes = %v", rig.probes)
	}
	if len(rig.gw.serviceSources) != 1 || rig.gw.serviceSources[0].Port != 8080 || rig.gw.serviceSources[0].Protocol != "http" {
		t.Errorf("service source = %+v", rig.gw.serviceSources)
	}
}

func TestManagedAgent_ProbeFailureMarksDegraded(t *testing.T) {
	ma := newManagedAgent("crm", "https://agent.example.com")
	rig := newMaRig(t, errors.New("connection refused"), ma)

	_, err := rig.reconcile("crm")
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := rig.get("crm")
	if got.Status.Phase != v1beta1.ManagedAgentPhaseDegraded {
		t.Errorf("phase = %q, want Degraded", got.Status.Phase)
	}
	// One round = 3 bounded attempts (guardrail 3), all recorded.
	rig.probeMu.Lock()
	if len(rig.probes) != managedAgentHealthMaxAttempts {
		t.Errorf("probes = %d, want %d attempts", len(rig.probes), managedAgentHealthMaxAttempts)
	}
	rig.probeMu.Unlock()
	if got.Status.ConsecutiveFailures != managedAgentHealthMaxAttempts {
		t.Errorf("ConsecutiveFailures = %d, want %d", got.Status.ConsecutiveFailures, managedAgentHealthMaxAttempts)
	}
	cond := findEntCondition(got.Status.Conditions, "Ready")
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "HealthCheckFailed" {
		t.Errorf("Ready condition = %+v", cond)
	}
}

func TestManagedAgent_ProbeNotDueSkipsProbe(t *testing.T) {
	ma := newManagedAgent("crm", "https://agent.example.com")
	recent := metav1.NewTime(time.Now())
	ma.Status = v1beta1.ManagedAgentStatus{
		Phase:    v1beta1.ManagedAgentPhaseReady,
		LastSeen: &recent,
	}
	rig := newMaRig(t, errors.New("must not be called"), ma)

	_, err := rig.reconcile("crm")
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	rig.probeMu.Lock()
	defer rig.probeMu.Unlock()
	if len(rig.probes) != 0 {
		t.Errorf("probe ran although not due: %v", rig.probes)
	}
	if got := rig.get("crm"); got.Status.Phase != v1beta1.ManagedAgentPhaseReady {
		t.Errorf("phase = %q, want Ready", got.Status.Phase)
	}
}

func TestManagedAgent_DisabledDeletesRouteAndConsumer(t *testing.T) {
	disabled := false
	ma := newManagedAgent("crm", "https://agent.example.com")
	ma.Spec.Enabled = &disabled
	ma.Status = v1beta1.ManagedAgentStatus{
		Phase:        v1beta1.ManagedAgentPhaseReady,
		MatrixUserID: "@managed-crm:localhost",
		ConsumerName: "managed-crm",
		RouteName:    "managed-crm",
	}
	rig := newMaRig(t, nil, ma)

	if _, err := rig.reconcile("crm"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := rig.get("crm")
	if got.Status.Phase != v1beta1.ManagedAgentPhaseDisabled {
		t.Errorf("phase = %q, want Disabled", got.Status.Phase)
	}
	if got.Status.ConsumerName != "" || got.Status.RouteName != "" {
		t.Errorf("consumer/route names = %q/%q, want cleared", got.Status.ConsumerName, got.Status.RouteName)
	}
	if len(rig.gw.deletedRoutes) != 1 || rig.gw.deletedRoutes[0] != "managed-crm" {
		t.Errorf("deleted routes = %v", rig.gw.deletedRoutes)
	}
	if len(rig.gw.deletedConsumers) != 1 || rig.gw.deletedConsumers[0] != "worker-managed-crm" {
		t.Errorf("deleted consumers = %v", rig.gw.deletedConsumers)
	}
	if len(rig.prov.Calls.ProvisionWorker) != 0 {
		t.Error("disabled agent must not be provisioned")
	}
}

func TestManagedAgent_ProvisionFailureRequeues(t *testing.T) {
	ma := newManagedAgent("crm", "https://agent.example.com")
	rig := newMaRig(t, nil, ma)
	rig.prov.ProvisionWorkerFn = func(_ context.Context, _ service.WorkerProvisionRequest) (*service.WorkerProvisionResult, error) {
		return nil, errors.New("matrix down")
	}

	res, err := rig.reconcile("crm")
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res.RequeueAfter != reconcileRetryDelay {
		t.Errorf("requeue = %s, want %s", res.RequeueAfter, reconcileRetryDelay)
	}
	got := rig.get("crm")
	if got.Status.Phase != v1beta1.ManagedAgentPhasePending {
		t.Errorf("phase = %q, want Pending", got.Status.Phase)
	}
	cond := findEntCondition(got.Status.Conditions, "Ready")
	if cond == nil || cond.Reason != "ProvisionFailed" {
		t.Errorf("Ready condition = %+v", cond)
	}
}

func TestManagedAgent_FinalizerCleanup(t *testing.T) {
	ma := newManagedAgent("crm", "https://agent.example.com")
	ma.Finalizers = []string{managedAgentFinalizer}
	ma.Status = v1beta1.ManagedAgentStatus{
		Phase:        v1beta1.ManagedAgentPhaseReady,
		MatrixUserID: "@managed-crm:localhost",
		RoomID:       "!dm-managed-crm:localhost",
		ConsumerName: "managed-crm",
		RouteName:    "managed-crm",
	}
	rig := newMaRig(t, nil, ma)
	if err := rig.client.Delete(context.Background(), ma); err != nil {
		t.Fatalf("delete: %v", err)
	}

	if _, err := rig.reconcile("crm"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if len(rig.gw.deletedRoutes) != 1 || rig.gw.deletedRoutes[0] != "managed-crm" {
		t.Errorf("deleted routes = %v", rig.gw.deletedRoutes)
	}
	if len(rig.gw.deletedConsumers) != 1 || rig.gw.deletedConsumers[0] != "worker-managed-crm" {
		t.Errorf("deleted consumers = %v", rig.gw.deletedConsumers)
	}
	if len(rig.prov.Calls.LeaveAllWorkerRooms) != 1 || rig.prov.Calls.LeaveAllWorkerRooms[0] != "managed-crm" {
		t.Errorf("LeaveAllWorkerRooms = %v", rig.prov.Calls.LeaveAllWorkerRooms)
	}
	if len(rig.prov.Calls.DeleteWorkerRoom) != 1 || rig.prov.Calls.DeleteWorkerRoom[0] != "!dm-managed-crm:localhost" {
		t.Errorf("DeleteWorkerRoom = %v", rig.prov.Calls.DeleteWorkerRoom)
	}

	// Finalizer removed → the object is actually gone.
	var gone v1beta1.ManagedAgent
	err := rig.client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "crm"}, &gone)
	if err == nil {
		t.Error("expected managed agent to be deleted after finalizer removal")
	}
}

func findEntCondition(conditions []metav1.Condition, condType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == condType {
			return &conditions[i]
		}
	}
	return nil
}
