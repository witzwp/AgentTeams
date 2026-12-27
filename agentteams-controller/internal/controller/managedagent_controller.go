package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// managedAgentFinalizer gates CR deletion until gateway and Matrix cleanup
// has run. Distinct from the legacy "agentteams.io/cleanup" so a future
// migration can reason about which controller owns the cleanup.
const managedAgentFinalizer = "agentteams.io/managed-agent-finalizer"

// Health-probe defaults (docs/design/agentcore-enterprise-features.md §1).
const (
	managedAgentHealthPathDefault     = "/healthz"
	managedAgentHealthIntervalDefault = 30 * time.Second
	managedAgentHealthTimeoutDefault  = 5 * time.Second
	// managedAgentHealthMaxAttempts bounds one probe round (guardrail 3):
	// three attempts with short backoff, then the round fails loudly.
	managedAgentHealthMaxAttempts = 3
)

var managedAgentHealthBackoffs = [managedAgentHealthMaxAttempts - 1]time.Duration{100 * time.Millisecond, 250 * time.Millisecond}

// ManagedAgentReconciler reconciles ManagedAgent CRs (AgentCore 远程纳管
// Agent parity): it provisions a platform identity for an externally hosted
// agent (Matrix user + room via the shared member provisioner), exposes the
// agent's external endpoint through the AI gateway (service source + route,
// optional consumer-key auth) and keeps health observability via a bounded,
// requeue-driven probe loop.
//
// The reconciler never persists secret material: the gateway key stays in
// the provisioner credential store; only consumer/route names land in status.
type ManagedAgentReconciler struct {
	client.Client
	Provisioner    service.WorkerProvisioner
	Gateway        gateway.Client
	ControllerName string // AGENTTEAMS_CONTROLLER_NAME; empty in embedded mode

	// Probe overrides the health probe implementation (tests). nil uses
	// defaultManagedAgentProbe.
	Probe func(ctx context.Context, target string, timeout time.Duration) error
}

// managedAgentResourceName names every gateway resource owned by one
// ManagedAgent (service source, route, and platform consumer).
func managedAgentResourceName(ma *v1beta1.ManagedAgent) string {
	return "managed-" + ma.Name
}

// managedAgentRouteDomain is the gateway-facing host platform members use to
// reach the agent through the gateway. Documented choice: a deterministic
// per-agent subdomain under agentteams.io, mirroring the worker expose
// convention (worker-<name>-<port>-local.agentteams.io) without the port
// segment (an agent endpoint has exactly one upstream).
func managedAgentRouteDomain(ma *v1beta1.ManagedAgent) string {
	return "managed-" + ma.Name + ".agentteams.io"
}

// Reconcile drives one ManagedAgent toward its declared state.
func (r *ManagedAgentReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	logger := log.FromContext(ctx)

	var ma v1beta1.ManagedAgent
	if err := r.Get(ctx, req.NamespacedName, &ma); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	// Deletion: best-effort external cleanup, then release the finalizer.
	if !ma.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(&ma, managedAgentFinalizer) {
			return reconcile.Result{}, nil
		}
		r.cleanupManagedAgent(ctx, &ma)
		base := ma.DeepCopy()
		controllerutil.RemoveFinalizer(&ma, managedAgentFinalizer)
		if err := r.Patch(ctx, &ma, client.MergeFrom(base)); err != nil {
			return reconcile.Result{}, err
		}
		return reconcile.Result{}, nil
	}

	if !controllerutil.ContainsFinalizer(&ma, managedAgentFinalizer) {
		base := ma.DeepCopy()
		controllerutil.AddFinalizer(&ma, managedAgentFinalizer)
		if err := r.Patch(ctx, &ma, client.MergeFrom(base)); err != nil {
			return reconcile.Result{}, err
		}
	}

	enabled := ma.Spec.Enabled == nil || *ma.Spec.Enabled

	if !enabled {
		// spec.enabled=false: stop routing and mark Disabled. External
		// cleanup is best-effort and must not wedge the reconcile.
		r.deleteGatewayResources(ctx, &ma)
		return reconcile.Result{}, r.updateManagedAgentStatus(ctx, req.NamespacedName, func(status *v1beta1.ManagedAgentStatus) {
			status.Phase = v1beta1.ManagedAgentPhaseDisabled
			status.ConsumerName = ""
			status.RouteName = ""
			status.ObservedGeneration = ma.Generation
			setManagedAgentCondition(status, metav1.Condition{
				Type:    "Ready",
				Status:  metav1.ConditionFalse,
				Reason:  "Disabled",
				Message: "agent disabled by spec.enabled=false",
			})
		})
	}

	// Phase 1: platform identity (idempotent — skipped once provisioned).
	if ma.Status.MatrixUserID == "" {
		res, err := r.Provisioner.ProvisionWorker(ctx, service.WorkerProvisionRequest{
			Name:     managedAgentResourceName(&ma),
			Role:     "worker",
			TeamName: ma.Spec.TeamRef,
		})
		if err != nil {
			logger.Error(err, "managed agent provisioning failed", "name", ma.Name)
			if serr := r.updateManagedAgentStatus(ctx, req.NamespacedName, func(status *v1beta1.ManagedAgentStatus) {
				status.Phase = v1beta1.ManagedAgentPhasePending
				status.ObservedGeneration = ma.Generation
				setManagedAgentCondition(status, metav1.Condition{
					Type:    "Ready",
					Status:  metav1.ConditionFalse,
					Reason:  "ProvisionFailed",
					Message: err.Error(),
				})
			}); serr != nil {
				return reconcile.Result{}, serr
			}
			return reconcile.Result{RequeueAfter: reconcileRetryDelay}, nil
		}
		// Persist the identity immediately: a later gateway failure must
		// not re-provision (ProvisionWorker is idempotent via aliases, but
		// repeating it churns the Matrix room).
		if err := r.updateManagedAgentStatus(ctx, req.NamespacedName, func(status *v1beta1.ManagedAgentStatus) {
			status.MatrixUserID = res.MatrixUserID
			status.RoomID = res.RoomID
			if status.Phase == "" {
				status.Phase = v1beta1.ManagedAgentPhasePending
			}
			status.ObservedGeneration = ma.Generation
		}); err != nil {
			return reconcile.Result{}, err
		}
		ma.Status.MatrixUserID = res.MatrixUserID
		ma.Status.RoomID = res.RoomID
	}

	// Phase 2: gateway exposure (service source + route + consumer).
	gwErr := r.reconcileGatewayResources(ctx, &ma)
	if gwErr != nil {
		logger.Error(gwErr, "managed agent gateway reconcile failed", "name", ma.Name)
		if serr := r.updateManagedAgentStatus(ctx, req.NamespacedName, func(status *v1beta1.ManagedAgentStatus) {
			status.Phase = v1beta1.ManagedAgentPhasePending
			status.ObservedGeneration = ma.Generation
			setManagedAgentCondition(status, metav1.Condition{
				Type:    "Ready",
				Status:  metav1.ConditionFalse,
				Reason:  "GatewayReconcileFailed",
				Message: gwErr.Error(),
			})
		}); serr != nil {
			return reconcile.Result{}, serr
		}
		return reconcile.Result{RequeueAfter: reconcileRetryDelay}, nil
	}

	// Phase 3: health probe (bounded, only when due — the requeue below
	// schedules the next round, so probes never run back-to-back).
	phase, probeErr := r.reconcileHealth(ctx, &ma)

	return reconcile.Result{RequeueAfter: managedAgentHealthInterval(&ma)}, r.updateManagedAgentStatus(ctx, req.NamespacedName, func(status *v1beta1.ManagedAgentStatus) {
		// Carry the probe round's health fields: reconcileHealth mutates the
		// local copy, and this closure runs against a freshly fetched object.
		status.LastSeen = ma.Status.LastSeen
		status.ConsecutiveFailures = ma.Status.ConsecutiveFailures
		status.ConsumerName = managedAgentResourceName(&ma)
		status.RouteName = managedAgentResourceName(&ma)
		status.Phase = phase
		status.ObservedGeneration = ma.Generation
		if probeErr != nil {
			setManagedAgentCondition(status, metav1.Condition{
				Type:    "Ready",
				Status:  metav1.ConditionFalse,
				Reason:  "HealthCheckFailed",
				Message: probeErr.Error(),
			})
		} else {
			setManagedAgentCondition(status, metav1.Condition{
				Type:    "Ready",
				Status:  metav1.ConditionTrue,
				Reason:  "Healthy",
				Message: "health probe succeeded",
			})
		}
	})
}

// reconcileGatewayResources exposes the agent endpoint through the gateway:
// a DNS service source for the endpoint host, a route on the managed domain,
// and — for spec.auth=platform-consumer — a consumer keyed with the agent's
// provisioned gateway key. Idempotent: every Ensure is a create-or-update.
func (r *ManagedAgentReconciler) reconcileGatewayResources(ctx context.Context, ma *v1beta1.ManagedAgent) error {
	if r.Gateway == nil {
		return fmt.Errorf("gateway client unavailable")
	}
	host, port, scheme, err := managedAgentEndpointParts(ma.Spec.Endpoint)
	if err != nil {
		return err
	}
	name := managedAgentResourceName(ma)
	if err := r.Gateway.EnsureServiceSource(ctx, name, host, port, scheme); err != nil {
		return fmt.Errorf("ensure service source %s: %w", name, err)
	}
	if err := r.Gateway.EnsureRoute(ctx, name, []string{managedAgentRouteDomain(ma)}, name, port, "/"); err != nil {
		return fmt.Errorf("ensure route %s: %w", name, err)
	}
	auth := ma.Spec.Auth
	if auth == "" {
		auth = v1beta1.ManagedAgentAuthPlatformConsumer
	}
	if auth != v1beta1.ManagedAgentAuthPlatformConsumer {
		return nil
	}
	key, err := r.managedAgentGatewayKey(ctx, ma)
	if err != nil {
		return fmt.Errorf("resolve gateway key for %s: %w", name, err)
	}
	if _, err := r.Gateway.EnsureConsumer(ctx, gateway.ConsumerRequest{Name: name, CredentialKey: key}); err != nil {
		return fmt.Errorf("ensure consumer %s: %w", name, err)
	}
	return nil
}

// managedAgentGatewayKey reads the provisioned consumer key from the
// credential layer. Satisfied by *service.Provisioner; a bare
// WorkerProvisioner without key access (e.g. the test mock) surfaces an
// error here, which the reconcile reports as a requeueable condition.
type managedAgentKeyReader interface {
	WorkerGatewayKey(ctx context.Context, name string) (string, error)
}

func (r *ManagedAgentReconciler) managedAgentGatewayKey(ctx context.Context, ma *v1beta1.ManagedAgent) (string, error) {
	kr, ok := r.Provisioner.(managedAgentKeyReader)
	if !ok {
		return "", fmt.Errorf("provisioner does not expose gateway keys")
	}
	return kr.WorkerGatewayKey(ctx, managedAgentResourceName(ma))
}

// deleteGatewayResources removes route and consumer (best-effort: individual
// errors are logged, never returned, so cleanup cannot wedge).
func (r *ManagedAgentReconciler) deleteGatewayResources(ctx context.Context, ma *v1beta1.ManagedAgent) {
	logger := log.FromContext(ctx)
	if r.Gateway == nil {
		return
	}
	name := managedAgentResourceName(ma)
	if err := r.Gateway.DeleteRoute(ctx, name); err != nil {
		logger.Error(err, "delete managed agent route (non-fatal)", "name", name)
	}
	if err := r.Gateway.DeleteConsumer(ctx, name); err != nil {
		logger.Error(err, "delete managed agent consumer (non-fatal)", "name", name)
	}
}

// cleanupManagedAgent runs the CR-deletion path: drop gateway resources and
// best-effort Matrix cleanup (leave all rooms + delete the DM room). All
// errors are logged, never returned — the finalizer must always release.
func (r *ManagedAgentReconciler) cleanupManagedAgent(ctx context.Context, ma *v1beta1.ManagedAgent) {
	logger := log.FromContext(ctx)
	r.deleteGatewayResources(ctx, ma)
	runtimeName := managedAgentResourceName(ma)
	if err := r.Provisioner.LeaveAllWorkerRooms(ctx, runtimeName); err != nil {
		logger.Error(err, "leave all managed agent rooms (non-fatal)", "name", runtimeName)
	}
	if ma.Status.RoomID != "" {
		if err := r.Provisioner.DeleteWorkerRoom(ctx, ma.Status.RoomID); err != nil {
			logger.Error(err, "delete managed agent room (non-fatal)", "roomID", ma.Status.RoomID)
		}
	}
}

// reconcileHealth probes the agent when due and returns the resulting phase.
// A round is at most managedAgentHealthMaxAttempts attempts with short
// backoff (guardrail 3: bounded, idempotent, loud on exhaustion) — the
// per-attempt timeout bounds total blocking time, and the caller requeues
// after the interval so probes never spin.
func (r *ManagedAgentReconciler) reconcileHealth(ctx context.Context, ma *v1beta1.ManagedAgent) (string, error) {
	interval := managedAgentHealthInterval(ma)
	if ma.Status.LastSeen != nil && time.Since(ma.Status.LastSeen.Time) < interval {
		// Not due yet: report the CURRENT phase, never promote. Only a real
		// probe round may set Ready — a re-enabled or Pending agent with a
		// fresh LastSeen must not flip to Ready unprobed.
		switch ma.Status.Phase {
		case v1beta1.ManagedAgentPhaseDegraded, v1beta1.ManagedAgentPhaseDisabled,
			v1beta1.ManagedAgentPhasePending:
			return ma.Status.Phase, nil
		case "":
			return v1beta1.ManagedAgentPhasePending, nil
		default:
			return v1beta1.ManagedAgentPhaseReady, nil
		}
	}
	probe := r.Probe
	if probe == nil {
		probe = defaultManagedAgentProbe
	}
	path := managedAgentHealthPathDefault
	if hc := ma.Spec.HealthCheck; hc != nil && hc.Path != "" {
		path = hc.Path
	}
	target := ma.Spec.Endpoint + path
	timeout := managedAgentHealthTimeout(ma)

	var lastErr error
	for attempt := 0; attempt < managedAgentHealthMaxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(managedAgentHealthBackoffs[attempt-1]):
			case <-ctx.Done():
				return v1beta1.ManagedAgentPhaseDegraded, ctx.Err()
			}
		}
		if err := probe(ctx, target, timeout); err != nil {
			lastErr = err
			continue
		}
		now := metav1.NewTime(time.Now())
		ma.Status.LastSeen = &now
		ma.Status.ConsecutiveFailures = 0
		return v1beta1.ManagedAgentPhaseReady, nil
	}
	ma.Status.ConsecutiveFailures += int32(managedAgentHealthMaxAttempts)
	return v1beta1.ManagedAgentPhaseDegraded, fmt.Errorf("health probe %s failed after %d attempts: %w",
		target, managedAgentHealthMaxAttempts, lastErr)
}

// defaultManagedAgentProbe GETs the probe target and treats any 2xx as
// healthy. Each attempt uses a fresh client so the timeout is per-attempt.
func defaultManagedAgentProbe(ctx context.Context, target string, timeout time.Duration) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return fmt.Errorf("build probe request: %w", err)
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func managedAgentHealthInterval(ma *v1beta1.ManagedAgent) time.Duration {
	if ma.Spec.HealthCheck != nil && ma.Spec.HealthCheck.IntervalSeconds != nil && *ma.Spec.HealthCheck.IntervalSeconds > 0 {
		return time.Duration(*ma.Spec.HealthCheck.IntervalSeconds) * time.Second
	}
	return managedAgentHealthIntervalDefault
}

func managedAgentHealthTimeout(ma *v1beta1.ManagedAgent) time.Duration {
	if ma.Spec.HealthCheck != nil && ma.Spec.HealthCheck.TimeoutSeconds != nil && *ma.Spec.HealthCheck.TimeoutSeconds > 0 {
		return time.Duration(*ma.Spec.HealthCheck.TimeoutSeconds) * time.Second
	}
	return managedAgentHealthTimeoutDefault
}

// managedAgentEndpointParts parses spec.endpoint into host, port and scheme,
// applying scheme defaults (http→80, https→443).
func managedAgentEndpointParts(endpoint string) (host string, port int, scheme string, err error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" {
		return "", 0, "", fmt.Errorf("invalid spec.endpoint %q: host required", endpoint)
	}
	scheme = u.Scheme
	if scheme == "" {
		scheme = "https"
	}
	if scheme != "http" && scheme != "https" {
		return "", 0, "", fmt.Errorf("invalid spec.endpoint %q: scheme must be http or https", endpoint)
	}
	port = 443
	if scheme == "http" {
		port = 80
	}
	if u.Port() != "" {
		p, perr := strconv.Atoi(u.Port())
		if perr != nil || p <= 0 || p > 65535 {
			return "", 0, "", fmt.Errorf("invalid spec.endpoint %q: bad port", endpoint)
		}
		port = p
	}
	return u.Hostname(), port, scheme, nil
}

func setManagedAgentCondition(status *v1beta1.ManagedAgentStatus, condition metav1.Condition) {
	condition.LastTransitionTime = metav1.NewTime(time.Now())
	apimeta.SetStatusCondition(&status.Conditions, condition)
}

// updateManagedAgentStatus writes status through a conflict retry
// (guardrail: bounded, re-read on conflict). mutate runs against the latest
// stored object so concurrent reconciles cannot lose each other's fields.
func (r *ManagedAgentReconciler) updateManagedAgentStatus(ctx context.Context, key types.NamespacedName, mutate func(*v1beta1.ManagedAgentStatus)) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var latest v1beta1.ManagedAgent
		if err := r.Get(ctx, key, &latest); err != nil {
			if apierrors.IsNotFound(err) {
				return nil // CR gone; nothing to update
			}
			return err
		}
		mutate(&latest.Status)
		return r.Status().Update(ctx, &latest)
	})
}

// SetupWithManager registers the reconciler. The informer cache is scoped by
// the agentteams.io/controller label selector configured in app.go (same
// convention as WorkerReconciler); reconciles are event- and time-driven via
// the health-check requeue.
func (r *ManagedAgentReconciler) SetupWithManager(mgr ctrl.Manager) (controller.Controller, error) {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1beta1.ManagedAgent{}).
		Build(r)
}
