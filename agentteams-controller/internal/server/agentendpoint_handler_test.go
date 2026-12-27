package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func aeRequest(t *testing.T, method, path, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if pathName := strings.TrimPrefix(path, "/api/v1/agent-endpoints/"); pathName != path && pathName != "" {
		req.SetPathValue("name", pathName)
	}
	return req
}

func newAeHandler(c client.Client) *AgentEndpointHandler {
	return NewAgentEndpointHandler(c, c, "default", audit.NewClient(nil))
}

func aeReleaseFixture() *v1beta1.AgentRelease {
	return &v1beta1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "crm-v1", Namespace: "default"},
		Spec:       v1beta1.AgentReleaseSpec{ManagedAgentRef: "crm", Version: "1.0.0"},
	}
}

func TestAgentEndpointHandler_CreateGeneratesName(t *testing.T) {
	c := newMaHandlerClient(t, aeReleaseFixture())
	h := newAeHandler(c)

	rec := httptest.NewRecorder()
	h.Create(rec, aeRequest(t, http.MethodPost, "/api/v1/agent-endpoints",
		`{"releaseRef":"crm-v1","host":"api.example.com","requireAuth":true}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var created v1beta1.AgentEndpoint
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.Name != "crm-v1-endpoint" {
		t.Errorf("generated name = %q, want crm-v1-endpoint", created.Name)
	}
	if created.Spec.ReleaseRef != "crm-v1" || created.Spec.Host != "api.example.com" || created.Spec.RequireAuth == nil || !*created.Spec.RequireAuth {
		t.Errorf("spec = %+v", created.Spec)
	}
}

func TestAgentEndpointHandler_CreateValidatesReleaseRef(t *testing.T) {
	cases := map[string]string{
		"unknown release": `{"releaseRef":"ghost","host":"api.example.com"}`,
		"missing release": `{"host":"api.example.com"}`,
		"bad host":        `{"releaseRef":"crm-v1","host":"not_a_host!"}`,
		"canary missing":  `{"releaseRef":"crm-v1","canary":{"releaseRef":"ghost","weight":10}}`,
		"canary weight":   `{"releaseRef":"crm-v1","canary":{"releaseRef":"crm-v1","weight":101}}`,
	}
	for label, body := range cases {
		t.Run(label, func(t *testing.T) {
			c := newMaHandlerClient(t, aeReleaseFixture())
			h := newAeHandler(c)
			rec := httptest.NewRecorder()
			h.Create(rec, aeRequest(t, http.MethodPost, "/api/v1/agent-endpoints", body))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAgentEndpointHandler_UpdateValidatesNewReleaseRef(t *testing.T) {
	ep := &v1beta1.AgentEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "default"},
		Spec:       v1beta1.AgentEndpointSpec{ReleaseRef: "crm-v1", Host: "api.example.com"},
	}
	c := newMaHandlerClient(t, aeReleaseFixture(), ep)
	h := newAeHandler(c)

	// Unknown new release rejected.
	rec := httptest.NewRecorder()
	h.Update(rec, aeRequest(t, http.MethodPut, "/api/v1/agent-endpoints/prod",
		`{"releaseRef":"ghost","host":"api.example.com"}`))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("update unknown release = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}

	// Same release passes (the reconciler enforces the blocked freeze).
	rec = httptest.NewRecorder()
	h.Update(rec, aeRequest(t, http.MethodPut, "/api/v1/agent-endpoints/prod",
		`{"releaseRef":"crm-v1","host":"api.example.com"}`))
	if rec.Code != http.StatusOK {
		t.Errorf("update same release = %d (%s)", rec.Code, rec.Body.String())
	}

	// Missing endpoint.
	rec = httptest.NewRecorder()
	h.Update(rec, aeRequest(t, http.MethodPut, "/api/v1/agent-endpoints/ghost",
		`{"releaseRef":"crm-v1"}`))
	if rec.Code != http.StatusNotFound {
		t.Errorf("update ghost = %d, want 404", rec.Code)
	}
}

func TestAgentEndpointHandler_CanaryHappyPath(t *testing.T) {
	canary := &v1beta1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "crm-v2", Namespace: "default"},
		Spec:       v1beta1.AgentReleaseSpec{ManagedAgentRef: "crm", Version: "2.0.0"},
	}
	c := newMaHandlerClient(t, aeReleaseFixture(), canary)
	h := newAeHandler(c)

	rec := httptest.NewRecorder()
	h.Create(rec, aeRequest(t, http.MethodPost, "/api/v1/agent-endpoints",
		`{"name":"prod","releaseRef":"crm-v1","canary":{"releaseRef":"crm-v2","weight":10}}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var created v1beta1.AgentEndpoint
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.Spec.Canary == nil || created.Spec.Canary.ReleaseRef != "crm-v2" || created.Spec.Canary.Weight != 10 {
		t.Errorf("canary = %+v", created.Spec.Canary)
	}
}

func TestAgentEndpointHandler_GetListDelete(t *testing.T) {
	ep := &v1beta1.AgentEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "default"},
		Spec:       v1beta1.AgentEndpointSpec{ReleaseRef: "crm-v1", Host: "api.example.com"},
	}
	c := newMaHandlerClient(t, aeReleaseFixture(), ep)
	h := newAeHandler(c)

	rec := httptest.NewRecorder()
	h.Get(rec, aeRequest(t, http.MethodGet, "/api/v1/agent-endpoints/prod", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("get = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.Get(rec, aeRequest(t, http.MethodGet, "/api/v1/agent-endpoints/ghost", ""))
	if rec.Code != http.StatusNotFound {
		t.Errorf("get ghost = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.List(rec, aeRequest(t, http.MethodGet, "/api/v1/agent-endpoints", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d", rec.Code)
	}
	var payload struct {
		Items []v1beta1.AgentEndpoint `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.Items) != 1 {
		t.Errorf("items = %d, want 1", len(payload.Items))
	}

	rec = httptest.NewRecorder()
	h.Delete(rec, aeRequest(t, http.MethodDelete, "/api/v1/agent-endpoints/prod", ""))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d", rec.Code)
	}
	var gone v1beta1.AgentEndpoint
	if err := c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "prod"}, &gone); err == nil {
		t.Error("endpoint still present after delete")
	}
}
