package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	audit "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// mtpPolicy is a compact MCPToolPolicy fixture for handler tests.
func mtpPolicy(name, kind, subjectName, server string, allow, deny []string, enforce *bool) *v1beta1.MCPToolPolicy {
	return &v1beta1.MCPToolPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1beta1.MCPToolPolicySpec{
			Subject: v1beta1.MCPToolPolicySubject{Kind: kind, Name: subjectName},
			Server:  server,
			Allow:   allow,
			Deny:    deny,
			Enforce: enforce,
		},
	}
}

func mtpRig(t *testing.T, objs ...client.Object) (*MCPToolPolicyHandler, client.Client) {
	t.Helper()
	scheme := newServerTestScheme(t)
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1beta1.MCPToolPolicy{}).
		WithObjects(objs...).
		Build()
	h := NewMCPToolPolicyHandler(k8sClient, k8sClient, "default", audit.NewClient(nil),
		func(r *http.Request) string { return "tester" })
	return h, k8sClient
}

func mtpRequest(t *testing.T, method, target string, body any) *http.Request {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}
	return httptest.NewRequest(method, target, reader)
}

func TestMCPToolPolicyCRUD(t *testing.T) {
	h, k8sClient := mtpRig(t)

	// Create.
	createBody := map[string]any{
		"metadata": map[string]any{"name": "w1-github"},
		"spec": map[string]any{
			"subject": map[string]any{"kind": "Worker", "name": "worker-1"},
			"server":  "github",
			"allow":   []string{"create_issue"},
			"deny":    []string{"delete_repo"},
		},
	}
	rec := httptest.NewRecorder()
	h.Create(rec, mtpRequest(t, http.MethodPost, "/api/v1/mcp-tool-policies", createBody))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created v1beta1.MCPToolPolicy
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if created.Namespace != "default" {
		t.Fatalf("create: namespace = %q, want default", created.Namespace)
	}

	// Get.
	rec = httptest.NewRecorder()
	req := mtpRequest(t, http.MethodGet, "/api/v1/mcp-tool-policies/w1-github", nil)
	req.SetPathValue("name", "w1-github")
	h.Get(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("get: status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// Get missing → 404.
	rec = httptest.NewRecorder()
	req = mtpRequest(t, http.MethodGet, "/api/v1/mcp-tool-policies/nope", nil)
	req.SetPathValue("name", "nope")
	h.Get(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get missing: status = %d, want 404", rec.Code)
	}

	// List.
	rec = httptest.NewRecorder()
	h.List(rec, mtpRequest(t, http.MethodGet, "/api/v1/mcp-tool-policies", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list: status = %d", rec.Code)
	}
	var list v1beta1.MCPToolPolicyList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("list: %d items, want 1", len(list.Items))
	}

	// Update.
	updateBody := map[string]any{
		"spec": map[string]any{
			"subject": map[string]any{"kind": "Worker", "name": "worker-1"},
			"server":  "github",
			"allow":   []string{"create_issue", "list_repos"},
		},
	}
	rec = httptest.NewRecorder()
	req = mtpRequest(t, http.MethodPut, "/api/v1/mcp-tool-policies/w1-github", updateBody)
	req.SetPathValue("name", "w1-github")
	h.Update(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var updated v1beta1.MCPToolPolicy
	if err := k8sClient.Get(t.Context(), client.ObjectKey{Name: "w1-github", Namespace: "default"}, &updated); err != nil {
		t.Fatalf("read updated policy: %v", err)
	}
	if len(updated.Spec.Allow) != 2 {
		t.Fatalf("update: allow = %v, want 2 entries", updated.Spec.Allow)
	}

	// Delete.
	rec = httptest.NewRecorder()
	req = mtpRequest(t, http.MethodDelete, "/api/v1/mcp-tool-policies/w1-github", nil)
	req.SetPathValue("name", "w1-github")
	h.Delete(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.List(rec, mtpRequest(t, http.MethodGet, "/api/v1/mcp-tool-policies", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list after delete: %v", err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("list after delete: %d items, want 0", len(list.Items))
	}
}

func TestMCPToolPolicyCreateValidation(t *testing.T) {
	h, _ := mtpRig(t)

	cases := []struct {
		name string
		body map[string]any
	}{
		{"missing name", map[string]any{"spec": map[string]any{"subject": map[string]any{"kind": "Worker", "name": "w"}, "server": "s"}}},
		{"bad subject kind", map[string]any{
			"metadata": map[string]any{"name": "p"},
			"spec":     map[string]any{"subject": map[string]any{"kind": "Human", "name": "w"}, "server": "s"},
		}},
		{"missing subject name", map[string]any{
			"metadata": map[string]any{"name": "p"},
			"spec":     map[string]any{"subject": map[string]any{"kind": "Worker", "name": ""}, "server": "s"},
		}},
		{"missing server", map[string]any{
			"metadata": map[string]any{"name": "p"},
			"spec":     map[string]any{"subject": map[string]any{"kind": "Worker", "name": "w"}, "server": ""},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.Create(rec, mtpRequest(t, http.MethodPost, "/api/v1/mcp-tool-policies", tc.body))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestMCPToolPolicyEvaluate(t *testing.T) {
	enforce := true
	h, k8sClient := mtpRig(t,
		mtpPolicy("w1", v1beta1.MCPToolPolicySubjectWorker, "worker-1", "github", []string{"create_issue"}, []string{"delete_repo"}, &enforce),
		mtpPolicy("team-a-pol", v1beta1.MCPToolPolicySubjectTeam, "team-a", "github", nil, []string{"force_push"}, &enforce),
	)

	eval := func(t *testing.T, body EvaluateRequest) gateway.ToolDecision {
		t.Helper()
		rec := httptest.NewRecorder()
		h.Evaluate(rec, mtpRequest(t, http.MethodPost, "/api/v1/mcp-tool-policies/evaluate", body))
		if rec.Code != http.StatusOK {
			t.Fatalf("evaluate: status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var decision gateway.ToolDecision
		if err := json.Unmarshal(rec.Body.Bytes(), &decision); err != nil {
			t.Fatalf("decode decision: %v", err)
		}
		return decision
	}

	// Allowed tool.
	decision := eval(t, EvaluateRequest{SubjectKind: "Worker", SubjectName: "worker-1", Server: "github", Tool: "create_issue"})
	if !decision.Allowed || decision.MatchedPolicy != "w1" || !decision.Enforced {
		t.Fatalf("decision mismatch: %+v", decision)
	}

	// Denied tool: counters bump.
	decision = eval(t, EvaluateRequest{SubjectKind: "Worker", SubjectName: "worker-1", Server: "github", Tool: "delete_repo"})
	if decision.Allowed || decision.MatchedPolicy != "w1" {
		t.Fatalf("deny decision mismatch: %+v", decision)
	}
	var pol v1beta1.MCPToolPolicy
	if err := k8sClient.Get(t.Context(), client.ObjectKey{Name: "w1", Namespace: "default"}, &pol); err != nil {
		t.Fatalf("read policy: %v", err)
	}
	if pol.Status.EvaluatedCalls != 2 || pol.Status.BlockedCalls != 1 {
		t.Fatalf("counters: evaluated=%d blocked=%d, want 2/1", pol.Status.EvaluatedCalls, pol.Status.BlockedCalls)
	}

	// Team-subject policy applies via team parameter.
	decision = eval(t, EvaluateRequest{SubjectKind: "Worker", SubjectName: "worker-9", Team: "team-a", Server: "github", Tool: "force_push"})
	if decision.Allowed || decision.MatchedPolicy != "team-a-pol" {
		t.Fatalf("team decision mismatch: %+v", decision)
	}

	// No matching policy → default allow with empty MatchedPolicy.
	decision = eval(t, EvaluateRequest{SubjectKind: "Worker", SubjectName: "worker-x", Server: "github", Tool: "anything"})
	if !decision.Allowed || decision.MatchedPolicy != "" {
		t.Fatalf("default-allow decision mismatch: %+v", decision)
	}
}

func TestMCPToolPolicyEvaluateValidation(t *testing.T) {
	h, _ := mtpRig(t)
	rec := httptest.NewRecorder()
	h.Evaluate(rec, mtpRequest(t, http.MethodPost, "/api/v1/mcp-tool-policies/evaluate", EvaluateRequest{Server: ""}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing server: status = %d, want 400", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.Evaluate(rec, mtpRequest(t, http.MethodPost, "/api/v1/mcp-tool-policies/evaluate", EvaluateRequest{Server: "s", Tool: ""}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing tool: status = %d, want 400", rec.Code)
	}
}
