package controller

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// AnnotationAgentPoolLastScale records the RFC 3339 timestamp of the last
	// scale-in action (annotate-for-drain or delete). The stabilization window
	// below keeps scale-in from flapping when session counts oscillate.
	AnnotationAgentPoolLastScale = "agentteams.io/last-scale"

	agentPoolDefaultMinReplicas       int32 = 1
	agentPoolDefaultMaxReplicas       int32 = 10
	agentPoolDefaultSessionsPerWorker int32 = 3

	// agentPoolScaleInStabilization is the minimum interval between two
	// scale-in actions on the same pool.
	agentPoolScaleInStabilization = time.Minute
)

// AgentPoolReconciler reconciles AgentPool CRs (AgentCore 自动弹性 parity). It
// maintains Worker CRs named "<pool>-0", "<pool>-1", ... from
// spec.template, scales out when the Active session density exceeds
// spec.scaleOn.activeSessionsPerWorker, and scales in gradually: surplus
// workers still serving Active sessions are annotated
// agentteams.io/draining=true (they stop receiving new assignments) and are
// deleted once their sessions drain, at most one worker per reconcile and only
// after a stabilization window. Session→worker assignment inside the pool is
// also this reconciler's job (sessions with an empty status.assignedWorker are
// bound to a non-draining member) — the session reconciler deliberately never
// touches that field.
type AgentPoolReconciler struct {
	client.Client
	Namespace string
	// ControllerName, when non-empty, is stamped as the
	// agentteams.io/controller label on member Workers so the informer cache
	// (which scopes Workers by this label in incluster mode) sees them.
	ControllerName string
	// Now returns the current time; defaults to time.Now. Tests inject a
	// fixed clock to exercise the scale-in stabilization window.
	Now func() time.Time
}

func (r *AgentPoolReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// SetupWithManager registers the reconciler with the manager. Member Worker
// and AgentSession events (both carry the agentteams.io/pool label) enqueue
// the owning pool.
func (r *AgentPoolReconciler) SetupWithManager(mgr ctrl.Manager) (controller.Controller, error) {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1beta1.AgentPool{}).
		Watches(&v1beta1.Worker{}, handler.EnqueueRequestsFromMapFunc(r.labeledObjectToPool)).
		Watches(&v1beta1.AgentSession{}, handler.EnqueueRequestsFromMapFunc(r.labeledObjectToPool)).
		Build(r)
}

// labeledObjectToPool maps a labeled Worker/AgentSession event back to the
// pool named by its agentteams.io/pool label.
func (r *AgentPoolReconciler) labeledObjectToPool(_ context.Context, obj client.Object) []reconcile.Request {
	pool := obj.GetLabels()[v1beta1.LabelAgentSessionPool]
	if pool == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: obj.GetNamespace(), Name: pool}}}
}

// Reconcile converges the pool's member set and status. All mutations are
// idempotent merge patches computed from freshly read objects; beyond count
// reconciliation the reconciler never fights a user's manual worker edits.
func (r *AgentPoolReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	logger := log.FromContext(ctx)

	var pool v1beta1.AgentPool
	if err := r.Get(ctx, req.NamespacedName, &pool); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	var workers v1beta1.WorkerList
	if err := r.List(ctx, &workers,
		client.InNamespace(pool.Namespace),
		client.MatchingLabels{v1beta1.LabelAgentSessionPool: pool.Name},
	); err != nil {
		return reconcile.Result{}, err
	}

	var sessions v1beta1.AgentSessionList
	if err := r.List(ctx, &sessions,
		client.InNamespace(pool.Namespace),
		client.MatchingLabels{v1beta1.LabelAgentSessionPool: pool.Name},
	); err != nil {
		return reconcile.Result{}, err
	}

	active, activeByWorker := countActiveSessions(&sessions)
	desired := desiredAgentPoolReplicas(&pool, active)

	members := poolMemberIndexMap(pool.Name, &workers)

	// Scale-out is unbounded per reconcile: fill the lowest missing indices
	// until the desired count is reached.
	for i := 0; i < int(desired); i++ {
		if _, ok := members[i]; ok {
			continue
		}
		member := r.buildMember(&pool, i)
		if err := r.Create(ctx, member); err != nil && !apierrors.IsAlreadyExists(err) {
			return reconcile.Result{}, fmt.Errorf("create pool member %s: %w", member.Name, err)
		}
		members[i] = member
	}

	// Assignment pass: bind Active sessions to live members before any
	// scale-in decision. Without it status.assignedWorker stays empty —
	// sessions are never routed and scale-in sees every member as idle.
	if err := r.assignSessions(ctx, &pool, members, &sessions); err != nil {
		return reconcile.Result{}, fmt.Errorf("assign pool sessions: %w", err)
	}
	_, activeByWorker = countActiveSessions(&sessions)

	// Scale-in: at most one worker per reconcile, gated by the stabilization
	// window recorded in the pool's last-scale annotation.
	if scaled, err := r.reconcileScaleIn(ctx, &pool, members, activeByWorker, desired); err != nil {
		return reconcile.Result{}, err
	} else if scaled {
		logger.Info("pool scale-in step", "pool", pool.Name, "members", len(members), "desired", desired)
	}

	// Re-list after mutations so status reflects the live member set.
	if err := r.List(ctx, &workers,
		client.InNamespace(pool.Namespace),
		client.MatchingLabels{v1beta1.LabelAgentSessionPool: pool.Name},
	); err != nil {
		return reconcile.Result{}, err
	}
	statusBase := client.MergeFrom(pool.DeepCopy())
	r.updateStatus(&pool, &workers, active, desired)
	if err := r.Status().Patch(ctx, &pool, statusBase); err != nil {
		logger.Error(err, "patch agent pool status", "name", pool.Name)
		return reconcile.Result{}, err
	}
	return reconcile.Result{}, nil
}

// reconcileScaleIn removes at most one surplus member. Workers still serving
// Active sessions are annotated agentteams.io/draining=true instead of being
// deleted; deletion happens only once their sessions have drained. Returns
// true when any scale-in action (annotate or delete) was taken.
func (r *AgentPoolReconciler) reconcileScaleIn(ctx context.Context, pool *v1beta1.AgentPool, members map[int]*v1beta1.Worker, activeByWorker map[string]int, desired int32) (bool, error) {
	if int32(len(members)) <= desired {
		return false, nil
	}
	if !r.scaleInDue(pool) {
		return false, nil
	}

	// Highest index first so the most recently added members leave first.
	indices := make([]int, 0, len(members))
	for idx := range members {
		indices = append(indices, idx)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(indices)))

	// Prefer finishing an already-draining member with no sessions left; it
	// is the cheapest, safest deletion.
	for _, idx := range indices {
		w := members[idx]
		if w.Annotations[v1beta1.AnnotationAgentPoolDraining] != "true" {
			continue
		}
		if activeByWorker[w.Name] > 0 {
			continue
		}
		if err := r.Delete(ctx, w); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("delete drained pool member %s: %w", w.Name, err)
		}
		return true, r.stampLastScale(ctx, pool)
	}

	// Otherwise act on the highest-index surplus member: annotate when it
	// still serves sessions, delete when it is idle.
	idx := indices[0]
	w := members[idx]
	if activeByWorker[w.Name] > 0 {
		if w.Annotations[v1beta1.AnnotationAgentPoolDraining] == "true" {
			return false, nil // already draining; nothing to do this round
		}
		base := w.DeepCopy()
		if w.Annotations == nil {
			w.Annotations = map[string]string{}
		}
		w.Annotations[v1beta1.AnnotationAgentPoolDraining] = "true"
		if err := r.Patch(ctx, w, client.MergeFrom(base)); err != nil {
			return false, fmt.Errorf("annotate draining pool member %s: %w", w.Name, err)
		}
		return true, r.stampLastScale(ctx, pool)
	}
	if err := r.Delete(ctx, w); err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("delete idle pool member %s: %w", w.Name, err)
	}
	return true, r.stampLastScale(ctx, pool)
}

// scaleInDue reports whether the stabilization window since the last scale-in
// action has elapsed. A missing or unparsable annotation counts as due.
func (r *AgentPoolReconciler) scaleInDue(pool *v1beta1.AgentPool) bool {
	raw := pool.Annotations[AnnotationAgentPoolLastScale]
	if raw == "" {
		return true
	}
	last, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return true
	}
	return r.now().Sub(last) >= agentPoolScaleInStabilization
}

// stampLastScale records the current time in the pool's last-scale annotation
// so the next scale-in action waits out the stabilization window. Patch
// conflicts are retried on the next reconcile; a failed stamp never blocks
// the action that already happened.
func (r *AgentPoolReconciler) stampLastScale(ctx context.Context, pool *v1beta1.AgentPool) error {
	base := pool.DeepCopy()
	if pool.Annotations == nil {
		pool.Annotations = map[string]string{}
	}
	pool.Annotations[AnnotationAgentPoolLastScale] = r.now().UTC().Format(time.RFC3339)
	if err := r.Patch(ctx, pool, client.MergeFrom(base)); err != nil && !apierrors.IsConflict(err) {
		return fmt.Errorf("stamp last scale on pool %s: %w", pool.Name, err)
	}
	return nil
}

// buildMember renders the pool member Worker for the given index: the
// template fields mapped onto WorkerSpec, the pool label, an optional
// team-name annotation, and an OwnerReference so pool deletion cascades.
func (r *AgentPoolReconciler) buildMember(pool *v1beta1.AgentPool, index int) *v1beta1.Worker {
	tpl := pool.Spec.Template
	labels := map[string]string{v1beta1.LabelAgentSessionPool: pool.Name}
	if r.ControllerName != "" {
		labels[v1beta1.LabelController] = r.ControllerName
	}
	var annotations map[string]string
	if pool.Spec.TeamRef != "" {
		annotations = map[string]string{v1beta1.AnnotationWorkerTeamName: pool.Spec.TeamRef}
	}
	ownerRef := true
	return &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{
			Name:        poolMemberName(pool.Name, index),
			Namespace:   pool.Namespace,
			Labels:      labels,
			Annotations: annotations,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         v1beta1.SchemeGroupVersion.String(),
				Kind:               "AgentPool",
				Name:               pool.Name,
				UID:                pool.UID,
				Controller:         &ownerRef,
				BlockOwnerDeletion: &ownerRef,
			}},
		},
		Spec: v1beta1.WorkerSpec{
			ApprovalMode:  tpl.ApprovalMode,
			Model:         tpl.Model,
			ModelProvider: tpl.ModelProvider,
			Runtime:       tpl.Runtime,
			Image:         tpl.Image,
			Resources:     tpl.Resources,
			McpServers:    tpl.MCPServers,
		},
	}
}

// updateStatus writes the member list, counts, phase, observedGeneration and
// Ready condition into the pool status in place.
func (r *AgentPoolReconciler) updateStatus(pool *v1beta1.AgentPool, workers *v1beta1.WorkerList, active, desired int32) {
	names := make([]string, 0, len(workers.Items))
	for i := range workers.Items {
		names = append(names, workers.Items[i].Name)
	}
	sort.Strings(names)

	pool.Status.Replicas = int32(len(workers.Items))
	pool.Status.ActiveSessions = active
	pool.Status.Workers = names
	pool.Status.ObservedGeneration = pool.Generation

	phase := v1beta1.AgentPoolPhasePending
	reason := "Scaling"
	if int32(len(workers.Items)) == desired && allIndicesPresent(poolMemberIndexMap(pool.Name, workers), desired) {
		phase = v1beta1.AgentPoolPhaseReady
		reason = "AllMembersPresent"
	}
	pool.Status.Phase = phase

	condStatus := metav1.ConditionFalse
	if phase == v1beta1.AgentPoolPhaseReady {
		condStatus = metav1.ConditionTrue
	}
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             condStatus,
		Reason:             reason,
		Message:            fmt.Sprintf("%d of %d desired members present, %d active sessions", len(workers.Items), desired, active),
		ObservedGeneration: pool.Generation,
	})
}

// desiredAgentPoolReplicas computes the target member count: start from
// spec.size.replicas (default minReplicas, itself default 1), scale out to
// ceil(activeSessions/targetDensity) when the density is exceeded, then clamp
// to [minReplicas, maxReplicas] (defaults 1 and 10).
func desiredAgentPoolReplicas(pool *v1beta1.AgentPool, active int32) int32 {
	min := agentPoolDefaultMinReplicas
	if pool.Spec.Size.MinReplicas != nil {
		min = *pool.Spec.Size.MinReplicas
	}
	max := agentPoolDefaultMaxReplicas
	if pool.Spec.Size.MaxReplicas != nil {
		max = *pool.Spec.Size.MaxReplicas
	}
	if min < 0 {
		min = 0
	}
	if max < min {
		max = min
	}

	desired := min
	if pool.Spec.Size.Replicas != nil {
		desired = *pool.Spec.Size.Replicas
	}
	target := agentPoolDefaultSessionsPerWorker
	if pool.Spec.ScaleOn.ActiveSessionsPerWorker != nil {
		target = *pool.Spec.ScaleOn.ActiveSessionsPerWorker
	}
	if target > 0 && active > desired*target {
		desired = (active + target - 1) / target
	}
	if desired < min {
		desired = min
	}
	if desired > max {
		desired = max
	}
	return desired
}

// countActiveSessions returns the total Active session count and the per-worker
// breakdown keyed by status.assignedWorker.
func countActiveSessions(sessions *v1beta1.AgentSessionList) (int32, map[string]int) {
	var active int32
	byWorker := map[string]int{}
	for i := range sessions.Items {
		s := &sessions.Items[i]
		if s.Status.Phase != v1beta1.AgentSessionPhaseActive {
			continue
		}
		active++
		if s.Status.AssignedWorker != "" {
			byWorker[s.Status.AssignedWorker]++
		}
	}
	return active, byWorker
}

// assignSessions binds every Active pool session with no (or a lost)
// assignment to a live, non-draining member, least-loaded first. Sessions
// pinned to a draining or deleted member are moved so drain can finish.
// The in-list items are updated in place so the caller's re-count sees the
// new assignments without a re-list.
func (r *AgentPoolReconciler) assignSessions(ctx context.Context, pool *v1beta1.AgentPool, members map[int]*v1beta1.Worker, sessions *v1beta1.AgentSessionList) error {
	candidates := make([]*v1beta1.Worker, 0, len(members))
	for _, w := range members {
		if !w.DeletionTimestamp.IsZero() {
			continue
		}
		if w.Annotations[v1beta1.AnnotationAgentPoolDraining] == "true" {
			continue
		}
		candidates = append(candidates, w)
	}
	if len(candidates) == 0 {
		return nil // no healthy member: keep whatever assignment exists
	}
	loads := map[string]int{}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Name < candidates[j].Name })
	for i := range sessions.Items {
		s := &sessions.Items[i]
		if s.Spec.PoolRef != pool.Name || s.Status.Phase != v1beta1.AgentSessionPhaseActive {
			continue
		}
		if s.Status.AssignedWorker != "" {
			pinned := false
			for _, w := range candidates {
				if w.Name == s.Status.AssignedWorker {
					pinned = true
					break
				}
			}
			if pinned {
				loads[s.Status.AssignedWorker]++
				continue
			}
		}
		// Least-loaded member wins; names are the deterministic tiebreak.
		pick := candidates[0]
		for _, w := range candidates[1:] {
			if loads[w.Name] < loads[pick.Name] {
				pick = w
			}
		}
		if err := r.patchSessionAssignment(ctx, s, pick.Name); err != nil {
			return err
		}
		s.Status.AssignedWorker = pick.Name
		loads[pick.Name]++
	}
	return nil
}

// patchSessionAssignment writes status.assignedWorker with bounded
// conflict retry; already-assigned sessions are a no-op.
func (r *AgentPoolReconciler) patchSessionAssignment(ctx context.Context, s *v1beta1.AgentSession, worker string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cur v1beta1.AgentSession
		if err := r.Get(ctx, client.ObjectKeyFromObject(s), &cur); err != nil {
			return err
		}
		if cur.Status.AssignedWorker == worker {
			return nil
		}
		base := client.MergeFrom(cur.DeepCopy())
		cur.Status.AssignedWorker = worker
		return r.Status().Patch(ctx, &cur, base)
	})
}

// poolMemberName renders the canonical member name "<pool>-<index>".
func poolMemberName(poolName string, index int) string {
	return fmt.Sprintf("%s-%d", poolName, index)
}

// poolMemberIndexMap indexes the given workers by their parsed pool member
// index, skipping workers whose name does not follow the "<pool>-N" pattern
// (e.g. user-created workers that merely carry the pool label).
func poolMemberIndexMap(poolName string, workers *v1beta1.WorkerList) map[int]*v1beta1.Worker {
	out := make(map[int]*v1beta1.Worker, len(workers.Items))
	for i := range workers.Items {
		idx, ok := parsePoolMemberIndex(poolName, workers.Items[i].Name)
		if !ok {
			continue
		}
		out[idx] = &workers.Items[i]
	}
	return out
}

// allIndicesPresent reports whether every index in [0, desired) is occupied.
func allIndicesPresent(members map[int]*v1beta1.Worker, desired int32) bool {
	for i := int32(0); i < desired; i++ {
		if _, ok := members[int(i)]; !ok {
			return false
		}
	}
	return true
}

func parsePoolMemberIndex(poolName, workerName string) (int, bool) {
	suffix, ok := strings.CutPrefix(workerName, poolName+"-")
	if !ok || suffix == "" {
		return 0, false
	}
	idx, err := strconv.Atoi(suffix)
	if err != nil || idx < 0 {
		return 0, false
	}
	return idx, true
}
