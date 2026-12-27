package controller

import (
	"context"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// AgentSessionFinalizer is the finalizer placed on AgentSession CRs. The
	// pool label bookkeeping it guards is maintained on the AgentPool side
	// (sessions are list-matched by label), so removal is the entire cleanup.
	AgentSessionFinalizer = "agentteams.io/agent-session-finalizer"

	// AnnotationAgentSessionLastActivity lets API callers bump a session's
	// last-activity timestamp without racing a status write: the reconciler
	// copies a well-formed RFC 3339 value from this annotation into
	// status.lastActivity and leaves phase transitions to the timeout logic.
	AnnotationAgentSessionLastActivity = "agentteams.io/last-activity"

	// defaultAgentSessionIdleTimeoutSeconds is the Active→Idle timeout when
	// spec.idleTimeoutSeconds is unset.
	defaultAgentSessionIdleTimeoutSeconds int32 = 1800
)

// AgentSessionReconciler reconciles AgentSession CRs (AgentCore Session 管理
// parity). It owns only the idle lifecycle: a session is created Active, becomes
// Idle after spec.idleTimeoutSeconds without activity, and is Closed only by an
// explicit API/status action. Assignment of pool sessions to concrete pool
// workers is the AgentPoolReconciler's job — this reconciler never writes
// status.assignedWorker, so the two reconcilers cannot fight each other.
type AgentSessionReconciler struct {
	client.Client
	Namespace string
	// Now returns the current time; defaults to time.Now. Tests inject a
	// fixed clock to exercise idle transitions deterministically.
	Now func() time.Time
}

func (r *AgentSessionReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// SetupWithManager registers the reconciler with the manager.
func (r *AgentSessionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1beta1.AgentSession{}).
		Complete(r)
}

// Reconcile drives the session idle lifecycle and finalizer bookkeeping.
// It is idempotent: every status write is a merge patch computed from the
// freshly read object, and phase transitions only ever go forward
// (Active→Idle) or come from explicit caller status updates.
func (r *AgentSessionReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	logger := log.FromContext(ctx)

	var session v1beta1.AgentSession
	if err := r.Get(ctx, req.NamespacedName, &session); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	// Deletion: the finalizer guards pool label-usage bookkeeping, which the
	// AgentPool reconciler derives from live lists rather than stored state,
	// so there is nothing to clean up — dropping the finalizer is the whole
	// job.
	if !session.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(&session, AgentSessionFinalizer) {
			base := session.DeepCopy()
			controllerutil.RemoveFinalizer(&session, AgentSessionFinalizer)
			if err := r.Patch(ctx, &session, client.MergeFrom(base)); err != nil && !apierrors.IsNotFound(err) {
				return reconcile.Result{}, err
			}
		}
		return reconcile.Result{}, nil
	}

	if !controllerutil.ContainsFinalizer(&session, AgentSessionFinalizer) {
		base := session.DeepCopy()
		controllerutil.AddFinalizer(&session, AgentSessionFinalizer)
		if err := r.Patch(ctx, &session, client.MergeFrom(base)); err != nil {
			return reconcile.Result{}, err
		}
	}

	statusBase := client.MergeFrom(session.DeepCopy())
	oldStatus := session.Status
	r.reconcileStatus(&session)
	if equality.Semantic.DeepEqual(oldStatus, session.Status) {
		return reconcile.Result{}, nil
	}
	if err := r.Status().Patch(ctx, &session, statusBase); err != nil {
		logger.Error(err, "patch agent session status", "name", session.Name, "phase", session.Status.Phase)
		return reconcile.Result{}, err
	}
	return reconcile.Result{}, nil
}

// reconcileStatus computes the desired status in place. Phase transitions are
// one-way (Idle sessions never serve new assignments and are revived only by an
// explicit caller status update); the reconciler never closes a session on its
// own.
func (r *AgentSessionReconciler) reconcileStatus(session *v1beta1.AgentSession) {
	now := r.now()
	st := &session.Status

	// Creation default: a session starts with lastActivity=now so a freshly
	// created session is not immediately judged idle.
	if st.LastActivity == nil {
		t := metav1.NewTime(now)
		st.LastActivity = &t
	}

	// Callers bump activity through the annotation (cheap, conflict-free);
	// the handler documents the status-update path as the authoritative one.
	if raw := session.Annotations[AnnotationAgentSessionLastActivity]; raw != "" {
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			mt := metav1.NewTime(t)
			if !st.LastActivity.Time.Equal(t) {
				st.LastActivity = &mt
			}
		}
	}

	phase := st.Phase
	if phase == "" {
		phase = v1beta1.AgentSessionPhaseActive
	}
	timeout := defaultAgentSessionIdleTimeoutSeconds
	if session.Spec.IdleTimeoutSeconds != nil && *session.Spec.IdleTimeoutSeconds > 0 {
		timeout = *session.Spec.IdleTimeoutSeconds
	}
	if phase == v1beta1.AgentSessionPhaseActive && st.LastActivity != nil {
		if now.Sub(st.LastActivity.Time) > time.Duration(timeout)*time.Second {
			phase = v1beta1.AgentSessionPhaseIdle
		}
	}
	st.Phase = phase
	st.ObservedGeneration = session.Generation

	condStatus := metav1.ConditionTrue
	reason := "Active"
	switch phase {
	case v1beta1.AgentSessionPhaseIdle:
		condStatus = metav1.ConditionFalse
		reason = "Idle"
	case v1beta1.AgentSessionPhaseClosed:
		condStatus = metav1.ConditionFalse
		reason = "Closed"
	}
	apimeta.SetStatusCondition(&st.Conditions, metav1.Condition{
		Type:               "Active",
		Status:             condStatus,
		Reason:             reason,
		Message:            "session phase is " + phase,
		ObservedGeneration: session.Generation,
	})
}
