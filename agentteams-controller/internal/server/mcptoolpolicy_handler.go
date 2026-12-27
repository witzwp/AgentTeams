// MCP tool-policy REST API (design doc §5). The handler is CRUD over
// MCPToolPolicy CRs plus the /evaluate endpoint, which is the runtime
// enforcement hook for the gateway: the gateway (or any admission proxy)
// POSTs the prospective call here and gets back the shared ToolDecision.
package server

import (
	"encoding/json"
	"fmt"
	"net/http"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	audit "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// MCPToolPolicyHandler serves /api/v1/mcp-tool-policies.
type MCPToolPolicyHandler struct {
	client      client.Client
	apiReader   client.Reader
	namespace   string
	auditClient *audit.Client
	caller      func(*http.Request) string
}

// NewMCPToolPolicyHandler builds the handler. apiReader may be nil (falls
// back to c). auditClient may be nil (audit events are skipped). The
// optional trailing caller function extracts the audit "who" from a request;
// the default resolves the authenticated caller identity from the request
// context.
func NewMCPToolPolicyHandler(c client.Client, apiReader client.Reader, namespace string, auditClient *audit.Client, caller ...func(*http.Request) string) *MCPToolPolicyHandler {
	if apiReader == nil {
		apiReader = c
	}
	h := &MCPToolPolicyHandler{
		client:      c,
		apiReader:   apiReader,
		namespace:   namespace,
		auditClient: auditClient,
		caller: func(r *http.Request) string {
			if caller := authpkg.CallerFromContext(r.Context()); caller != nil && caller.Username != "" {
				return caller.Username
			}
			return "anonymous"
		},
	}
	if len(caller) > 0 && caller[0] != nil {
		h.caller = caller[0]
	}
	return h
}

func validPolicySubjectKind(kind string) bool {
	switch kind {
	case v1beta1.MCPToolPolicySubjectWorker, v1beta1.MCPToolPolicySubjectTeam, v1beta1.MCPToolPolicySubjectManagedAgent:
		return true
	}
	return false
}

func (h *MCPToolPolicyHandler) recordAudit(r *http.Request, action, target, detail string) {
	if h.auditClient == nil {
		return
	}
	h.auditClient.Record(r.Context(), audit.Event{
		Who:    h.caller(r),
		Role:   "manager",
		Action: action,
		Target: target,
		Detail: detail,
	})
}

// List handles GET /api/v1/mcp-tool-policies.
func (h *MCPToolPolicyHandler) List(w http.ResponseWriter, r *http.Request) {
	if !enterpriseListAllowed(w, r) {
		return
	}

	var list v1beta1.MCPToolPolicyList
	if err := h.client.List(r.Context(), &list, client.InNamespace(h.namespace)); err != nil {
		writeK8sError(w, "list mcp-tool-policies", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, list)
}

// Get handles GET /api/v1/mcp-tool-policies/{name}.
func (h *MCPToolPolicyHandler) Get(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var policy v1beta1.MCPToolPolicy
	if err := h.client.Get(r.Context(), types.NamespacedName{Name: name, Namespace: h.namespace}, &policy); err != nil {
		writeK8sError(w, "get mcp-tool-policy", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, policy)
}

// Create handles POST /api/v1/mcp-tool-policies.
func (h *MCPToolPolicyHandler) Create(w http.ResponseWriter, r *http.Request) {
	var policy v1beta1.MCPToolPolicy
	if err := json.NewDecoder(r.Body).Decode(&policy); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "decode request body: "+err.Error())
		return
	}
	if policy.Name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "metadata.name is required")
		return
	}
	if !validPolicySubjectKind(policy.Spec.Subject.Kind) {
		httputil.WriteError(w, http.StatusBadRequest, fmt.Sprintf("spec.subject.kind must be one of Worker|Team|ManagedAgent, got %q", policy.Spec.Subject.Kind))
		return
	}
	if policy.Spec.Subject.Name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "spec.subject.name is required")
		return
	}
	if policy.Spec.Server == "" {
		httputil.WriteError(w, http.StatusBadRequest, "spec.server is required")
		return
	}
	policy.Namespace = h.namespace
	policy.ResourceVersion = ""
	policy.UID = ""
	if err := h.client.Create(r.Context(), &policy); err != nil {
		writeK8sError(w, "create mcp-tool-policy", err)
		return
	}
	h.recordAudit(r, "mcp_tool_policy.create", policy.Name, fmt.Sprintf("subject=%s/%s server=%s allow=%d deny=%d", policy.Spec.Subject.Kind, policy.Spec.Subject.Name, policy.Spec.Server, len(policy.Spec.Allow), len(policy.Spec.Deny)))
	httputil.WriteJSON(w, http.StatusCreated, policy)
}

// Update handles PUT /api/v1/mcp-tool-policies/{name}.
func (h *MCPToolPolicyHandler) Update(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var policy v1beta1.MCPToolPolicy
	if err := json.NewDecoder(r.Body).Decode(&policy); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "decode request body: "+err.Error())
		return
	}
	if !validPolicySubjectKind(policy.Spec.Subject.Kind) {
		httputil.WriteError(w, http.StatusBadRequest, fmt.Sprintf("spec.subject.kind must be one of Worker|Team|ManagedAgent, got %q", policy.Spec.Subject.Kind))
		return
	}
	if policy.Spec.Subject.Name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "spec.subject.name is required")
		return
	}
	if policy.Spec.Server == "" {
		httputil.WriteError(w, http.StatusBadRequest, "spec.server is required")
		return
	}
	var existing v1beta1.MCPToolPolicy
	if err := h.client.Get(r.Context(), types.NamespacedName{Name: name, Namespace: h.namespace}, &existing); err != nil {
		writeK8sError(w, "get mcp-tool-policy", err)
		return
	}
	existing.Spec = policy.Spec
	if err := h.client.Update(r.Context(), &existing); err != nil {
		writeK8sError(w, "update mcp-tool-policy", err)
		return
	}
	h.recordAudit(r, "mcp_tool_policy.update", name, fmt.Sprintf("subject=%s/%s server=%s allow=%d deny=%d", existing.Spec.Subject.Kind, existing.Spec.Subject.Name, existing.Spec.Server, len(existing.Spec.Allow), len(existing.Spec.Deny)))
	httputil.WriteJSON(w, http.StatusOK, existing)
}

// Delete handles DELETE /api/v1/mcp-tool-policies/{name}.
func (h *MCPToolPolicyHandler) Delete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var policy v1beta1.MCPToolPolicy
	if err := h.client.Get(r.Context(), types.NamespacedName{Name: name, Namespace: h.namespace}, &policy); err != nil {
		writeK8sError(w, "get mcp-tool-policy", err)
		return
	}
	if err := h.client.Delete(r.Context(), &policy); err != nil {
		writeK8sError(w, "delete mcp-tool-policy", err)
		return
	}
	h.recordAudit(r, "mcp_tool_policy.delete", name, "policy deleted")
	httputil.WriteJSON(w, http.StatusOK, map[string]string{"deleted": name})
}

// EvaluateRequest is the POST body for the evaluate endpoint.
type EvaluateRequest struct {
	SubjectKind string `json:"subjectKind"`
	SubjectName string `json:"subjectName"`
	Team        string `json:"team,omitempty"`
	Server      string `json:"server"`
	Tool        string `json:"tool"`
}

// Evaluate handles POST /api/v1/mcp-tool-policies/evaluate: the runtime
// enforcement hook. It loads every policy in the namespace, computes the
// shared decision, records the audit event, and best-effort bumps the
// matched policy's evaluatedCalls/blockedCalls counters. Status-counter
// failures are logged, never propagated (guardrail: an audit/status outage
// must not break the evaluated call).
func (h *MCPToolPolicyHandler) Evaluate(w http.ResponseWriter, r *http.Request) {
	var req EvaluateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "decode request body: "+err.Error())
		return
	}
	if req.Server == "" || req.Tool == "" {
		httputil.WriteError(w, http.StatusBadRequest, "server and tool are required")
		return
	}

	var list v1beta1.MCPToolPolicyList
	if err := h.client.List(r.Context(), &list, client.InNamespace(h.namespace)); err != nil {
		writeK8sError(w, "list mcp-tool-policies", err)
		return
	}
	decision := gateway.EvaluateToolAccessWithTeam(list.Items, req.SubjectKind, req.SubjectName, req.Team, req.Server, req.Tool)

	if h.auditClient != nil {
		h.auditClient.Record(r.Context(), audit.Event{
			Who:    h.caller(r),
			Role:   "manager",
			Action: "mcp_tool.evaluate",
			Target: req.Server + "/" + req.Tool,
			Detail: fmt.Sprintf("subject=%s/%s team=%s allowed=%t enforced=%t policy=%s reason=%s",
				req.SubjectKind, req.SubjectName, req.Team, decision.Allowed, decision.Enforced, decision.MatchedPolicy, decision.Reason),
		})
	}

	if decision.MatchedPolicy != "" {
		h.bumpCounters(r, decision)
	}

	httputil.WriteJSON(w, http.StatusOK, decision)
}

// bumpCounters best-effort increments the matched policy's status counters.
// The write is retried on conflict and capped at one pass; failures log and
// stop — counters are observability, never enforcement.
func (h *MCPToolPolicyHandler) bumpCounters(r *http.Request, decision gateway.ToolDecision) {
	ctx := r.Context()
	logger := log.FromContext(ctx)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var policy v1beta1.MCPToolPolicy
		if err := h.apiReader.Get(ctx, types.NamespacedName{Name: decision.MatchedPolicy, Namespace: h.namespace}, &policy); err != nil {
			if apierrors.IsNotFound(err) {
				return nil // policy deleted between list and counter update
			}
			return err
		}
		policy.Status.EvaluatedCalls++
		if !decision.Allowed {
			policy.Status.BlockedCalls++
		}
		return h.client.Status().Update(ctx, &policy)
	})
	if err != nil {
		logger.Error(err, "mcp-tool-policy: counter update failed (observability only)", "policy", decision.MatchedPolicy)
	}
}
