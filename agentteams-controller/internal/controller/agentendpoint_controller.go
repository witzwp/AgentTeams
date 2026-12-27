package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"github.com/go-logr/logr"
	"net/url"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	corev1 "k8s.io/api/core/v1"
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

// AnnotationEndpointConsumer records the gateway consumer enforcing
// spec.requireAuth on this endpoint. types.go deliberately carries no status
// field for it; the annotation is the single source of truth.
const AnnotationEndpointConsumer = "agentteams.io/endpoint-consumer"

// agentEndpointFinalizer gates deletion until the gateway resources the
// endpoint created (routes, service sources, consumer) are removed —
// otherwise they outlive the CR and keep serving dead upstreams.
const agentEndpointFinalizer = "agentteams.io/agentendpoint-finalizer"

// endpointConsumerKeySecret is the K8s Secret holding the endpoint's
// consumer key. The name derives from the endpoint name (not secret); the
// value never appears in the CR, annotations, or logs (guardrail: no
// plaintext secrets).
func endpointConsumerKeySecretName(endpointName string) string {
	return "endpoint-" + endpointName + "-key"
}

const endpointConsumerKeySecretField = "key"

// AgentEndpointReconciler reconciles AgentEndpoint CRs (AgentCore Endpoint
// 管理 parity): it resolves the active release's source upstream, exposes
// it at a stable host through the gateway (production route + optional
// path-based canary), and enforces optional consumer-key auth. The URL
// stays stable across release switches and rollbacks — only the upstream
// service source changes.
type AgentEndpointReconciler struct {
	client.Client
	Gateway gateway.Client
	// ControllerName scopes list queries (agentteams.io/controller label);
	// empty lists unscoped (embedded mode).
	ControllerName string
	// GatewayURL is the public data-plane base URL (e.g.
	// "https://agentteams.example.com"). Wired from config by app.go; empty
	// in tests, where status.URL falls back to "https://<host>".
	GatewayURL string
}

// endpointGeneratedHost is the deterministic host assigned when
// spec.host is empty. Documented choice: "<name>.agentteams-endpoints"
// (RFC1123-safe for every valid CR name).
func endpointGeneratedHost(name string) string {
	return name + ".agentteams-endpoints"
}

// endpointResourceName names the production gateway resources of one
// endpoint; the canary variants append "-canary".
func endpointResourceName(ep *v1beta1.AgentEndpoint) string {
	return "endpoint-" + ep.Name
}

// Reconcile drives one AgentEndpoint toward its declared state.
func (r *AgentEndpointReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	logger := log.FromContext(ctx)

	var ep v1beta1.AgentEndpoint
	if err := r.Get(ctx, req.NamespacedName, &ep); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	// Deletion: best-effort gateway cleanup, then drop the finalizer. The
	// consumer key Secret is owner-referenced and GCs with the CR.
	if !ep.DeletionTimestamp.IsZero() {
		r.cleanupGatewayResources(ctx, logger, endpointResourceName(&ep))
		if controllerutil.RemoveFinalizer(&ep, agentEndpointFinalizer) {
			if err := r.Update(ctx, &ep); err != nil {
				return reconcile.Result{}, fmt.Errorf("remove endpoint finalizer: %w", err)
			}
		}
		return reconcile.Result{}, nil
	}
	if controllerutil.AddFinalizer(&ep, agentEndpointFinalizer) {
		if err := r.Update(ctx, &ep); err != nil {
			return reconcile.Result{}, fmt.Errorf("add endpoint finalizer: %w", err)
		}
		// Proceed with this pass: every later write re-reads or patches on
		// a fresh copy, so the bumped resourceVersion is safe.
	}

	host := ep.Spec.Host
	if host == "" {
		host = endpointGeneratedHost(ep.Name)
	}

	// Production freeze: while release-blocked, refuse to move
	// status.ActiveReleaseRef away from its current value. The releaseRef
	// may still be edited in the spec; the switch simply does not happen.
	blocked := ep.Annotations[v1beta1.AnnotationReleaseBlocked] == "true"
	if blocked && ep.Status.ActiveReleaseRef != "" && ep.Spec.ReleaseRef != ep.Status.ActiveReleaseRef {
		return reconcile.Result{}, r.updateAgentEndpointStatus(ctx, req.NamespacedName, func(status *v1beta1.AgentEndpointStatus) {
			status.Phase = ep.Status.Phase
			if status.Phase == "" {
				status.Phase = v1beta1.AgentEndpointPhasePending
			}
			status.URL = r.endpointURL(host)
			status.ObservedGeneration = ep.Generation
			setAgentEndpointCondition(status, metav1.Condition{
				Type:    "Blocked",
				Status:  metav1.ConditionTrue,
				Reason:  "ReleaseBlocked",
				Message: fmt.Sprintf("release switch %q -> %q refused: %s=true", ep.Status.ActiveReleaseRef, ep.Spec.ReleaseRef, v1beta1.AnnotationReleaseBlocked),
			})
		})
	}

	// Resolve the active release and its upstream.
	release, err := r.getRelease(ctx, &ep, ep.Spec.ReleaseRef)
	if err != nil {
		return reconcile.Result{}, r.failEndpoint(ctx, req.NamespacedName, &ep, host, "ReleaseNotFound", err)
	}
	upstream, err := r.resolveUpstream(ctx, &ep, release)
	if err != nil {
		return reconcile.Result{}, r.failEndpoint(ctx, req.NamespacedName, &ep, host, "UpstreamUnavailable", err)
	}

	// Optional canary.
	var canaryUpstream *endpointUpstream
	if ep.Spec.Canary != nil && ep.Spec.Canary.Weight > 0 {
		canaryRelease, cerr := r.getRelease(ctx, &ep, ep.Spec.Canary.ReleaseRef)
		if cerr != nil {
			return reconcile.Result{}, r.failEndpoint(ctx, req.NamespacedName, &ep, host, "CanaryReleaseNotFound", cerr)
		}
		cu, cerr := r.resolveUpstream(ctx, &ep, canaryRelease)
		if cerr != nil {
			return reconcile.Result{}, r.failEndpoint(ctx, req.NamespacedName, &ep, host, "CanaryUpstreamUnavailable", cerr)
		}
		canaryUpstream = &cu
	}

	if r.Gateway == nil {
		return reconcile.Result{}, r.failEndpoint(ctx, req.NamespacedName, &ep, host, "GatewayUnavailable", fmt.Errorf("gateway client unavailable"))
	}

	// Production route.
	name := endpointResourceName(&ep)
	if err := r.Gateway.EnsureServiceSource(ctx, name, upstream.host, upstream.port, upstream.scheme); err != nil {
		return reconcile.Result{}, r.failEndpoint(ctx, req.NamespacedName, &ep, host, "GatewayReconcileFailed", fmt.Errorf("ensure service source %s: %w", name, err))
	}
	if err := r.Gateway.EnsureRoute(ctx, name, []string{host}, name, upstream.port, "/"); err != nil {
		return reconcile.Result{}, r.failEndpoint(ctx, req.NamespacedName, &ep, host, "GatewayReconcileFailed", fmt.Errorf("ensure route %s: %w", name, err))
	}

	// Canary: the gateway.Client interface cannot express traffic weights,
	// so the split is deterministic and path-based instead: the canary
	// upstream gets its own route "<name>-canary" on the SAME host with
	// path prefix "/-canary". Callers opt into canary traffic by addressing
	// /-canary/...; spec.canary.weight is recorded in the condition but not
	// enforced by the gateway (documented limitation of this v1).
	if canaryUpstream != nil {
		canaryName := name + "-canary"
		if err := r.Gateway.EnsureServiceSource(ctx, canaryName, canaryUpstream.host, canaryUpstream.port, canaryUpstream.scheme); err != nil {
			return reconcile.Result{}, r.failEndpoint(ctx, req.NamespacedName, &ep, host, "GatewayReconcileFailed", fmt.Errorf("ensure canary service source %s: %w", canaryName, err))
		}
		if err := r.Gateway.EnsureRoute(ctx, canaryName, []string{host}, canaryName, canaryUpstream.port, "/-canary"); err != nil {
			return reconcile.Result{}, r.failEndpoint(ctx, req.NamespacedName, &ep, host, "GatewayReconcileFailed", fmt.Errorf("ensure canary route %s: %w", canaryName, err))
		}
	} else {
		if err := r.Gateway.DeleteRoute(ctx, name+"-canary"); err != nil {
			logger.Error(err, "delete stale canary route (non-fatal)", "name", name+"-canary")
		}
		if err := r.Gateway.DeleteServiceSource(ctx, name+"-canary"); err != nil {
			logger.Error(err, "delete stale canary service source (non-fatal)", "name", name+"-canary")
		}
	}

	// Inbound auth.
	consumerName := ""
	requireAuth := ep.Spec.RequireAuth != nil && *ep.Spec.RequireAuth
	if requireAuth {
		key, err := r.ensureEndpointConsumerKey(ctx, &ep)
		if err != nil {
			return reconcile.Result{}, r.failEndpoint(ctx, req.NamespacedName, &ep, host, "ConsumerKeyFailed", err)
		}
		if _, err := r.Gateway.EnsureConsumer(ctx, gateway.ConsumerRequest{Name: name, CredentialKey: key}); err != nil {
			return reconcile.Result{}, r.failEndpoint(ctx, req.NamespacedName, &ep, host, "GatewayReconcileFailed", fmt.Errorf("ensure consumer %s: %w", name, err))
		}
		consumerName = name
	} else {
		if err := r.Gateway.DeleteConsumer(ctx, name); err != nil {
			logger.Error(err, "delete endpoint consumer (non-fatal)", "name", name)
		}
		// The consumer key Secret is retained (re-enabling auth reuses the
		// key); only the live consumer and the annotation go away.
		if err := r.clearEndpointConsumerAnnotation(ctx, req.NamespacedName); err != nil {
			return reconcile.Result{}, err
		}
	}
	if consumerName != "" {
		if err := r.setEndpointConsumerAnnotation(ctx, req.NamespacedName, consumerName); err != nil {
			return reconcile.Result{}, err
		}
	}

	return reconcile.Result{}, r.updateAgentEndpointStatus(ctx, req.NamespacedName, func(status *v1beta1.AgentEndpointStatus) {
		status.Phase = v1beta1.AgentEndpointPhaseReady
		status.URL = r.endpointURL(host)
		status.ActiveReleaseRef = ep.Spec.ReleaseRef
		status.ObservedGeneration = ep.Generation
		setAgentEndpointCondition(status, metav1.Condition{
			Type:    "Blocked",
			Status:  metav1.ConditionFalse,
			Reason:  "NotBlocked",
			Message: "release switches are allowed",
		})
		if canaryUpstream != nil {
			setAgentEndpointCondition(status, metav1.Condition{
				Type:    "CanaryConfigured",
				Status:  metav1.ConditionTrue,
				Reason:  "PathBasedSplit",
				Message: fmt.Sprintf("canary release %q at weight %d served on path /-canary (path-based split; weights not enforced by the gateway client)", ep.Spec.Canary.ReleaseRef, ep.Spec.Canary.Weight),
			})
		} else {
			setAgentEndpointCondition(status, metav1.Condition{
				Type:    "CanaryConfigured",
				Status:  metav1.ConditionFalse,
				Reason:  "NoCanary",
				Message: "no canary configured",
			})
		}
		if requireAuth {
			setAgentEndpointCondition(status, metav1.Condition{
				Type:    "AuthRequired",
				Status:  metav1.ConditionTrue,
				Reason:  "ConsumerEnforced",
				Message: fmt.Sprintf("inbound calls require consumer %q", name),
			})
		} else {
			setAgentEndpointCondition(status, metav1.Condition{
				Type:    "AuthRequired",
				Status:  metav1.ConditionFalse,
				Reason:  "AuthDisabled",
				Message: "inbound calls are unauthenticated",
			})
		}
	})
}

// endpointUpstream is the resolved gateway backend for one release source.
type endpointUpstream struct {
	host   string
	port   int
	scheme string
}

// getRelease fetches the named AgentRelease, mapping a missing release to a
// descriptive error (the endpoint then enters phase Failed).
func (r *AgentEndpointReconciler) getRelease(ctx context.Context, ep *v1beta1.AgentEndpoint, name string) (*v1beta1.AgentRelease, error) {
	if name == "" {
		return nil, fmt.Errorf("spec.releaseRef must not be empty")
	}
	var rel v1beta1.AgentRelease
	if err := r.Get(ctx, types.NamespacedName{Namespace: ep.Namespace, Name: name}, &rel); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("AgentRelease %q not found", name)
		}
		return nil, err
	}
	return &rel, nil
}

// resolveUpstream maps a release to its source's network location.
//   - ManagedAgent source: the agent's external spec.endpoint.
//   - Worker source: the worker's ClusterIP Service (spec.serviceEnabled),
//     on its first spec.expose port (documented v1 choice: a Worker exposes
//     exactly one inbound surface per endpoint; the service DNS name is
//     resolvable cluster-internally by the gateway).
func (r *AgentEndpointReconciler) resolveUpstream(ctx context.Context, ep *v1beta1.AgentEndpoint, rel *v1beta1.AgentRelease) (endpointUpstream, error) {
	switch {
	case rel.Spec.ManagedAgentRef != "":
		var ma v1beta1.ManagedAgent
		if err := r.Get(ctx, types.NamespacedName{Namespace: ep.Namespace, Name: rel.Spec.ManagedAgentRef}, &ma); err != nil {
			if apierrors.IsNotFound(err) {
				return endpointUpstream{}, fmt.Errorf("ManagedAgent source %q not found", rel.Spec.ManagedAgentRef)
			}
			return endpointUpstream{}, err
		}
		host, port, scheme, err := managedAgentEndpointParts(ma.Spec.Endpoint)
		if err != nil {
			return endpointUpstream{}, fmt.Errorf("managed agent %q: %w", ma.Name, err)
		}
		return endpointUpstream{host: host, port: port, scheme: scheme}, nil
	case rel.Spec.WorkerRef != "":
		var w v1beta1.Worker
		if err := r.Get(ctx, types.NamespacedName{Namespace: ep.Namespace, Name: rel.Spec.WorkerRef}, &w); err != nil {
			if apierrors.IsNotFound(err) {
				return endpointUpstream{}, fmt.Errorf("Worker source %q not found", rel.Spec.WorkerRef)
			}
			return endpointUpstream{}, err
		}
		if w.Spec.ServiceEnabled == nil || !*w.Spec.ServiceEnabled {
			return endpointUpstream{}, fmt.Errorf("worker %q must set spec.serviceEnabled=true to back an endpoint", w.Name)
		}
		port := 8080
		if len(w.Spec.Expose) > 0 && w.Spec.Expose[0].Port > 0 {
			port = w.Spec.Expose[0].Port
		}
		return endpointUpstream{host: w.Name + "." + w.Namespace + ".svc", port: port, scheme: "http"}, nil
	default:
		return endpointUpstream{}, fmt.Errorf("AgentRelease %q has no source ref", rel.Name)
	}
}

// ensureEndpointConsumerKey returns the endpoint's consumer key, creating
// the holding Secret on first use. The key is random (32 bytes, hex), never
// logged, and never written to the CR — only the Secret carries it.
func (r *AgentEndpointReconciler) ensureEndpointConsumerKey(ctx context.Context, ep *v1beta1.AgentEndpoint) (string, error) {
	secretName := endpointConsumerKeySecretName(ep.Name)
	var secret corev1.Secret
	err := r.Get(ctx, types.NamespacedName{Namespace: ep.Namespace, Name: secretName}, &secret)
	if err == nil {
		key, ok := secret.Data[endpointConsumerKeySecretField]
		if ok && len(key) > 0 {
			return string(key), nil
		}
		return "", fmt.Errorf("consumer key secret %s exists but holds no key", secretName)
	}
	if !apierrors.IsNotFound(err) {
		return "", err
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate consumer key: %w", err)
	}
	key := hex.EncodeToString(buf)
	secret = corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: ep.Namespace},
		Data:       map[string][]byte{endpointConsumerKeySecretField: []byte(key)},
	}
	if err := controllerutil.SetControllerReference(ep, &secret, r.Scheme()); err != nil {
		return "", fmt.Errorf("set owner reference on consumer key secret: %w", err)
	}
	if err := r.Create(ctx, &secret); err != nil {
		// Lost a create race: re-read and use the winner's key.
		if apierrors.IsAlreadyExists(err) {
			var existing corev1.Secret
			if getErr := r.Get(ctx, types.NamespacedName{Namespace: ep.Namespace, Name: secretName}, &existing); getErr == nil {
				return string(existing.Data[endpointConsumerKeySecretField]), nil
			}
		}
		return "", fmt.Errorf("create consumer key secret %s: %w", secretName, err)
	}
	return key, nil
}

func (r *AgentEndpointReconciler) setEndpointConsumerAnnotation(ctx context.Context, key types.NamespacedName, consumerName string) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var latest v1beta1.AgentEndpoint
		if err := r.Get(ctx, key, &latest); err != nil {
			return client.IgnoreNotFound(err)
		}
		if latest.Annotations[AnnotationEndpointConsumer] == consumerName {
			return nil
		}
		base := latest.DeepCopy()
		if latest.Annotations == nil {
			latest.Annotations = map[string]string{}
		}
		latest.Annotations[AnnotationEndpointConsumer] = consumerName
		return r.Patch(ctx, &latest, client.MergeFrom(base))
	})
}

func (r *AgentEndpointReconciler) clearEndpointConsumerAnnotation(ctx context.Context, key types.NamespacedName) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var latest v1beta1.AgentEndpoint
		if err := r.Get(ctx, key, &latest); err != nil {
			return client.IgnoreNotFound(err)
		}
		if latest.Annotations[AnnotationEndpointConsumer] == "" {
			return nil
		}
		base := latest.DeepCopy()
		delete(latest.Annotations, AnnotationEndpointConsumer)
		return r.Patch(ctx, &latest, client.MergeFrom(base))
	})
}

// failEndpoint records a terminal-for-this-reconcile failure in status and
// returns the status-write error (nil on success), letting Reconcile return
// cleanly without retry-storming on a misconfigured spec.
func (r *AgentEndpointReconciler) failEndpoint(ctx context.Context, key types.NamespacedName, ep *v1beta1.AgentEndpoint, host, reason string, cause error) error {
	log.FromContext(ctx).Error(cause, "agent endpoint reconcile failed", "name", ep.Name, "reason", reason)
	return r.updateAgentEndpointStatus(ctx, key, func(status *v1beta1.AgentEndpointStatus) {
		status.Phase = v1beta1.AgentEndpointPhaseFailed
		status.URL = r.endpointURL(host)
		status.ObservedGeneration = ep.Generation
		setAgentEndpointCondition(status, metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionFalse,
			Reason:  reason,
			Message: cause.Error(),
		})
	})
}

// endpointURL builds the public URL from the configured gateway base and the
// endpoint host: the gateway's scheme plus the endpoint host (the gateway
// routes by Host header). Empty GatewayURL (tests, unwired deploys) yields
// "https://<host>".
func (r *AgentEndpointReconciler) endpointURL(host string) string {
	scheme := "https"
	if base := strings.TrimRight(r.GatewayURL, "/"); base != "" {
		if u, err := url.Parse(base); err == nil && u.Scheme != "" {
			scheme = u.Scheme
		}
	}
	return scheme + "://" + host
}

func setAgentEndpointCondition(status *v1beta1.AgentEndpointStatus, condition metav1.Condition) {
	condition.LastTransitionTime = metav1.NewTime(time.Now().UTC())
	apimeta.SetStatusCondition(&status.Conditions, condition)
}

// cleanupGatewayResources removes every gateway resource an endpoint can
// create. Every deletion is best-effort and logged: a stuck Console must not
// block CR deletion (the finalizer still releases), matching the ManagedAgent
// deletion pattern.
func (r *AgentEndpointReconciler) cleanupGatewayResources(ctx context.Context, logger logr.Logger, name string) {
	for _, route := range []string{name, name + "-canary"} {
		if err := r.Gateway.DeleteRoute(ctx, route); err != nil {
			logger.Error(err, "delete endpoint route (non-fatal)", "name", route)
		}
	}
	for _, source := range []string{name, name + "-canary"} {
		if err := r.Gateway.DeleteServiceSource(ctx, source); err != nil {
			logger.Error(err, "delete endpoint service source (non-fatal)", "name", source)
		}
	}
	if err := r.Gateway.DeleteConsumer(ctx, name); err != nil {
		logger.Error(err, "delete endpoint consumer (non-fatal)", "name", name)
	}
}

// updateAgentEndpointStatus writes status through a conflict retry, running
// mutate against the latest stored object (annotations included, so callers
// can inspect them alongside status).
func (r *AgentEndpointReconciler) updateAgentEndpointStatus(ctx context.Context, key types.NamespacedName, mutate func(status *v1beta1.AgentEndpointStatus)) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var latest v1beta1.AgentEndpoint
		if err := r.Get(ctx, key, &latest); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		mutate(&latest.Status)
		return r.Status().Update(ctx, &latest)
	})
}

// SetupWithManager registers the reconciler. Release switches arrive as
// spec updates on the endpoint itself; the AgentRelease watch additionally
// re-triggers endpoints when a release's source upstream changes meaning is
// added later (v1 keeps endpoint-driven reconciles only).
func (r *AgentEndpointReconciler) SetupWithManager(mgr ctrl.Manager) (controller.Controller, error) {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1beta1.AgentEndpoint{}).
		Build(r)
}
