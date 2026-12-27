// AgentImage REST API (design doc §6): CRUD over AgentImage CRs. Writes are
// validated against the build inputs (git URL, push image, dockerconfig
// Secret existence) so a malformed CR never reaches the reconciler, and every
// write records an audit event. Status is read through the plain GET (the
// whole object, like the other resource handlers).
package server

import (
	"encoding/json"
	"fmt"
	"net/http"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	audit "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// defaultAgentImageTag is applied when spec.push.tag is empty.
const defaultAgentImageTag = "latest"

// AgentImageHandler serves /api/v1/agent-images.
type AgentImageHandler struct {
	client      client.Client
	apiReader   client.Reader
	namespace   string
	auditClient *audit.Client
	caller      func(*http.Request) string
}

// NewAgentImageHandler builds the handler. apiReader may be nil (falls back
// to c). auditClient may be nil (audit skipped). The optional trailing caller
// function extracts the audit "who"; the default resolves the authenticated
// caller identity from the request context.
func NewAgentImageHandler(c client.Client, apiReader client.Reader, namespace string, auditClient *audit.Client, caller ...func(*http.Request) string) *AgentImageHandler {
	if apiReader == nil {
		apiReader = c
	}
	h := &AgentImageHandler{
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

func (h *AgentImageHandler) recordAudit(r *http.Request, action, target, detail string) {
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

// validateSpec checks the build inputs that must hold before the CR reaches
// the reconciler: git URL and push image are structural; the dockerconfig
// Secret must exist (read existence-only via the uncached APIReader — Secret
// material is never read or logged).
func (h *AgentImageHandler) validateSpec(w http.ResponseWriter, r *http.Request, spec *v1beta1.AgentImageSpec) bool {
	if spec.Source.Git.URL == "" {
		httputil.WriteError(w, http.StatusBadRequest, "spec.source.git.url is required")
		return false
	}
	if spec.Push.Image == "" {
		httputil.WriteError(w, http.StatusBadRequest, "spec.push.image is required")
		return false
	}
	if spec.Push.SecretRef.Name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "spec.push.secretRef.name is required")
		return false
	}
	if spec.Push.SecretRef.Namespace != "" && spec.Push.SecretRef.Namespace != h.namespace {
		// The build Job mounts the Secret by name in the CR's namespace; a
		// cross-namespace reference would pass validation here and then
		// hang the build pod in CreateContainerConfigError.
		httputil.WriteError(w, http.StatusBadRequest,
			fmt.Sprintf("spec.push.secretRef.namespace must be %q (build Jobs mount Secrets from the CR's namespace)", h.namespace))
		return false
	}
	secretNS := spec.Push.SecretRef.Namespace
	if secretNS == "" {
		secretNS = h.namespace
	}
	var secret corev1.Secret
	err := h.apiReader.Get(r.Context(), types.NamespacedName{Name: spec.Push.SecretRef.Name, Namespace: secretNS}, &secret)
	if apierrors.IsNotFound(err) {
		httputil.WriteError(w, http.StatusNotFound,
			fmt.Sprintf("push.secretRef secret %q not found in namespace %q; create it before the AgentImage", spec.Push.SecretRef.Name, secretNS))
		return false
	}
	if err != nil {
		writeK8sError(w, "get dockerconfig secret", err)
		return false
	}
	return true
}

// List handles GET /api/v1/agent-images.
func (h *AgentImageHandler) List(w http.ResponseWriter, r *http.Request) {
	if !enterpriseListAllowed(w, r) {
		return
	}

	var list v1beta1.AgentImageList
	if err := h.client.List(r.Context(), &list, client.InNamespace(h.namespace)); err != nil {
		writeK8sError(w, "list agent-images", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, list)
}

// Get handles GET /api/v1/agent-images/{name} (spec + status).
func (h *AgentImageHandler) Get(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var cr v1beta1.AgentImage
	if err := h.client.Get(r.Context(), types.NamespacedName{Name: name, Namespace: h.namespace}, &cr); err != nil {
		writeK8sError(w, "get agent-image", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, cr)
}

// Create handles POST /api/v1/agent-images. The push tag defaults to
// "latest"; the response carries the stored object.
func (h *AgentImageHandler) Create(w http.ResponseWriter, r *http.Request) {
	var cr v1beta1.AgentImage
	if err := json.NewDecoder(r.Body).Decode(&cr); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "decode request body: "+err.Error())
		return
	}
	if cr.Name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "metadata.name is required")
		return
	}
	if cr.Spec.Push.Tag == "" {
		cr.Spec.Push.Tag = defaultAgentImageTag
	}
	if !h.validateSpec(w, r, &cr.Spec) {
		return
	}
	cr.Namespace = h.namespace
	cr.ResourceVersion = ""
	cr.UID = ""
	if err := h.client.Create(r.Context(), &cr); err != nil {
		writeK8sError(w, "create agent-image", err)
		return
	}
	h.recordAudit(r, "agent_image.create", cr.Name,
		fmt.Sprintf("source=%s push=%s:%s", cr.Spec.Source.Git.URL, cr.Spec.Push.Image, cr.Spec.Push.Tag))
	httputil.WriteJSON(w, http.StatusCreated, cr)
}

// Update handles PUT /api/v1/agent-images/{name}. Spec replacement, like the
// other resource handlers; status is reconciler-owned and never written here.
func (h *AgentImageHandler) Update(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body v1beta1.AgentImage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "decode request body: "+err.Error())
		return
	}
	if body.Spec.Push.Tag == "" {
		body.Spec.Push.Tag = defaultAgentImageTag
	}
	if !h.validateSpec(w, r, &body.Spec) {
		return
	}
	var existing v1beta1.AgentImage
	if err := h.client.Get(r.Context(), types.NamespacedName{Name: name, Namespace: h.namespace}, &existing); err != nil {
		writeK8sError(w, "get agent-image", err)
		return
	}
	existing.Spec = body.Spec
	if err := h.client.Update(r.Context(), &existing); err != nil {
		writeK8sError(w, "update agent-image", err)
		return
	}
	h.recordAudit(r, "agent_image.update", name,
		fmt.Sprintf("source=%s push=%s:%s", existing.Spec.Source.Git.URL, existing.Spec.Push.Image, existing.Spec.Push.Tag))
	httputil.WriteJSON(w, http.StatusOK, existing)
}

// Delete handles DELETE /api/v1/agent-images/{name}.
func (h *AgentImageHandler) Delete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var cr v1beta1.AgentImage
	if err := h.client.Get(r.Context(), types.NamespacedName{Name: name, Namespace: h.namespace}, &cr); err != nil {
		writeK8sError(w, "get agent-image", err)
		return
	}
	if err := h.client.Delete(r.Context(), &cr); err != nil {
		writeK8sError(w, "delete agent-image", err)
		return
	}
	h.recordAudit(r, "agent_image.delete", name, "agent image deleted")
	httputil.WriteJSON(w, http.StatusOK, map[string]string{"deleted": name})
}
