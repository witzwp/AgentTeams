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
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AgentReleaseHandler serves /api/v1/agent-releases (AgentCore 生产版本
// 发布 parity): CRUD over AgentRelease CRs. The handler validates the
// exactly-one-source contract and resolves the source reference at write
// time; the reconciler snapshots the spec digest and drives the phase.
type AgentReleaseHandler struct {
	client         client.Client
	apiReader      client.Reader
	namespace      string
	audit          *audit.Client
	ControllerName string // stamped on create; set by wiring after construction
}

// NewAgentReleaseHandler builds an AgentReleaseHandler. apiReader may be nil
// (falls back to the cached client).
func NewAgentReleaseHandler(c client.Client, apiReader client.Reader, namespace string, auditClient *audit.Client) *AgentReleaseHandler {
	if apiReader == nil {
		apiReader = c
	}
	return &AgentReleaseHandler{
		client:    c,
		apiReader: apiReader,
		namespace: namespace,
		audit:     auditClient,
	}
}

// agentReleaseBody accepts the flat spec form plus optional
// name/metadata.name, or the {"spec": {...}} wrapper.
type agentReleaseBody struct {
	Name     string                    `json:"name"`
	Metadata *metav1.ObjectMeta        `json:"metadata,omitempty"`
	Spec     *v1beta1.AgentReleaseSpec `json:"spec,omitempty"`

	WorkerRef       string `json:"workerRef"`
	ManagedAgentRef string `json:"managedAgentRef"`
	Version         string `json:"version"`
	Notes           string `json:"notes"`
}

func decodeAgentReleaseBody(w http.ResponseWriter, r *http.Request) (agentReleaseBody, error) {
	var body agentReleaseBody
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&body); err != nil {
		return body, err
	}
	return body, nil
}

func (b agentReleaseBody) effectiveSpec() v1beta1.AgentReleaseSpec {
	if b.Spec != nil && (b.Spec.WorkerRef != "" || b.Spec.ManagedAgentRef != "") {
		return *b.Spec
	}
	return v1beta1.AgentReleaseSpec{
		WorkerRef:       b.WorkerRef,
		ManagedAgentRef: b.ManagedAgentRef,
		Version:         b.Version,
		Notes:           b.Notes,
	}
}

func (b agentReleaseBody) explicitName() string {
	if b.Name != "" {
		return b.Name
	}
	if b.Metadata != nil {
		return b.Metadata.Name
	}
	return ""
}

// validateAgentReleaseSpec enforces the source contract and resolves the
// referenced source through the DIRECT reader (authoritative for a create
// that just landed in the same request chain).
func (h *AgentReleaseHandler) validateAgentReleaseSpec(ctx context.Context, spec *v1beta1.AgentReleaseSpec) error {
	w, m := spec.WorkerRef, spec.ManagedAgentRef
	if (w == "") == (m == "") {
		return fmt.Errorf("exactly one of spec.workerRef / spec.managedAgentRef must be set")
	}
	if strings.TrimSpace(spec.Version) == "" {
		return fmt.Errorf("spec.version is required")
	}
	switch {
	case w != "":
		var worker v1beta1.Worker
		if err := h.apiReader.Get(ctx, types.NamespacedName{Namespace: h.namespace, Name: w}, &worker); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("referenced Worker %q not found", w)
			}
			return fmt.Errorf("resolve Worker %q: %w", w, err)
		}
	default:
		var ma v1beta1.ManagedAgent
		if err := h.apiReader.Get(ctx, types.NamespacedName{Namespace: h.namespace, Name: m}, &ma); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("referenced ManagedAgent %q not found", m)
			}
			return fmt.Errorf("resolve ManagedAgent %q: %w", m, err)
		}
	}
	return nil
}

func (h *AgentReleaseHandler) auditEvent(ctx context.Context, action, target string) {
	if h.audit == nil {
		return
	}
	who, role := enterpriseCaller(ctx)
	h.audit.Record(ctx, audit.Event{Who: who, Role: role, Target: target, Action: action})
}

// List handles GET /api/v1/agent-releases → {"items": [...]}.
func (h *AgentReleaseHandler) List(w http.ResponseWriter, r *http.Request) {
	if !enterpriseListAllowed(w, r) {
		return
	}

	var list v1beta1.AgentReleaseList
	options := []client.ListOption{client.InNamespace(h.namespace)}
	if h.ControllerName != "" {
		options = append(options, client.MatchingLabels{v1beta1.LabelController: h.ControllerName})
	}
	if err := h.client.List(r.Context(), &list, options...); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "list agent releases: "+err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"items": list.Items})
}

// Create handles POST /api/v1/agent-releases. Generated name (when the
// caller supplies none): "<source>-v<version>" slugged to RFC1123
// (e.g. worker-a + 1.2.0 → "worker-a-v1-2-0").
func (h *AgentReleaseHandler) Create(w http.ResponseWriter, r *http.Request) {
	body, err := decodeAgentReleaseBody(w, r)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	spec := body.effectiveSpec()
	if err := h.validateAgentReleaseSpec(r.Context(), &spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	generated := ""
	if body.explicitName() == "" {
		source := spec.WorkerRef
		if source == "" {
			source = spec.ManagedAgentRef
		}
		generated = source + "-v" + spec.Version
	}
	name, err := resolveEnterpriseName(body.explicitName(), generated)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	existing := &v1beta1.AgentRelease{}
	if err := h.apiReader.Get(r.Context(), types.NamespacedName{Namespace: h.namespace, Name: name}, existing); err == nil {
		httputil.WriteError(w, http.StatusConflict, fmt.Sprintf("agent release %q already exists", name))
		return
	} else if !apierrors.IsNotFound(err) {
		httputil.WriteError(w, http.StatusInternalServerError, "check existing agent release: "+err.Error())
		return
	}

	rel := &v1beta1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.namespace},
		Spec:       spec,
	}
	if h.ControllerName != "" {
		rel.Labels = map[string]string{v1beta1.LabelController: h.ControllerName}
	}
	if err := h.client.Create(r.Context(), rel); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "create agent release: "+err.Error())
		return
	}
	h.auditEvent(r.Context(), "agent_release.create", name)
	httputil.WriteJSON(w, http.StatusCreated, rel)
}

// Get handles GET /api/v1/agent-releases/{name}.
func (h *AgentReleaseHandler) Get(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var rel v1beta1.AgentRelease
	if err := h.client.Get(r.Context(), types.NamespacedName{Namespace: h.namespace, Name: name}, &rel); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent release %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "get agent release: "+err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, &rel)
}

// Update handles PUT /api/v1/agent-releases/{name}. Source refs are
// immutable (the snapshot digest anchors them); notes and version may be
// corrected while the release is still Pending.
func (h *AgentReleaseHandler) Update(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var rel v1beta1.AgentRelease
	if err := h.client.Get(r.Context(), types.NamespacedName{Namespace: h.namespace, Name: name}, &rel); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent release %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "get agent release: "+err.Error())
		return
	}
	body, err := decodeAgentReleaseBody(w, r)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	spec := body.effectiveSpec()
	if rel.Spec.WorkerRef != spec.WorkerRef || rel.Spec.ManagedAgentRef != spec.ManagedAgentRef {
		httputil.WriteError(w, http.StatusBadRequest, "spec.workerRef / spec.managedAgentRef are immutable after creation")
		return
	}
	if err := h.validateAgentReleaseSpec(r.Context(), &spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	rel.Spec = spec
	if err := h.client.Update(r.Context(), &rel); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "update agent release: "+err.Error())
		return
	}
	h.auditEvent(r.Context(), "agent_release.update", name)
	httputil.WriteJSON(w, http.StatusOK, &rel)
}

// Delete handles DELETE /api/v1/agent-releases/{name}. Deployed releases may
// be deleted — the referencing endpoint then surfaces ReleaseNotFound in
// its own status.
func (h *AgentReleaseHandler) Delete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var rel v1beta1.AgentRelease
	if err := h.client.Get(r.Context(), types.NamespacedName{Namespace: h.namespace, Name: name}, &rel); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent release %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "get agent release: "+err.Error())
		return
	}
	if err := h.client.Delete(r.Context(), &rel); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "delete agent release: "+err.Error())
		return
	}
	h.auditEvent(r.Context(), "agent_release.delete", name)
	w.WriteHeader(http.StatusNoContent)
}
