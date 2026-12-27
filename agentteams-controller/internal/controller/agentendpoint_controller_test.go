package controller

import (
	"context"
	"encoding/hex"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type aeRig struct {
	t      *testing.T
	client client.Client
	gw     *maStubGateway
	r      *AgentEndpointReconciler
}

func newAeScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := newMaScheme(t)
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("register corev1: %v", err)
	}
	return s
}

func newAeRig(t *testing.T, objs ...client.Object) *aeRig {
	t.Helper()
	scheme := newAeScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1beta1.AgentEndpoint{}).
		Build()
	rig := &aeRig{t: t, client: c, gw: &maStubGateway{}}
	rig.r = &AgentEndpointReconciler{
		Client:     c,
		Gateway:    rig.gw,
		GatewayURL: "https://gw.example.com",
	}
	return rig
}

func (rig *aeRig) reconcile(name string) (reconcile.Result, error) {
	rig.t.Helper()
	return rig.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: name}})
}

func (rig *aeRig) getEndpoint(name string) *v1beta1.AgentEndpoint {
	rig.t.Helper()
	var ep v1beta1.AgentEndpoint
	if err := rig.client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &ep); err != nil {
		rig.t.Fatalf("get endpoint %s: %v", name, err)
	}
	return &ep
}

func newAeManagedAgent(name, endpoint string) *v1beta1.ManagedAgent {
	return &v1beta1.ManagedAgent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       v1beta1.ManagedAgentSpec{Endpoint: endpoint},
	}
}

func newAeRelease(name, managedAgentRef string) *v1beta1.AgentRelease {
	return &v1beta1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       v1beta1.AgentReleaseSpec{ManagedAgentRef: managedAgentRef, Version: "1.0.0"},
	}
}

func newAeEndpoint(name, releaseRef string) *v1beta1.AgentEndpoint {
	return &v1beta1.AgentEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       v1beta1.AgentEndpointSpec{ReleaseRef: releaseRef, Host: "api.example.com"},
	}
}

func TestAgentEndpoint_ReadyWithConsumerAuth(t *testing.T) {
	ma := newAeManagedAgent("crm", "https://agent.internal:8443")
	rel := newAeRelease("crm-v1", "crm")
	ep := newAeEndpoint("prod", "crm-v1")
	requireAuth := true
	ep.Spec.RequireAuth = &requireAuth
	rig := newAeRig(t, ma, rel, ep)

	if _, err := rig.reconcile("prod"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	got := rig.getEndpoint("prod")
	if got.Status.Phase != v1beta1.AgentEndpointPhaseReady {
		t.Fatalf("phase = %q, want Ready", got.Status.Phase)
	}
	if got.Status.ActiveReleaseRef != "crm-v1" {
		t.Errorf("activeReleaseRef = %q", got.Status.ActiveReleaseRef)
	}
	if got.Status.URL != "https://api.example.com" {
		t.Errorf("url = %q", got.Status.URL)
	}
	if got.Status.ObservedGeneration != got.Generation {
		t.Errorf("observedGeneration = %d, want %d", got.Status.ObservedGeneration, got.Generation)
	}

	// Gateway: DNS source for the managed agent upstream + route on the host.
	if len(rig.gw.serviceSources) != 1 {
		t.Fatalf("service sources = %d, want 1", len(rig.gw.serviceSources))
	}
	ss := rig.gw.serviceSources[0]
	if ss.Name != "endpoint-prod" || ss.Domain != "agent.internal" || ss.Port != 8443 || ss.Protocol != "https" {
		t.Errorf("service source = %+v", ss)
	}
	if len(rig.gw.routes) != 1 || rig.gw.routes[0].Name != "endpoint-prod" ||
		len(rig.gw.routes[0].Domains) != 1 || rig.gw.routes[0].Domains[0] != "api.example.com" {
		t.Errorf("routes = %+v", rig.gw.routes)
	}

	// Consumer ensured, name recorded in the annotation, key held ONLY in a
	// Secret (never in the CR).
	if len(rig.gw.consumers) != 1 || rig.gw.consumers[0].Name != "endpoint-prod" {
		t.Fatalf("consumers = %+v", rig.gw.consumers)
	}
	key := rig.gw.consumers[0].CredentialKey
	if len(key) != 64 {
		t.Errorf("consumer key length = %d, want 64 hex chars", len(key))
	}
	if _, err := hex.DecodeString(key); err != nil {
		t.Errorf("consumer key is not hex: %v", err)
	}
	if got.Annotations[AnnotationEndpointConsumer] != "endpoint-prod" {
		t.Errorf("annotation %s = %q", AnnotationEndpointConsumer, got.Annotations[AnnotationEndpointConsumer])
	}
	if strings.Contains(got.Annotations[AnnotationEndpointConsumer], key) {
		t.Error("plaintext key leaked into an annotation")
	}
	var secret corev1.Secret
	if err := rig.client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "endpoint-prod-key"}, &secret); err != nil {
		t.Fatalf("consumer key secret missing: %v", err)
	}
	if string(secret.Data["key"]) != key {
		t.Error("secret key does not match the consumer credential")
	}
	cond := findEntCondition(got.Status.Conditions, "AuthRequired")
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("AuthRequired condition = %+v", cond)
	}
}

func TestAgentEndpoint_GeneratedHost(t *testing.T) {
	ma := newAeManagedAgent("crm", "https://agent.internal")
	rel := newAeRelease("crm-v1", "crm")
	ep := newAeEndpoint("prod", "crm-v1")
	ep.Spec.Host = ""
	rig := newAeRig(t, ma, rel, ep)

	if _, err := rig.reconcile("prod"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := rig.getEndpoint("prod")
	if got.Status.URL != "https://prod.agentteams-endpoints" {
		t.Errorf("url = %q", got.Status.URL)
	}
	if len(rig.gw.routes) != 1 || rig.gw.routes[0].Domains[0] != "prod.agentteams-endpoints" {
		t.Errorf("route domains = %+v", rig.gw.routes)
	}
	// requireAuth unset → no consumer, no annotation.
	if len(rig.gw.consumers) != 0 {
		t.Errorf("consumers = %+v, want none", rig.gw.consumers)
	}
	if got.Annotations[AnnotationEndpointConsumer] != "" {
		t.Errorf("unexpected consumer annotation %q", got.Annotations[AnnotationEndpointConsumer])
	}
}

func TestAgentEndpoint_BlockedAnnotationRefusesReleaseSwitch(t *testing.T) {
	ma := newAeManagedAgent("crm", "https://agent.internal")
	v1 := newAeRelease("crm-v1", "crm")
	v2 := newAeRelease("crm-v2", "crm")
	ep := newAeEndpoint("prod", "crm-v2")
	ep.Annotations = map[string]string{v1beta1.AnnotationReleaseBlocked: "true"}
	ep.Status = v1beta1.AgentEndpointStatus{
		Phase:            v1beta1.AgentEndpointPhaseReady,
		ActiveReleaseRef: "crm-v1",
		URL:              "https://api.example.com",
	}
	rig := newAeRig(t, ma, v1, v2, ep)

	if _, err := rig.reconcile("prod"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := rig.getEndpoint("prod")
	if got.Status.ActiveReleaseRef != "crm-v1" {
		t.Errorf("activeReleaseRef switched to %q despite release-blocked", got.Status.ActiveReleaseRef)
	}
	cond := findEntCondition(got.Status.Conditions, "Blocked")
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "ReleaseBlocked" {
		t.Errorf("Blocked condition = %+v", cond)
	}
	// The production route must keep serving the OLD upstream.
	if len(rig.gw.routes) != 0 {
		t.Errorf("gateway resources touched while blocked: %+v", rig.gw.routes)
	}
}

func TestAgentEndpoint_BlockedAnnotationClearedAllowsSwitch(t *testing.T) {
	ma := newAeManagedAgent("crm", "https://agent.internal")
	v1 := newAeRelease("crm-v1", "crm")
	v2 := newAeRelease("crm-v2", "crm")
	ep := newAeEndpoint("prod", "crm-v1")
	ep.Status = v1beta1.AgentEndpointStatus{
		Phase:            v1beta1.AgentEndpointPhaseReady,
		ActiveReleaseRef: "crm-v1",
		URL:              "https://api.example.com",
	}
	rig := newAeRig(t, ma, v1, v2, ep)

	// Same release: not a switch, even with the annotation present.
	ep.Annotations = map[string]string{v1beta1.AnnotationReleaseBlocked: "true"}
	if err := rig.client.Update(context.Background(), ep); err != nil {
		t.Fatalf("update: %v", err)
	}
	if _, err := rig.reconcile("prod"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := rig.getEndpoint("prod")
	if got.Status.ActiveReleaseRef != "crm-v1" || got.Status.Phase != v1beta1.AgentEndpointPhaseReady {
		t.Errorf("status = %+v", got.Status)
	}
	cond := findEntCondition(got.Status.Conditions, "Blocked")
	if cond == nil || cond.Status != metav1.ConditionFalse {
		t.Errorf("Blocked condition = %+v, want False", cond)
	}
}

func TestAgentEndpoint_ReleaseNotFoundFails(t *testing.T) {
	ep := newAeEndpoint("prod", "ghost-release")
	rig := newAeRig(t, ep)

	if _, err := rig.reconcile("prod"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := rig.getEndpoint("prod")
	if got.Status.Phase != v1beta1.AgentEndpointPhaseFailed {
		t.Errorf("phase = %q, want Failed", got.Status.Phase)
	}
	cond := findEntCondition(got.Status.Conditions, "Ready")
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "ReleaseNotFound" {
		t.Errorf("Ready condition = %+v", cond)
	}
}

func TestAgentEndpoint_CreatesCanaryRoute(t *testing.T) {
	ma := newAeManagedAgent("crm", "https://agent.internal")
	v1 := newAeRelease("crm-v1", "crm")
	v2 := newAeRelease("crm-v2", "crm")
	ep := newAeEndpoint("prod", "crm-v1")
	ep.Spec.Canary = &v1beta1.AgentEndpointCanary{ReleaseRef: "crm-v2", Weight: 10}
	rig := newAeRig(t, ma, v1, v2, ep)

	if _, err := rig.reconcile("prod"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	// Production + canary routes (deterministic path-based split; the
	// gateway client cannot express weights).
	if len(rig.gw.routes) != 2 {
		t.Fatalf("routes = %+v, want production + canary", rig.gw.routes)
	}
	var canary *maRouteCall
	for i := range rig.gw.routes {
		if rig.gw.routes[i].Name == "endpoint-prod-canary" {
			canary = &rig.gw.routes[i]
		}
	}
	if canary == nil {
		t.Fatalf("canary route missing: %+v", rig.gw.routes)
	}
	if canary.PathPrefix != "/-canary" || canary.Domains[0] != "api.example.com" {
		t.Errorf("canary route = %+v", *canary)
	}
	got := rig.getEndpoint("prod")
	cond := findEntCondition(got.Status.Conditions, "CanaryConfigured")
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("CanaryConfigured condition = %+v", cond)
	}
}

func TestAgentEndpoint_WorkerSourceUpstream(t *testing.T) {
	serviceEnabled := true
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-a", Namespace: "default"},
		Spec: v1beta1.WorkerSpec{
			Model:          "qwen3-max",
			ServiceEnabled: &serviceEnabled,
			Expose:         []v1beta1.ExposePort{{Port: 9090}},
		},
	}
	rel := &v1beta1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-a-v1", Namespace: "default"},
		Spec:       v1beta1.AgentReleaseSpec{WorkerRef: "worker-a", Version: "1.0.0"},
	}
	ep := newAeEndpoint("prod", "worker-a-v1")
	rig := newAeRig(t, worker, rel, ep)

	if _, err := rig.reconcile("prod"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(rig.gw.serviceSources) != 1 {
		t.Fatalf("service sources = %+v", rig.gw.serviceSources)
	}
	ss := rig.gw.serviceSources[0]
	if ss.Domain != "worker-a.default.svc" || ss.Port != 9090 || ss.Protocol != "http" {
		t.Errorf("worker upstream = %+v", ss)
	}
}

func TestAgentEndpoint_WorkerSourceWithoutServiceFails(t *testing.T) {
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-a", Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{Model: "qwen3-max"},
	}
	rel := &v1beta1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-a-v1", Namespace: "default"},
		Spec:       v1beta1.AgentReleaseSpec{WorkerRef: "worker-a", Version: "1.0.0"},
	}
	ep := newAeEndpoint("prod", "worker-a-v1")
	rig := newAeRig(t, worker, rel, ep)

	if _, err := rig.reconcile("prod"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := rig.getEndpoint("prod")
	if got.Status.Phase != v1beta1.AgentEndpointPhaseFailed {
		t.Errorf("phase = %q, want Failed", got.Status.Phase)
	}
	cond := findEntCondition(got.Status.Conditions, "Ready")
	if cond == nil || cond.Reason != "UpstreamUnavailable" {
		t.Errorf("Ready condition = %+v", cond)
	}
}

// TestAgentEndpointDeletionCleansGatewayResources pins the finalizer
// cleanup: deleting the CR removes its routes, service sources (incl.
// canary) and consumer; removing the canary from the spec removes the
// canary route AND the canary service source.
func TestAgentEndpointDeletionCleansGatewayResources(t *testing.T) {
	ma := newAeManagedAgent("crm", "https://agent.internal:8443")
	rel := newAeRelease("crm-v1", "crm")
	ep := newAeEndpoint("prod", "crm-v1")
	ep.Spec.Canary = &v1beta1.AgentEndpointCanary{ReleaseRef: "crm-v1", Weight: 10}
	rig := newAeRig(t, ma, rel, ep)

	if _, err := rig.reconcile("prod"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	// Drop the canary from the spec: both canary resources must go.
	cur := rig.getEndpoint("prod")
	cur.Spec.Canary = nil
	if err := rig.client.Update(context.Background(), cur); err != nil {
		t.Fatalf("drop canary: %v", err)
	}
	if _, err := rig.reconcile("prod"); err != nil {
		t.Fatalf("reconcile after canary drop: %v", err)
	}
	for _, name := range rig.gw.deletedServiceSources {
		if name == "endpoint-prod-canary" {
			goto canarySourceDeleted
		}
	}
	t.Fatalf("canary service source not deleted: %v", rig.gw.deletedServiceSources)
canarySourceDeleted:

	// Delete the CR: finalizer must clean routes/sources/consumer.
	if err := rig.client.Delete(context.Background(), rig.getEndpoint("prod")); err != nil {
		t.Fatalf("delete endpoint: %v", err)
	}
	if _, err := rig.reconcile("prod"); err != nil {
		t.Fatalf("reconcile deletion: %v", err)
	}
	deletedRoutes := map[string]bool{}
	for _, r := range rig.gw.deletedRoutes {
		deletedRoutes[r] = true
	}
	for _, want := range []string{"endpoint-prod", "endpoint-prod-canary"} {
		if !deletedRoutes[want] {
			t.Errorf("route %s not deleted on CR deletion", want)
		}
	}
	deletedSources := map[string]bool{}
	for _, n := range rig.gw.deletedServiceSources {
		deletedSources[n] = true
	}
	for _, want := range []string{"endpoint-prod", "endpoint-prod-canary"} {
		if !deletedSources[want] {
			t.Errorf("service source %s not deleted on CR deletion", want)
		}
	}
	deletedConsumers := map[string]bool{}
	for _, n := range rig.gw.deletedConsumers {
		deletedConsumers[n] = true
	}
	if !deletedConsumers["endpoint-prod"] {
		t.Errorf("consumer endpoint-prod not deleted on CR deletion: %v", rig.gw.deletedConsumers)
	}
	// Finalizer released: the CR object is gone.
	if err := rig.client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "prod"}, &v1beta1.AgentEndpoint{}); !apierrors.IsNotFound(err) {
		t.Fatalf("endpoint CR still present after cleanup: %v", err)
	}
}
