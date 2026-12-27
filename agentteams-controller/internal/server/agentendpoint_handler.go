package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	audit "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AgentEndpointHandler serves /api/v1/agent-endpoints (AgentCore Endpoint
// 管理 parity): CRUD over AgentEndpoint CRs. Writes validate that
// spec.releaseRef (and the canary ref, when weighted) resolves through the
// direct reader; the reconciler owns the actual release switch, including
// the release-blocked freeze.
type AgentEndpointHandler struct {
	client         client.Client
	apiReader      client.Reader
	namespace      string
	audit          *audit.Client
	ControllerName string // stamped on create; set by wiring after construction
}

// NewAgentEndpointHandler builds an AgentEndpointHandler. apiReader may be
// nil (falls back to the cached client).
func NewAgentEndpointHandler(c client.Client, apiReader client.Reader, namespace string, auditClient *audit.Client) *AgentEndpointHandler {
	if apiReader == nil {
		apiReader = c
	}
	return &AgentEndpointHandler{
		client:    c,
		apiReader: apiReader,
		namespace: namespace,
		audit:     auditClient,
	}
}

// agentEndpointBody accepts the flat spec form plus optional
// name/metadata.name, or the {"spec": {...}} wrapper.
type agentEndpointBody struct {
	Name     string                     `json:"name"`
	Metadata *metav1.ObjectMeta         `json:"metadata,omitempty"`
	Spec     *v1beta1.AgentEndpointSpec `json:"spec,omitempty"`

	ReleaseRef  string                       `json:"releaseRef"`
	Canary      *v1beta1.AgentEndpointCanary `json:"canary"`
	Host        string                       `json:"host"`
	RequireAuth *bool                        `json:"requireAuth"`
}

func decodeAgentEndpointBody(w http.ResponseWriter, r *http.Request) (agentEndpointBody, error) {
	var body agentEndpointBody
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&body); err != nil {
		return body, err
	}
	return body, nil
}

func (b agentEndpointBody) effectiveSpec() v1beta1.AgentEndpointSpec {
	if b.Spec != nil && b.Spec.ReleaseRef != "" {
		return *b.Spec
	}
	return v1beta1.AgentEndpointSpec{
		ReleaseRef:  b.ReleaseRef,
		Canary:      b.Canary,
		Host:        b.Host,
		RequireAuth: b.RequireAuth,
	}
}

func (b agentEndpointBody) explicitName() string {
	if b.Name != "" {
		return b.Name
	}
	if b.Metadata != nil {
		return b.Metadata.Name
	}
	return ""
}

// validateAgentEndpointSpec resolves every release reference through the
// DIRECT reader. Deliberately simple on the blocked annotation: a request
// may carry any annotation value; the reconciler enforces the freeze.
func (h *AgentEndpointHandler) validateAgentEndpointSpec(ctx context.Context, spec *v1beta1.AgentEndpointSpec) error {
	if strings.TrimSpace(spec.ReleaseRef) == "" {
		return fmt.Errorf("spec.releaseRef is required")
	}
	if err := h.resolveRelease(ctx, spec.ReleaseRef); err != nil {
		return err
	}
	if spec.Host != "" {
		if errs := validation.IsDNS1123Subdomain(spec.Host); len(errs) > 0 {
			return fmt.Errorf("spec.host %q is not a valid DNS name: %s", spec.Host, strings.Join(errs, "; "))
		}
	}
	if spec.Canary != nil {
		if strings.TrimSpace(spec.Canary.ReleaseRef) == "" {
			return fmt.Errorf("spec.canary.releaseRef is required when canary is set")
		}
		if spec.Canary.Weight < 0 || spec.Canary.Weight > 100 {
			return fmt.Errorf("spec.canary.weight must be between 0 and 100")
		}
		if spec.Canary.Weight > 0 {
			if err := h.resolveRelease(ctx, spec.Canary.ReleaseRef); err != nil {
				return fmt.Errorf("canary: %w", err)
			}
		}
	}
	return nil
}

func (h *AgentEndpointHandler) resolveRelease(ctx context.Context, name string) error {
	var rel v1beta1.AgentRelease
	if err := h.apiReader.Get(ctx, types.NamespacedName{Namespace: h.namespace, Name: name}, &rel); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("referenced AgentRelease %q not found", name)
		}
		return fmt.Errorf("resolve AgentRelease %q: %w", name, err)
	}
	return nil
}

func (h *AgentEndpointHandler) recordAudit(ctx context.Context, action, target string) {
	if h.audit == nil {
		return
	}
	who, role := enterpriseCaller(ctx)
	h.audit.Record(ctx, audit.Event{Who: who, Role: role, Target: target, Action: action})
}

// List handles GET /api/v1/agent-endpoints → {"items": [...]}.
func (h *AgentEndpointHandler) List(w http.ResponseWriter, r *http.Request) {
	if !enterpriseListAllowed(w, r) {
		return
	}

	var list v1beta1.AgentEndpointList
	options := []client.ListOption{client.InNamespace(h.namespace)}
	if h.ControllerName != "" {
		options = append(options, client.MatchingLabels{v1beta1.LabelController: h.ControllerName})
	}
	if err := h.client.List(r.Context(), &list, options...); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "list agent endpoints: "+err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"items": list.Items})
}

// Create handles POST /api/v1/agent-endpoints. Generated name (when the
// caller supplies none): "<releaseRef>-endpoint" slugged to RFC1123.
func (h *AgentEndpointHandler) Create(w http.ResponseWriter, r *http.Request) {
	body, err := decodeAgentEndpointBody(w, r)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	spec := body.effectiveSpec()
	if err := h.validateAgentEndpointSpec(r.Context(), &spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	generated := ""
	if body.explicitName() == "" {
		generated = spec.ReleaseRef + "-endpoint"
	}
	name, err := resolveEnterpriseName(body.explicitName(), generated)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	existing := &v1beta1.AgentEndpoint{}
	if err := h.apiReader.Get(r.Context(), types.NamespacedName{Namespace: h.namespace, Name: name}, existing); err == nil {
		httputil.WriteError(w, http.StatusConflict, fmt.Sprintf("agent endpoint %q already exists", name))
		return
	} else if !apierrors.IsNotFound(err) {
		httputil.WriteError(w, http.StatusInternalServerError, "check existing agent endpoint: "+err.Error())
		return
	}

	ep := &v1beta1.AgentEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.namespace},
		Spec:       spec,
	}
	if h.ControllerName != "" {
		ep.Labels = map[string]string{v1beta1.LabelController: h.ControllerName}
	}
	if err := h.client.Create(r.Context(), ep); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "create agent endpoint: "+err.Error())
		return
	}
	h.recordAudit(r.Context(), "agent_endpoint.create", name)
	httputil.WriteJSON(w, http.StatusCreated, ep)
}

// Get handles GET /api/v1/agent-endpoints/{name}.
func (h *AgentEndpointHandler) Get(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var ep v1beta1.AgentEndpoint
	if err := h.client.Get(r.Context(), types.NamespacedName{Namespace: h.namespace, Name: name}, &ep); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent endpoint %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "get agent endpoint: "+err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, &ep)
}

// Update handles PUT /api/v1/agent-endpoints/{name}: replaces the spec after
// reference validation. The release-blocked freeze is the reconciler's job
// — the handler passes annotation changes through.
func (h *AgentEndpointHandler) Update(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var ep v1beta1.AgentEndpoint
	if err := h.client.Get(r.Context(), types.NamespacedName{Namespace: h.namespace, Name: name}, &ep); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent endpoint %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "get agent endpoint: "+err.Error())
		return
	}
	body, err := decodeAgentEndpointBody(w, r)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	spec := body.effectiveSpec()
	if err := h.validateAgentEndpointSpec(r.Context(), &spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	ep.Spec = spec
	if err := h.client.Update(r.Context(), &ep); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "update agent endpoint: "+err.Error())
		return
	}
	h.recordAudit(r.Context(), "agent_endpoint.update", name)
	httputil.WriteJSON(w, http.StatusOK, &ep)
}

// Delete handles DELETE /api/v1/agent-endpoints/{name}. Gateway cleanup of
// routes/consumers is a reconciler concern; v1 leaves stale-gateway cleanup
// best-effort on the next ensure cycle.
func (h *AgentEndpointHandler) Delete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var ep v1beta1.AgentEndpoint
	if err := h.client.Get(r.Context(), types.NamespacedName{Namespace: h.namespace, Name: name}, &ep); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent endpoint %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "get agent endpoint: "+err.Error())
		return
	}
	if err := h.client.Delete(r.Context(), &ep); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "delete agent endpoint: "+err.Error())
		return
	}
	h.recordAudit(r.Context(), "agent_endpoint.delete", name)
	w.WriteHeader(http.StatusNoContent)
}
