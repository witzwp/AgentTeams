package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	audit "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ManagedAgentHandler serves /api/v1/managed-agents (AgentCore 远程纳管
// Agent parity): CRUD over ManagedAgent CRs. The handler validates specs,
// generates RFC1123 names, stamps the controller-ownership label, and
// records an audit event for every mutation. All heavy lifting (identity
// provisioning, gateway routes, health probes) belongs to the reconciler.
type ManagedAgentHandler struct {
	client    client.Client
	apiReader client.Reader
	namespace string
	audit     *audit.Client

	// ControllerName stamps agentteams.io/controller on create so the CR
	// lands inside this controller instance's informer cache scope. Set by
	// wiring after construction (embedded mode leaves it empty).
	ControllerName string
}

// NewManagedAgentHandler builds a ManagedAgentHandler. apiReader may be nil
// (falls back to the cached client). Identity provisioning, gateway routes
// and health probes belong to the reconciler, not the HTTP layer.
func NewManagedAgentHandler(c client.Client, apiReader client.Reader, namespace string, auditClient *audit.Client) *ManagedAgentHandler {
	if apiReader == nil {
		apiReader = c
	}
	return &ManagedAgentHandler{
		client:    c,
		apiReader: apiReader,
		namespace: namespace,
		audit:     auditClient,
	}
}

// managedAgentBody accepts both the flat spec form (the body IS the spec,
// plus an optional name/metadata.name) and the {"spec": {...}} wrapper.
type managedAgentBody struct {
	Name     string                `json:"name"`
	Metadata *metav1.ObjectMeta    `json:"metadata,omitempty"`
	Spec     *ManagedAgentSpecWire `json:"spec,omitempty"`

	// Flat (promoted) spec fields.
	DisplayName  string                           `json:"displayName"`
	Endpoint     string                           `json:"endpoint"`
	Protocol     string                           `json:"protocol"`
	Auth         string                           `json:"auth"`
	TeamRef      string                           `json:"teamRef"`
	Capabilities []string                         `json:"capabilities"`
	HealthCheck  *v1beta1.ManagedAgentHealthCheck `json:"healthCheck"`
	Enabled      *bool                            `json:"enabled"`
}

// ManagedAgentSpecWire mirrors v1beta1.ManagedAgentSpec for decoding; kept
// separate so the wire format can evolve independently of the CRD type.
type ManagedAgentSpecWire = v1beta1.ManagedAgentSpec

func decodeManagedAgentBody(w http.ResponseWriter, r *http.Request) (managedAgentBody, error) {
	var body managedAgentBody
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		return body, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return body, nil
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return body, err
	}
	return body, nil
}

// effectiveSpec prefers the {"spec": ...} wrapper when present; otherwise
// the flat promoted fields form the spec.
func (b managedAgentBody) effectiveSpec() v1beta1.ManagedAgentSpec {
	if b.Spec != nil && b.Spec.Endpoint != "" {
		return *b.Spec
	}
	return v1beta1.ManagedAgentSpec{
		DisplayName:  b.DisplayName,
		Endpoint:     b.Endpoint,
		Protocol:     b.Protocol,
		Auth:         b.Auth,
		TeamRef:      b.TeamRef,
		Capabilities: b.Capabilities,
		HealthCheck:  b.HealthCheck,
		Enabled:      b.Enabled,
	}
}

func (b managedAgentBody) explicitName() string {
	if b.Name != "" {
		return b.Name
	}
	if b.Metadata != nil {
		return b.Metadata.Name
	}
	return ""
}

// validateManagedAgentSpec enforces the create/update contract: endpoint
// required and URL-shaped, protocol/auth within their enums.
func validateManagedAgentSpec(spec *v1beta1.ManagedAgentSpec) error {
	endpoint := strings.TrimSpace(spec.Endpoint)
	if endpoint == "" {
		return fmt.Errorf("spec.endpoint is required")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("spec.endpoint %q is not a valid URL with a host", endpoint)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("spec.endpoint %q: scheme must be http or https", endpoint)
	}
	switch spec.Protocol {
	case "", v1beta1.ManagedAgentProtocolHTTP, v1beta1.ManagedAgentProtocolMCP, v1beta1.ManagedAgentProtocolMatrix:
	default:
		return fmt.Errorf("spec.protocol %q is invalid: must be one of http, mcp, matrix", spec.Protocol)
	}
	switch spec.Auth {
	case "", v1beta1.ManagedAgentAuthPlatformConsumer, v1beta1.ManagedAgentAuthNone:
	default:
		return fmt.Errorf("spec.auth %q is invalid: must be one of platform-consumer, none", spec.Auth)
	}
	return nil
}

// enterpriseSlug converts a free-form display name into a lowercase RFC1123
// label: non [a-z0-9] runs collapse to '-', trimmed to 63 chars.
func enterpriseSlug(s string) string {
	var sb strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash && sb.Len() > 0 {
			sb.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(sb.String(), "-")
	if len(out) > 63 {
		out = strings.Trim(out[:63], "-")
	}
	return out
}

// resolveEnterpriseName picks the caller-supplied name or generates one from
// the display name, then enforces RFC1123.
func resolveEnterpriseName(explicit, displayName string) (string, error) {
	name := explicit
	if name == "" {
		name = enterpriseSlug(displayName)
	}
	if name == "" {
		return "", fmt.Errorf("name is required: pass metadata.name (or %q) when displayName cannot produce one", "name")
	}
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return "", fmt.Errorf("name %q is not a valid RFC1123 label: %s", name, strings.Join(errs, "; "))
	}
	return name, nil
}

// auditEnterprise records one mutation event. Audit failures never break
// the mutating operation (the audit client degrades to logging).
func (h *ManagedAgentHandler) auditEvent(ctx context.Context, action, target string) {
	if h.audit == nil {
		return
	}
	who, role := enterpriseCaller(ctx)
	h.audit.Record(ctx, audit.Event{
		Who:    who,
		Role:   role,
		Target: target,
		Action: action,
	})
}

// enterpriseCaller resolves the authenticated identity for audit events;
// direct invocations (tests, internal callers) resolve to "api".
func enterpriseCaller(ctx context.Context) (who, role string) {
	caller := authpkg.CallerFromContext(ctx)
	if caller == nil {
		return "api", "api"
	}
	return caller.Username, caller.Role
}

// List handles GET /api/v1/managed-agents → {"items": [...]}.
func (h *ManagedAgentHandler) List(w http.ResponseWriter, r *http.Request) {
	if !enterpriseListAllowed(w, r) {
		return
	}

	var list v1beta1.ManagedAgentList
	options := []client.ListOption{client.InNamespace(h.namespace)}
	if h.ControllerName != "" {
		options = append(options, client.MatchingLabels{v1beta1.LabelController: h.ControllerName})
	}
	if err := h.client.List(r.Context(), &list, options...); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "list managed agents: "+err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"items": list.Items})
}

// Create handles POST /api/v1/managed-agents. Body: the spec (flat or under
// "spec") plus an optional name/metadata.name; otherwise the name is
// generated from displayName.
func (h *ManagedAgentHandler) Create(w http.ResponseWriter, r *http.Request) {
	body, err := decodeManagedAgentBody(w, r)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	spec := body.effectiveSpec()
	if err := validateManagedAgentSpec(&spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	name, err := resolveEnterpriseName(body.explicitName(), spec.DisplayName)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	existing := &v1beta1.ManagedAgent{}
	if err := h.apiReader.Get(r.Context(), types.NamespacedName{Namespace: h.namespace, Name: name}, existing); err == nil {
		httputil.WriteError(w, http.StatusConflict, fmt.Sprintf("managed agent %q already exists", name))
		return
	} else if !apierrors.IsNotFound(err) {
		httputil.WriteError(w, http.StatusInternalServerError, "check existing managed agent: "+err.Error())
		return
	}

	ma := &v1beta1.ManagedAgent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.namespace},
		Spec:       spec,
	}
	if h.ControllerName != "" {
		ma.Labels = map[string]string{v1beta1.LabelController: h.ControllerName}
	}
	if err := h.client.Create(r.Context(), ma); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "create managed agent: "+err.Error())
		return
	}
	h.auditEvent(r.Context(), "managed_agent.create", name)
	httputil.WriteJSON(w, http.StatusCreated, ma)
}

// Get handles GET /api/v1/managed-agents/{name}.
func (h *ManagedAgentHandler) Get(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var ma v1beta1.ManagedAgent
	if err := h.client.Get(r.Context(), types.NamespacedName{Namespace: h.namespace, Name: name}, &ma); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("managed agent %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "get managed agent: "+err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, &ma)
}

// Update handles PUT /api/v1/managed-agents/{name}: replaces the spec after
// the same validation as create. The status subresource is untouched.
func (h *ManagedAgentHandler) Update(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var ma v1beta1.ManagedAgent
	if err := h.client.Get(r.Context(), types.NamespacedName{Namespace: h.namespace, Name: name}, &ma); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("managed agent %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "get managed agent: "+err.Error())
		return
	}
	body, err := decodeManagedAgentBody(w, r)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	spec := body.effectiveSpec()
	if err := validateManagedAgentSpec(&spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	ma.Spec = spec
	if err := h.client.Update(r.Context(), &ma); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "update managed agent: "+err.Error())
		return
	}
	h.auditEvent(r.Context(), "managed_agent.update", name)
	httputil.WriteJSON(w, http.StatusOK, &ma)
}

// Delete handles DELETE /api/v1/managed-agents/{name}. The reconciler's
// finalizer performs the external cleanup (gateway route/consumer, Matrix).
func (h *ManagedAgentHandler) Delete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var ma v1beta1.ManagedAgent
	if err := h.client.Get(r.Context(), types.NamespacedName{Namespace: h.namespace, Name: name}, &ma); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("managed agent %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "get managed agent: "+err.Error())
		return
	}
	if err := h.client.Delete(r.Context(), &ma); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "delete managed agent: "+err.Error())
		return
	}
	h.auditEvent(r.Context(), "managed_agent.delete", name)
	w.WriteHeader(http.StatusNoContent)
}
