package server

import (
	"context"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newMaHandlerClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("register scheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func maRequest(t *testing.T, method, path, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if pathName := strings.TrimPrefix(path, "/api/v1/managed-agents/"); pathName != path && pathName != "" {
		req.SetPathValue("name", pathName)
	}
	return req
}

func newMaHandler(c client.Client) *ManagedAgentHandler {
	return NewManagedAgentHandler(c, c, "default", audit.NewClient(nil))
}

func TestManagedAgentHandler_CreateGeneratesNameFromDisplayName(t *testing.T) {
	c := newMaHandlerClient(t)
	h := newMaHandler(c)

	rec := httptest.NewRecorder()
	h.Create(rec, maRequest(t, http.MethodPost, "/api/v1/managed-agents",
		`{"displayName":"CRM Helper","endpoint":"https://crm.example.com/api","capabilities":["crm"]}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}
	var created v1beta1.ManagedAgent
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if created.Name != "crm-helper" {
		t.Errorf("generated name = %q, want crm-helper", created.Name)
	}
	if created.Namespace != "default" || created.Spec.Endpoint != "https://crm.example.com/api" {
		t.Errorf("created CR = %+v", created)
	}
	var stored v1beta1.ManagedAgent
	if err := c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "crm-helper"}, &stored); err != nil {
		t.Fatalf("CR not persisted: %v", err)
	}
}

func TestManagedAgentHandler_CreateExplicitNameAndWrappedSpec(t *testing.T) {
	c := newMaHandlerClient(t)
	h := newMaHandler(c)

	rec := httptest.NewRecorder()
	h.Create(rec, maRequest(t, http.MethodPost, "/api/v1/managed-agents",
		`{"metadata":{"name":"my-agent"},"spec":{"endpoint":"https://a.example.com","protocol":"mcp","auth":"none"}}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var created v1beta1.ManagedAgent
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if created.Name != "my-agent" || created.Spec.Protocol != "mcp" || created.Spec.Auth != "none" {
		t.Errorf("created CR = %+v", created)
	}
}

func TestManagedAgentHandler_CreateValidationErrors(t *testing.T) {
	cases := map[string]string{
		"missing endpoint":  `{"name":"x","displayName":"x"}`,
		"bad protocol":      `{"name":"x","endpoint":"https://a.example.com","protocol":"grpc"}`,
		"bad auth":          `{"name":"x","endpoint":"https://a.example.com","auth":"mtls"}`,
		"endpoint no host":  `{"name":"x","endpoint":"not-a-url"}`,
		"name not rfc1123":  `{"name":"Bad_Name","endpoint":"https://a.example.com"}`,
		"no derivable name": `{"endpoint":"https://a.example.com"}`,
	}
	for label, body := range cases {
		t.Run(label, func(t *testing.T) {
			c := newMaHandlerClient(t)
			h := newMaHandler(c)
			rec := httptest.NewRecorder()
			h.Create(rec, maRequest(t, http.MethodPost, "/api/v1/managed-agents", body))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestManagedAgentHandler_CreateDuplicateConflicts(t *testing.T) {
	existing := &v1beta1.ManagedAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "crm", Namespace: "default"},
		Spec:       v1beta1.ManagedAgentSpec{Endpoint: "https://a.example.com"},
	}
	c := newMaHandlerClient(t, existing)
	h := newMaHandler(c)

	rec := httptest.NewRecorder()
	h.Create(rec, maRequest(t, http.MethodPost, "/api/v1/managed-agents",
		`{"name":"crm","endpoint":"https://b.example.com"}`))
	if rec.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409", rec.Code)
	}
}

func TestManagedAgentHandler_GetUpdateDeleteLifecycle(t *testing.T) {
	existing := &v1beta1.ManagedAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "crm", Namespace: "default"},
		Spec:       v1beta1.ManagedAgentSpec{Endpoint: "https://a.example.com"},
	}
	c := newMaHandlerClient(t, existing)
	h := newMaHandler(c)

	// Get.
	rec := httptest.NewRecorder()
	h.Get(rec, maRequest(t, http.MethodGet, "/api/v1/managed-agents/crm", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d", rec.Code)
	}

	// Get missing.
	rec = httptest.NewRecorder()
	h.Get(rec, maRequest(t, http.MethodGet, "/api/v1/managed-agents/ghost", ""))
	if rec.Code != http.StatusNotFound {
		t.Errorf("get ghost status = %d, want 404", rec.Code)
	}

	// Update.
	rec = httptest.NewRecorder()
	h.Update(rec, maRequest(t, http.MethodPut, "/api/v1/managed-agents/crm",
		`{"endpoint":"https://new.example.com","protocol":"http"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d (%s)", rec.Code, rec.Body.String())
	}
	var updated v1beta1.ManagedAgent
	if err := c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "crm"}, &updated); err != nil {
		t.Fatalf("get updated: %v", err)
	}
	if updated.Spec.Endpoint != "https://new.example.com" {
		t.Errorf("endpoint = %q", updated.Spec.Endpoint)
	}

	// Update missing.
	rec = httptest.NewRecorder()
	h.Update(rec, maRequest(t, http.MethodPut, "/api/v1/managed-agents/ghost", `{"endpoint":"https://x.example.com"}`))
	if rec.Code != http.StatusNotFound {
		t.Errorf("update ghost status = %d, want 404", rec.Code)
	}

	// Update invalid.
	rec = httptest.NewRecorder()
	h.Update(rec, maRequest(t, http.MethodPut, "/api/v1/managed-agents/crm", `{"endpoint":""}`))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("update invalid status = %d, want 400", rec.Code)
	}

	// Delete.
	rec = httptest.NewRecorder()
	h.Delete(rec, maRequest(t, http.MethodDelete, "/api/v1/managed-agents/crm", ""))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d", rec.Code)
	}
	var gone v1beta1.ManagedAgent
	if err := c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "crm"}, &gone); err == nil {
		t.Error("CR still present after delete")
	}

	// Delete missing.
	rec = httptest.NewRecorder()
	h.Delete(rec, maRequest(t, http.MethodDelete, "/api/v1/managed-agents/crm", ""))
	if rec.Code != http.StatusNotFound {
		t.Errorf("delete ghost status = %d, want 404", rec.Code)
	}
}

func TestManagedAgentHandler_ListReturnsItems(t *testing.T) {
	objs := []client.Object{
		&v1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "default"}, Spec: v1beta1.ManagedAgentSpec{Endpoint: "https://a.example.com"}},
		&v1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "default"}, Spec: v1beta1.ManagedAgentSpec{Endpoint: "https://b.example.com"}},
	}
	c := newMaHandlerClient(t, objs...)
	h := newMaHandler(c)

	rec := httptest.NewRecorder()
	h.List(rec, maRequest(t, http.MethodGet, "/api/v1/managed-agents", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d", rec.Code)
	}
	var payload struct {
		Items []v1beta1.ManagedAgent `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(payload.Items) != 2 {
		t.Errorf("items = %d, want 2", len(payload.Items))
	}
}

// TestEnterpriseListHiddenFromL3Humans pins the scoped-read fix: an L3 human
// (permission level 3, assigned-worker scope) receives an empty enterprise
// inventory; L2 humans and admins keep their reads.
func TestEnterpriseListHiddenFromL3Humans(t *testing.T) {
	c := newMaHandlerClient(t, &v1beta1.ManagedAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "crm", Namespace: "default"},
		Spec:       v1beta1.ManagedAgentSpec{Endpoint: "https://crm.internal/api"},
	})
	h := newMaHandler(c)

	list := func(level int) int {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/managed-agents", nil)
		req = req.WithContext(context.WithValue(req.Context(), authpkg.CallerKeyForTest(),
			&authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", HumanPermissionLevel: level}))
		rec := httptest.NewRecorder()
		h.List(rec, req)
		var body struct {
			Items []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err == nil {
			return len(body.Items)
		}
		return -1
	}

	if n := list(3); n != 0 {
		t.Fatalf("L3 human list = %d items, want 0 (scoped out)", n)
	}
	if n := list(2); n != 1 {
		t.Fatalf("L2 human list = %d items, want 1", n)
	}
}
