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

func arRequest(t *testing.T, method, path, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if pathName := strings.TrimPrefix(path, "/api/v1/agent-releases/"); pathName != path && pathName != "" {
		req.SetPathValue("name", pathName)
	}
	return req
}

func newArHandler(c client.Client) *AgentReleaseHandler {
	return NewAgentReleaseHandler(c, c, "default", audit.NewClient(nil))
}

func arWorkerFixture() *v1beta1.Worker {
	return &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-a", Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{Model: "qwen3-max"},
	}
}

func TestAgentReleaseHandler_CreateGeneratesName(t *testing.T) {
	c := newMaHandlerClient(t, arWorkerFixture())
	h := newArHandler(c)

	rec := httptest.NewRecorder()
	h.Create(rec, arRequest(t, http.MethodPost, "/api/v1/agent-releases",
		`{"workerRef":"worker-a","version":"1.0.0","notes":"first"}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var created v1beta1.AgentRelease
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.Name != "worker-a-v1-0-0" {
		t.Errorf("generated name = %q, want worker-a-v1-0-0", created.Name)
	}
	if created.Spec.WorkerRef != "worker-a" || created.Spec.Version != "1.0.0" {
		t.Errorf("spec = %+v", created.Spec)
	}
}

func TestAgentReleaseHandler_CreateFromManagedAgent(t *testing.T) {
	ma := &v1beta1.ManagedAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "crm", Namespace: "default"},
		Spec:       v1beta1.ManagedAgentSpec{Endpoint: "https://crm.example.com"},
	}
	c := newMaHandlerClient(t, ma)
	h := newArHandler(c)

	rec := httptest.NewRecorder()
	h.Create(rec, arRequest(t, http.MethodPost, "/api/v1/agent-releases",
		`{"managedAgentRef":"crm","version":"2.0.0"}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var created v1beta1.AgentRelease
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.Name != "crm-v2-0-0" || created.Spec.ManagedAgentRef != "crm" {
		t.Errorf("created = %+v", created)
	}
}

func TestAgentReleaseHandler_CreateValidation(t *testing.T) {
	ma := &v1beta1.ManagedAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "crm", Namespace: "default"},
		Spec:       v1beta1.ManagedAgentSpec{Endpoint: "https://crm.example.com"},
	}
	cases := map[string]string{
		"both refs set":   `{"workerRef":"worker-a","managedAgentRef":"crm","version":"1"}`,
		"no ref":          `{"version":"1"}`,
		"missing source":  `{"workerRef":"ghost","version":"1"}`,
		"missing version": `{"managedAgentRef":"crm"}`,
	}
	for label, body := range cases {
		t.Run(label, func(t *testing.T) {
			c := newMaHandlerClient(t, arWorkerFixture(), ma)
			h := newArHandler(c)
			rec := httptest.NewRecorder()
			h.Create(rec, arRequest(t, http.MethodPost, "/api/v1/agent-releases", body))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAgentReleaseHandler_SourceImmutabilityAndCRUD(t *testing.T) {
	rel := &v1beta1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-a-v1", Namespace: "default"},
		Spec:       v1beta1.AgentReleaseSpec{WorkerRef: "worker-a", Version: "1.0.0"},
	}
	c := newMaHandlerClient(t, arWorkerFixture(), rel)
	h := newArHandler(c)

	// Get.
	rec := httptest.NewRecorder()
	h.Get(rec, arRequest(t, http.MethodGet, "/api/v1/agent-releases/worker-a-v1", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("get = %d", rec.Code)
	}

	// Update notes is fine.
	rec = httptest.NewRecorder()
	h.Update(rec, arRequest(t, http.MethodPut, "/api/v1/agent-releases/worker-a-v1",
		`{"workerRef":"worker-a","version":"1.0.0","notes":"updated"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d (%s)", rec.Code, rec.Body.String())
	}

	// Changing the source ref is rejected.
	rec = httptest.NewRecorder()
	h.Update(rec, arRequest(t, http.MethodPut, "/api/v1/agent-releases/worker-a-v1",
		`{"managedAgentRef":"crm","version":"1.0.0"}`))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("source-change update = %d, want 400", rec.Code)
	}

	// Not found paths.
	rec = httptest.NewRecorder()
	h.Get(rec, arRequest(t, http.MethodGet, "/api/v1/agent-releases/ghost", ""))
	if rec.Code != http.StatusNotFound {
		t.Errorf("get ghost = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.Update(rec, arRequest(t, http.MethodPut, "/api/v1/agent-releases/ghost",
		`{"workerRef":"worker-a","version":"1"}`))
	if rec.Code != http.StatusNotFound {
		t.Errorf("update ghost = %d", rec.Code)
	}

	// Duplicate create conflicts.
	rec = httptest.NewRecorder()
	h.Create(rec, arRequest(t, http.MethodPost, "/api/v1/agent-releases",
		`{"name":"worker-a-v1","workerRef":"worker-a","version":"9"}`))
	if rec.Code != http.StatusConflict {
		t.Errorf("duplicate create = %d, want 409", rec.Code)
	}

	// Delete.
	rec = httptest.NewRecorder()
	h.Delete(rec, arRequest(t, http.MethodDelete, "/api/v1/agent-releases/worker-a-v1", ""))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d", rec.Code)
	}
	var gone v1beta1.AgentRelease
	if err := c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "worker-a-v1"}, &gone); err == nil {
		t.Error("release still present after delete")
	}
}

func TestAgentReleaseHandler_ListReturnsItems(t *testing.T) {
	rel := &v1beta1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"},
		Spec:       v1beta1.AgentReleaseSpec{WorkerRef: "worker-a", Version: "1"},
	}
	c := newMaHandlerClient(t, arWorkerFixture(), rel)
	h := newArHandler(c)

	rec := httptest.NewRecorder()
	h.List(rec, arRequest(t, http.MethodGet, "/api/v1/agent-releases", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d", rec.Code)
	}
	var payload struct {
		Items []v1beta1.AgentRelease `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.Items) != 1 || payload.Items[0].Name != "r1" {
		t.Errorf("items = %+v", payload.Items)
	}
}
