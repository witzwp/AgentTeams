package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	agentPoolDefaultMinReplicas int32 = 1
	agentPoolDefaultMaxReplicas int32 = 10
)

// AgentPoolHandler serves /api/v1/agent-pools (AgentCore 自动弹性 parity):
// CRUD plus POST /api/v1/agent-pools/{name}/scale with body
// {"replicas": N}. Reads go through the API reader so freshly written state
// is visible immediately; writes use the cached client with bounded conflict
// retries.
//
// Authorization note: the route registrations wrap every method in
// RequireAuthz on the "agent-pool" kind — writes are admin/manager (L1).
type AgentPoolHandler struct {
	client    client.Client
	apiReader client.Reader
	namespace string
	audit     *audit.Client
	now       func() time.Time
}

// NewAgentPoolHandler builds an AgentPoolHandler. auditClient may be nil
// (audit skipped).
func NewAgentPoolHandler(c client.Client, apiReader client.Reader, namespace string, auditClient *audit.Client) *AgentPoolHandler {
	if apiReader == nil {
		apiReader = c
	}
	return &AgentPoolHandler{
		client:    c,
		apiReader: apiReader,
		namespace: namespace,
		audit:     auditClient,
		now:       time.Now,
	}
}

func (h *AgentPoolHandler) key(name string) types.NamespacedName {
	return types.NamespacedName{Namespace: h.namespace, Name: name}
}

func (h *AgentPoolHandler) record(r *http.Request, ev audit.Event) {
	if h.audit == nil {
		return
	}
	h.audit.Record(r.Context(), ev)
}

// List handles GET /api/v1/agent-pools.
func (h *AgentPoolHandler) List(w http.ResponseWriter, r *http.Request) {
	if !enterpriseListAllowed(w, r) {
		return
	}

	var list v1beta1.AgentPoolList
	if err := h.apiReader.List(r.Context(), &list, client.InNamespace(h.namespace)); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("list agent pools: %v", err))
		return
	}
	httputil.WriteJSON(w, http.StatusOK, list)
}

// Create handles POST /api/v1/agent-pools. The body is an AgentPool JSON
// object; spec.template is mandatory (it is a required field in the CRD).
// The reconciler materializes the member Workers and converges
// spec.size.replicas into the [minReplicas, maxReplicas] window.
func (h *AgentPoolHandler) Create(w http.ResponseWriter, r *http.Request) {
	var pool v1beta1.AgentPool
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&pool); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: expected an AgentPool JSON object: %v", err))
		return
	}
	if pool.Name == "" {
		suffix, err := randomHex(4)
		if err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "generate pool name")
			return
		}
		pool.Name = "pool-" + suffix
	}
	pool.Namespace = h.namespace
	pool.ResourceVersion = ""
	pool.UID = ""
	pool.Status = v1beta1.AgentPoolStatus{Phase: v1beta1.AgentPoolPhasePending}

	if err := h.client.Create(r.Context(), &pool); err != nil {
		if apierrors.IsAlreadyExists(err) {
			httputil.WriteError(w, http.StatusConflict, fmt.Sprintf("agent pool %q already exists", pool.Name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("create agent pool: %v", err))
		return
	}

	h.record(r, audit.Event{
		Who:    "api",
		Role:   "admin",
		Target: pool.Name,
		Action: "agent_pool.create",
		Detail: fmt.Sprintf("min=%d max=%d target=%d", agentPoolMinReplicas(&pool), agentPoolMaxReplicas(&pool), agentPoolTargetDensity(&pool)),
	})
	httputil.WriteJSON(w, http.StatusCreated, pool)
}

// Get handles GET /api/v1/agent-pools/{name}.
func (h *AgentPoolHandler) Get(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var pool v1beta1.AgentPool
	if err := h.apiReader.Get(r.Context(), h.key(name), &pool); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent pool %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("get agent pool: %v", err))
		return
	}
	httputil.WriteJSON(w, http.StatusOK, pool)
}

// Update handles PUT /api/v1/agent-pools/{name} with a full spec replacement.
func (h *AgentPoolHandler) Update(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	var body struct {
		Spec *v1beta1.AgentPoolSpec `json:"spec"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return
	}
	if body.Spec == nil {
		httputil.WriteError(w, http.StatusBadRequest, `missing "spec"`)
		return
	}

	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current v1beta1.AgentPool
		if err := h.client.Get(r.Context(), h.key(name), &current); err != nil {
			return err
		}
		current.Spec = *body.Spec
		return h.client.Update(r.Context(), &current)
	}); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent pool %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("update agent pool: %v", err))
		return
	}

	h.record(r, audit.Event{
		Who:    "api",
		Role:   "admin",
		Target: name,
		Action: "agent_pool.update",
	})
	h.writeFresh(w, r, name, http.StatusOK)
}

// Delete handles DELETE /api/v1/agent-pools/{name}. Member Workers carry an
// OwnerReference to the pool, so the API server cascade-deletes them.
func (h *AgentPoolHandler) Delete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	var pool v1beta1.AgentPool
	if err := h.client.Get(r.Context(), h.key(name), &pool); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent pool %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("get agent pool: %v", err))
		return
	}
	if err := h.client.Delete(r.Context(), &pool); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("delete agent pool: %v", err))
		return
	}

	h.record(r, audit.Event{
		Who:    "api",
		Role:   "admin",
		Target: name,
		Action: "agent_pool.delete",
	})
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"deleted": name})
}

// Scale handles POST /api/v1/agent-pools/{name}/scale with body
// {"replicas": N}. N is validated against the pool's
// [spec.size.minReplicas, spec.size.maxReplicas] window (defaults 1..10) and
// written to spec.size.replicas; the pool reconciler converges the member
// set toward it, clamping further if the autoscaling density target pushes
// beyond the window.
func (h *AgentPoolHandler) Scale(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	var body struct {
		Replicas *int32 `json:"replicas"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, fmt.Sprintf(`invalid request body: expected {"replicas": N}: %v`, err))
		return
	}
	if body.Replicas == nil {
		httputil.WriteError(w, http.StatusBadRequest, `missing "replicas"`)
		return
	}

	var min, max int32
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current v1beta1.AgentPool
		if err := h.client.Get(r.Context(), h.key(name), &current); err != nil {
			return err
		}
		min, max = agentPoolMinReplicas(&current), agentPoolMaxReplicas(&current)
		if *body.Replicas < min || *body.Replicas > max {
			return nil // validated below; no write
		}
		current.Spec.Size.Replicas = body.Replicas
		return h.client.Update(r.Context(), &current)
	}); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, fmt.Sprintf("agent pool %q not found", name))
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("scale agent pool: %v", err))
		return
	}
	if *body.Replicas < min || *body.Replicas > max {
		httputil.WriteError(w, http.StatusBadRequest,
			fmt.Sprintf("replicas %d outside the allowed window [%d, %d]", *body.Replicas, min, max))
		return
	}

	h.record(r, audit.Event{
		Who:    "api",
		Role:   "admin",
		Target: name,
		Action: "agent_pool.scale",
		After:  []string{fmt.Sprintf("replicas=%d", *body.Replicas)},
		Detail: fmt.Sprintf("scaled to %d replicas (window [%d, %d])", *body.Replicas, min, max),
	})
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"name": name, "replicas": *body.Replicas})
}

// writeFresh re-reads the pool through the API reader and writes it with the
// given status code.
func (h *AgentPoolHandler) writeFresh(w http.ResponseWriter, r *http.Request, name string, status int) {
	var pool v1beta1.AgentPool
	if err := h.apiReader.Get(r.Context(), h.key(name), &pool); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, fmt.Sprintf("reload agent pool: %v", err))
		return
	}
	httputil.WriteJSON(w, status, pool)
}

// agentPoolMinReplicas resolves the pool's minReplicas default.
func agentPoolMinReplicas(pool *v1beta1.AgentPool) int32 {
	if pool.Spec.Size.MinReplicas != nil {
		return *pool.Spec.Size.MinReplicas
	}
	return agentPoolDefaultMinReplicas
}

// agentPoolMaxReplicas resolves the pool's maxReplicas default.
func agentPoolMaxReplicas(pool *v1beta1.AgentPool) int32 {
	if pool.Spec.Size.MaxReplicas != nil {
		return *pool.Spec.Size.MaxReplicas
	}
	return agentPoolDefaultMaxReplicas
}

// agentPoolTargetDensity resolves the pool's activeSessionsPerWorker default.
func agentPoolTargetDensity(pool *v1beta1.AgentPool) int32 {
	if pool.Spec.ScaleOn.ActiveSessionsPerWorker != nil {
		return *pool.Spec.ScaleOn.ActiveSessionsPerWorker
	}
	return 3
}
