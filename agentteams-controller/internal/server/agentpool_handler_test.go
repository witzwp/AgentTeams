package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newAgentPoolHandlerRig(t *testing.T, objs ...client.Object) (*AgentPoolHandler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("register scheme: %v", err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1beta1.AgentPool{}).
		Build()
	return NewAgentPoolHandler(c, c, "default", audit.NewClient(nil)), c
}

func newTestAgentPool(name string) *v1beta1.AgentPool {
	replicas := int32(2)
	min, max := int32(1), int32(5)
	return &v1beta1.AgentPool{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1beta1.AgentPoolSpec{
			Size:     v1beta1.AgentPoolSize{Replicas: &replicas, MinReplicas: &min, MaxReplicas: &max},
			Template: v1beta1.AgentPoolWorkerTemplate{Model: "qwen3-max"},
		},
	}
}

func TestAgentPoolCRUD(t *testing.T) {
	h, c := newAgentPoolHandlerRig(t)

	// Create.
	rec := doRequest(t, http.HandlerFunc(h.Create), http.MethodPost, "/api/v1/agent-pools",
		`{"spec":{"template":{"model":"qwen3-max"},"size":{"replicas":2,"minReplicas":1,"maxReplicas":5}}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: code = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}
	var created v1beta1.AgentPool
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if created.Name == "" || created.Namespace != "default" {
		t.Fatalf("created pool metadata = %s/%s", created.Namespace, created.Name)
	}
	if created.Status.Phase != v1beta1.AgentPoolPhasePending {
		t.Fatalf("phase = %q, want Pending", created.Status.Phase)
	}

	// List.
	rec = doRequest(t, http.HandlerFunc(h.List), http.MethodGet, "/api/v1/agent-pools", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list: code = %d, want 200", rec.Code)
	}
	var list v1beta1.AgentPoolList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("list returned %d pools, want 1", len(list.Items))
	}

	// Get.
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/agent-pools/"+created.Name, nil)
	getReq.SetPathValue("name", created.Name)
	rec = httptest.NewRecorder()
	h.Get(rec, getReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("get: code = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	// Update.
	updReq := httptest.NewRequest(http.MethodPut, "/api/v1/agent-pools/"+created.Name,
		bytes.NewReader([]byte(`{"spec":{"template":{"model":"qwen3-plus"}}}`)))
	updReq.SetPathValue("name", created.Name)
	rec = httptest.NewRecorder()
	h.Update(rec, updReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: code = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var stored v1beta1.AgentPool
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: created.Name}, &stored); err != nil {
		t.Fatalf("get after update: %v", err)
	}
	if stored.Spec.Template.Model != "qwen3-plus" {
		t.Fatalf("model = %q, want qwen3-plus", stored.Spec.Template.Model)
	}

	// Delete.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/agent-pools/"+created.Name, nil)
	delReq.SetPathValue("name", created.Name)
	rec = httptest.NewRecorder()
	h.Delete(rec, delReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: code = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: created.Name}, &stored); err == nil {
		t.Fatalf("pool still present after delete")
	}

	// Get after delete → 404.
	rec = httptest.NewRecorder()
	h.Get(rec, delReq)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get deleted: code = %d, want 404", rec.Code)
	}
}

func TestAgentPoolScaleWithinBounds(t *testing.T) {
	h, c := newAgentPoolHandlerRig(t, newTestAgentPool("support-pool"))

	scaleReq := httptest.NewRequest(http.MethodPost, "/api/v1/agent-pools/support-pool/scale",
		bytes.NewReader([]byte(`{"replicas":4}`)))
	scaleReq.SetPathValue("name", "support-pool")
	rec := httptest.NewRecorder()
	h.Scale(rec, scaleReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("scale: code = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	var stored v1beta1.AgentPool
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "support-pool"}, &stored); err != nil {
		t.Fatalf("get after scale: %v", err)
	}
	if stored.Spec.Size.Replicas == nil || *stored.Spec.Size.Replicas != 4 {
		t.Fatalf("spec.size.replicas = %v, want 4", stored.Spec.Size.Replicas)
	}
}

func TestAgentPoolScaleValidation(t *testing.T) {
	h, c := newAgentPoolHandlerRig(t, newTestAgentPool("support-pool"))

	cases := []struct {
		name       string
		body       string
		wantCode   int
		wantStored int32 // replicas value expected in storage when wantCode is 200
	}{
		{"above max", `{"replicas":99}`, http.StatusBadRequest, 2},
		{"below min", `{"replicas":0}`, http.StatusBadRequest, 2},
		{"missing replicas", `{}`, http.StatusBadRequest, 2},
		{"garbage body", `not-json`, http.StatusBadRequest, 2},
		{"valid max", `{"replicas":5}`, http.StatusOK, 5},
	}
	for _, tc := range cases {
		scaleReq := httptest.NewRequest(http.MethodPost, "/api/v1/agent-pools/support-pool/scale",
			bytes.NewReader([]byte(tc.body)))
		scaleReq.SetPathValue("name", "support-pool")
		rec := httptest.NewRecorder()
		h.Scale(rec, scaleReq)
		if rec.Code != tc.wantCode {
			t.Fatalf("%s: code = %d, want %d (%s)", tc.name, rec.Code, tc.wantCode, rec.Body.String())
		}
		var stored v1beta1.AgentPool
		if err := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "support-pool"}, &stored); err != nil {
			t.Fatalf("%s: get pool: %v", tc.name, err)
		}
		got := int32(0)
		if stored.Spec.Size.Replicas != nil {
			got = *stored.Spec.Size.Replicas
		}
		if got != tc.wantStored {
			t.Fatalf("%s: stored replicas = %d, want %d", tc.name, got, tc.wantStored)
		}
	}
}

func TestAgentPoolScaleNotFound(t *testing.T) {
	h, _ := newAgentPoolHandlerRig(t)
	scaleReq := httptest.NewRequest(http.MethodPost, "/api/v1/agent-pools/nope/scale",
		bytes.NewReader([]byte(`{"replicas":2}`)))
	scaleReq.SetPathValue("name", "nope")
	rec := httptest.NewRecorder()
	h.Scale(rec, scaleReq)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("code = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
}

func TestAgentPoolScaleDefaultsWindow(t *testing.T) {
	// No explicit min/max: the handler applies the 1..10 defaults.
	pool := &v1beta1.AgentPool{
		ObjectMeta: metav1.ObjectMeta{Name: "default-pool", Namespace: "default"},
		Spec:       v1beta1.AgentPoolSpec{Template: v1beta1.AgentPoolWorkerTemplate{Model: "m"}},
	}
	h, c := newAgentPoolHandlerRig(t, pool)

	scaleReq := httptest.NewRequest(http.MethodPost, "/api/v1/agent-pools/default-pool/scale",
		bytes.NewReader([]byte(`{"replicas":10}`)))
	scaleReq.SetPathValue("name", "default-pool")
	rec := httptest.NewRecorder()
	h.Scale(rec, scaleReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("scale to default max: code = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	scaleReq = httptest.NewRequest(http.MethodPost, "/api/v1/agent-pools/default-pool/scale",
		bytes.NewReader([]byte(`{"replicas":11}`)))
	scaleReq.SetPathValue("name", "default-pool")
	rec = httptest.NewRecorder()
	h.Scale(rec, scaleReq)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("scale beyond default max: code = %d, want 400", rec.Code)
	}

	var stored v1beta1.AgentPool
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "default-pool"}, &stored); err != nil {
		t.Fatalf("get pool: %v", err)
	}
	if stored.Spec.Size.Replicas == nil || *stored.Spec.Size.Replicas != 10 {
		t.Fatalf("stored replicas = %v, want 10", stored.Spec.Size.Replicas)
	}
}
