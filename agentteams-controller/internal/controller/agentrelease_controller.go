package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// AgentReleaseReconciler reconciles AgentRelease CRs (AgentCore 生产版本发布
// parity): it snapshots the referenced source's spec digest on first
// reconcile, marks the release Deployed once an AgentEndpoint points its
// spec.releaseRef at it, and supersedes older releases of the same source.
//
// The release is immutable by contract: spec changes are not expected after
// creation; the digest is computed exactly once (status.SnapshotDigest empty
// ⇔ not yet snapshotted).
type AgentReleaseReconciler struct {
	client.Client
	// ControllerName scopes list queries to this controller instance's
	// objects (agentteams.io/controller label). Empty lists unscoped
	// (embedded mode).
	ControllerName string
}

// Reconcile drives one AgentRelease toward its observed phase.
func (r *AgentReleaseReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	logger := log.FromContext(ctx)

	var rel v1beta1.AgentRelease
	if err := r.Get(ctx, req.NamespacedName, &rel); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	// Validation: exactly one source ref, and it must resolve.
	sourceKind, sourceName, vErr := validateAgentReleaseSource(&rel)
	if vErr == nil {
		vErr = r.resolveAgentReleaseSource(ctx, &rel, sourceKind, sourceName)
	}
	if vErr != nil {
		return reconcile.Result{}, r.updateAgentReleaseStatus(ctx, req.NamespacedName, func(status *v1beta1.AgentReleaseStatus) {
			status.Phase = v1beta1.AgentReleasePhaseFailed
			status.ObservedGeneration = rel.Generation
			setAgentReleaseCondition(status, metav1.Condition{
				Type:    "Valid",
				Status:  metav1.ConditionFalse,
				Reason:  "InvalidSource",
				Message: vErr.Error(),
			})
		})
	}

	// Snapshot on first reconcile (digest is write-once).
	digest, dErr := r.snapshotDigest(ctx, &rel, sourceKind, sourceName)
	if dErr != nil {
		// Unreachable in practice: validation above resolved the source.
		// Treat as transient and requeue.
		logger.Error(dErr, "agent release snapshot failed", "name", rel.Name)
		return reconcile.Result{RequeueAfter: reconcileRetryDelay}, nil
	}

	// Deployment: is any AgentEndpoint actively serving this release?
	active, endpointName, err := r.findActiveEndpoint(ctx, &rel)
	if err != nil {
		return reconcile.Result{}, err
	}

	// Peer releases of the same source (for supersede bookkeeping).
	peers, err := r.peerReleases(ctx, &rel, sourceKind, sourceName)
	if err != nil {
		return reconcile.Result{}, err
	}

	phase := rel.Status.Phase
	if phase == "" {
		phase = v1beta1.AgentReleasePhasePending
	}
	if active {
		phase = v1beta1.AgentReleasePhaseDeployed
	} else if phase == v1beta1.AgentReleasePhaseDeployed {
		// No endpoint serves this release anymore. If a peer IS being
		// served (a switch happened), this release is superseded; otherwise
		// the endpoint was simply deleted and the last-known phase stands.
		if peerActive := anyPeerActive(peers, rel.Name); peerActive {
			phase = v1beta1.AgentReleasePhaseSuperseded
		}
	}

	var deployedAt *metav1.Time
	if phase == v1beta1.AgentReleasePhaseDeployed {
		// deployedAt is set on first Deployed and never reset (rollback to
		// an older release does not rewrite history).
		if rel.Status.DeployedAt != nil {
			deployedAt = rel.Status.DeployedAt
		} else {
			now := metav1.NewTime(time.Now().UTC())
			deployedAt = &now
		}
	} else {
		deployedAt = rel.Status.DeployedAt
	}

	if err := r.updateAgentReleaseStatus(ctx, req.NamespacedName, func(status *v1beta1.AgentReleaseStatus) {
		if status.SnapshotDigest == "" {
			status.SnapshotDigest = digest
		}
		status.Phase = phase
		status.DeployedAt = deployedAt
		status.ObservedGeneration = rel.Generation
		setAgentReleaseCondition(status, metav1.Condition{
			Type:   "Valid",
			Status: metav1.ConditionTrue,
			Reason: "SourceResolved",
		})
		if active {
			setAgentReleaseCondition(status, metav1.Condition{
				Type:    "Deployed",
				Status:  metav1.ConditionTrue,
				Reason:  "EndpointActive",
				Message: fmt.Sprintf("endpoint %s serves this release", endpointName),
			})
		} else if phase == v1beta1.AgentReleasePhaseSuperseded {
			setAgentReleaseCondition(status, metav1.Condition{
				Type:    "Deployed",
				Status:  metav1.ConditionFalse,
				Reason:  "Superseded",
				Message: "a newer release of the same source is active",
			})
		} else {
			setAgentReleaseCondition(status, metav1.Condition{
				Type:    "Deployed",
				Status:  metav1.ConditionFalse,
				Reason:  "NoActiveEndpoint",
				Message: "no AgentEndpoint references this release as its active release",
			})
		}
	}); err != nil {
		return reconcile.Result{}, err
	}

	// Supersede same-source peer releases that are still Deployed while
	// this release is the active one. Skipped when this release is not the
	// one being served (the peer loop reached us instead).
	if active {
		for i := range peers {
			peer := &peers[i]
			if peer.Name == rel.Name || peer.Status.Phase != v1beta1.AgentReleasePhaseDeployed {
				continue
			}
			key := types.NamespacedName{Namespace: peer.Namespace, Name: peer.Name}
			if err := r.updateAgentReleaseStatus(ctx, key, func(status *v1beta1.AgentReleaseStatus) {
				if status.Phase != v1beta1.AgentReleasePhaseDeployed {
					return
				}
				status.Phase = v1beta1.AgentReleasePhaseSuperseded
				setAgentReleaseCondition(status, metav1.Condition{
					Type:    "Deployed",
					Status:  metav1.ConditionFalse,
					Reason:  "Superseded",
					Message: fmt.Sprintf("release %s is now the active release of the same source", rel.Name),
				})
			}); err != nil {
				return reconcile.Result{}, err
			}
		}
	}

	return reconcile.Result{}, nil
}

// validateAgentReleaseSource enforces the exactly-one-of contract on
// spec.workerRef / spec.managedAgentRef.
func validateAgentReleaseSource(rel *v1beta1.AgentRelease) (kind, name string, err error) {
	w, m := rel.Spec.WorkerRef, rel.Spec.ManagedAgentRef
	switch {
	case w == "" && m == "":
		return "", "", fmt.Errorf("exactly one of spec.workerRef / spec.managedAgentRef must be set (both empty)")
	case w != "" && m != "":
		return "", "", fmt.Errorf("exactly one of spec.workerRef / spec.managedAgentRef must be set (both set)")
	case w != "":
		return "Worker", w, nil
	default:
		return "ManagedAgent", m, nil
	}
}

// resolveAgentReleaseSource checks that the referenced source CR exists.
func (r *AgentReleaseReconciler) resolveAgentReleaseSource(ctx context.Context, rel *v1beta1.AgentRelease, kind, name string) error {
	switch kind {
	case "Worker":
		var w v1beta1.Worker
		if err := r.Get(ctx, types.NamespacedName{Namespace: rel.Namespace, Name: name}, &w); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("referenced Worker %q not found", name)
			}
			return err
		}
	case "ManagedAgent":
		var ma v1beta1.ManagedAgent
		if err := r.Get(ctx, types.NamespacedName{Namespace: rel.Namespace, Name: name}, &ma); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("referenced ManagedAgent %q not found", name)
			}
			return err
		}
	}
	return nil
}

// snapshotDigest computes the sha256 digest of the source's spec JSON. The
// digest freezes what the release captured: it is the rollback anchor —
// switching an endpoint back to this release restores this configuration.
func (r *AgentReleaseReconciler) snapshotDigest(ctx context.Context, rel *v1beta1.AgentRelease, kind, name string) (string, error) {
	if rel.Status.SnapshotDigest != "" {
		return rel.Status.SnapshotDigest, nil
	}
	var spec any
	switch kind {
	case "Worker":
		var w v1beta1.Worker
		if err := r.Get(ctx, types.NamespacedName{Namespace: rel.Namespace, Name: name}, &w); err != nil {
			return "", err
		}
		spec = w.Spec
	case "ManagedAgent":
		var ma v1beta1.ManagedAgent
		if err := r.Get(ctx, types.NamespacedName{Namespace: rel.Namespace, Name: name}, &ma); err != nil {
			return "", err
		}
		spec = ma.Spec
	}
	buf, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("marshal source spec: %w", err)
	}
	sum := sha256.Sum256(buf)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// findActiveEndpoint reports whether any AgentEndpoint in this namespace
// (owned by this controller instance) names this release as its ACTIVE
// spec.releaseRef. The canary ref is deliberately not considered: canary
// traffic does not make a release "deployed" for rollback bookkeeping.
func (r *AgentReleaseReconciler) findActiveEndpoint(ctx context.Context, rel *v1beta1.AgentRelease) (bool, string, error) {
	var endpoints v1beta1.AgentEndpointList
	options := []client.ListOption{client.InNamespace(rel.Namespace)}
	if r.ControllerName != "" {
		options = append(options, client.MatchingLabels{v1beta1.LabelController: r.ControllerName})
	}
	if err := r.List(ctx, &endpoints, options...); err != nil {
		return false, "", err
	}
	for _, ep := range endpoints.Items {
		if ep.Spec.ReleaseRef == rel.Name {
			return true, ep.Name, nil
		}
	}
	return false, "", nil
}

// peerReleases lists other releases (any phase) pointing at the same source.
func (r *AgentReleaseReconciler) peerReleases(ctx context.Context, rel *v1beta1.AgentRelease, kind, name string) ([]v1beta1.AgentRelease, error) {
	var releases v1beta1.AgentReleaseList
	options := []client.ListOption{client.InNamespace(rel.Namespace)}
	if r.ControllerName != "" {
		options = append(options, client.MatchingLabels{v1beta1.LabelController: r.ControllerName})
	}
	if err := r.List(ctx, &releases, options...); err != nil {
		return nil, err
	}
	peers := make([]v1beta1.AgentRelease, 0, len(releases.Items))
	for _, other := range releases.Items {
		if other.Name == rel.Name {
			continue
		}
		if sameAgentReleaseSource(&other, kind, name) {
			peers = append(peers, other)
		}
	}
	return peers, nil
}

func sameAgentReleaseSource(rel *v1beta1.AgentRelease, kind, name string) bool {
	switch kind {
	case "Worker":
		return rel.Spec.WorkerRef == name
	default:
		return rel.Spec.ManagedAgentRef == name
	}
}

// anyPeerActive reports (from a peers snapshot taken at reconcile start)
// whether a different release of the same source is Deployed — the signal
// that a switch occurred and this release should read Superseded.
func anyPeerActive(peers []v1beta1.AgentRelease, self string) bool {
	for i := range peers {
		if peers[i].Name != self && peers[i].Status.Phase == v1beta1.AgentReleasePhaseDeployed {
			return true
		}
	}
	return false
}

func setAgentReleaseCondition(status *v1beta1.AgentReleaseStatus, condition metav1.Condition) {
	condition.LastTransitionTime = metav1.NewTime(time.Now().UTC())
	apimeta.SetStatusCondition(&status.Conditions, condition)
}

// updateAgentReleaseStatus writes status through a conflict retry, running
// mutate against the latest stored object.
func (r *AgentReleaseReconciler) updateAgentReleaseStatus(ctx context.Context, key types.NamespacedName, mutate func(*v1beta1.AgentReleaseStatus)) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var latest v1beta1.AgentRelease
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

// agentReleaseEndpointRequests maps AgentEndpoint events to the release(s)
// they reference (active + canary) so a release switch re-reconciles both
// the newly targeted release and the one losing traffic.
func agentReleaseEndpointRequests(_ context.Context, obj client.Object) []reconcile.Request {
	ep, ok := obj.(*v1beta1.AgentEndpoint)
	if !ok {
		return nil
	}
	requests := make([]reconcile.Request, 0, 2)
	if ep.Spec.ReleaseRef != "" {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
			Namespace: ep.Namespace, Name: ep.Spec.ReleaseRef}})
	}
	if ep.Spec.Canary != nil && ep.Spec.Canary.ReleaseRef != "" && ep.Spec.Canary.ReleaseRef != ep.Spec.ReleaseRef {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
			Namespace: ep.Namespace, Name: ep.Spec.Canary.ReleaseRef}})
	}
	return requests
}

// SetupWithManager registers the reconciler and wires the AgentEndpoint
// watch (release activation/supersede is endpoint-driven).
func (r *AgentReleaseReconciler) SetupWithManager(mgr ctrl.Manager) (controller.Controller, error) {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1beta1.AgentRelease{}).
		Watches(&v1beta1.AgentEndpoint{}, handler.EnqueueRequestsFromMapFunc(agentReleaseEndpointRequests)).
		Build(r)
}
