// AgentImage reconciler (design doc §6): turns an AgentImage CR into a Kaniko
// executor Job, watches the Job, and projects the build outcome (phase,
// imageRef, digest, lastError) back onto the CR status. AgentCore "高代码
// Agent 自定义镜像托管" parity.
//
// Build-context note (v1): the Job uses Kaniko's native git context
// (`--context=git://<url>#<ref>`) plus `--context-sub-path` for contextDir.
// If a deployment needs auth'd git or submodule support, add a git-clone init
// container and switch --context to a shared emptyDir instead — keep this
// reconciler's contract (one Job named build-<cr>) unchanged either way.
//
// Digest note (v1): a real deployment typically passes
// `--image-name-with-digest-file=/tmp/digest` with an emptyDir and publishes
// the digest via a completion hook; here the digest is read best-effort from
// the build pod's `agentteams.io/digest` annotation. When the annotation is
// absent the digest stays empty and the build still reports Succeeded — a
// missing digest must not fail a build that pushed successfully.
package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// agentImageFinalizer lets the reconciler finish observing a deleting CR
	// before the API server drops it. The build Job GCs with the CR through
	// its owner reference, so finalization needs no external cleanup.
	agentImageFinalizer = "agentteams.io/agentimage-finalizer"

	// AnnotationAgentImageSpecHash records the spec hash of the build that
	// produced (or is producing) the current status. A spec edit after a
	// finished build must trigger a fresh build — otherwise status.imageRef
	// would describe an image (e.g. tag) that was never pushed.
	AnnotationAgentImageSpecHash = "agentteams.io/agentimage-spec-hash"

	// agentImageDigestAnnotation carries the pushed image digest from the
	// build pod to the reconciler (see package doc for the v1 caveat).
	agentImageDigestAnnotation = "agentteams.io/digest"

	// Job bounds (guardrail 4: every long operation has an explicit bound).
	agentImageJobTTLSeconds     int32 = 3600
	agentImageJobBackoffLimit   int32 = 1
	agentImageJobDeadlineSecond int64 = 1800

	// agentImageRequeueWhileBuilding polls an active build at this interval.
	agentImageRequeueWhileBuilding = 15 * time.Second

	// agentImageMaxLastError bounds status.lastError (defensive truncation).
	agentImageMaxLastError = 500
)

// defaultAgentImageBuilderImage is used when BuilderImage is unset (wired to a
// flag at integration).
const defaultAgentImageBuilderImage = "gcr.io/kaniko-project/executor:latest"

// AgentImageReconciler reconciles AgentImage CRs into Kaniko build Jobs.
type AgentImageReconciler struct {
	Client client.Client
	// APIReader reads Secrets straight from the API server (uncached), so a
	// dockerconfig created moments before the AgentImage is visible.
	// Falls back to Client when nil. Only the Secret's existence is checked —
	// Secret material is never read into the Job spec or logs.
	APIReader    client.Reader
	Scheme       *runtime.Scheme
	BuilderImage string
	// BuilderServiceAccount names the ServiceAccount the build Job pods run
	// as (Helm imageBuilder.serviceAccount). Empty runs as the namespace
	// default. Kaniko pushes with the mounted dockerconfig, so this is a
	// cluster-policy knob, not a registry-auth one.
	BuilderServiceAccount string
}

// jobNameFor derives the deterministic build Job name for a CR.
func jobNameFor(cr *v1beta1.AgentImage) string {
	return "build-" + cr.Name
}

// pushTag returns the push tag, defaulting to "latest".
func pushTag(cr *v1beta1.AgentImage) string {
	if cr.Spec.Push.Tag == "" {
		return "latest"
	}
	return cr.Spec.Push.Tag
}

// specHashFor fingerprints every build input (spec + executor image) so a
// post-build spec edit is detected and rebuilt instead of misreported.
func specHashFor(cr *v1beta1.AgentImage, builderImage string) string {
	specJSON, _ := json.Marshal(cr.Spec)
	sum := sha256.Sum256(append([]byte(builderImage+"\x00"), specJSON...))
	return hex.EncodeToString(sum[:])[:16]
}

// imageRefFor renders the fully qualified pushed reference.
func imageRefFor(cr *v1beta1.AgentImage) string {
	return cr.Spec.Push.Image + ":" + pushTag(cr)
}

// builderImage resolves the executor image override.
func (r *AgentImageReconciler) builderImage() string {
	if r.BuilderImage != "" {
		return r.BuilderImage
	}
	return defaultAgentImageBuilderImage
}

// +kubebuilder:rbac:groups=agentteams.io,resources=agentimages,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=agentteams.io,resources=agentimages/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch

// Reconcile drives one AgentImage toward its built state. Idempotent: every
// path is safe to re-run — the Job is created once (deterministic name),
// status writes are compare-then-write, and terminal phases stop requeuing.
func (r *AgentImageReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	logger := log.FromContext(ctx).WithName("agentimage")
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}

	var cr v1beta1.AgentImage
	if err := r.Client.Get(ctx, req.NamespacedName, &cr); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	// Deletion: no external resources beyond the owned Job, so finalization is
	// just dropping our finalizer.
	if !cr.DeletionTimestamp.IsZero() {
		if controllerutil.RemoveFinalizer(&cr, agentImageFinalizer) {
			if err := r.Client.Update(ctx, &cr); err != nil {
				return reconcile.Result{}, fmt.Errorf("remove finalizer: %w", err)
			}
		}
		return reconcile.Result{}, nil
	}
	if controllerutil.AddFinalizer(&cr, agentImageFinalizer) {
		if err := r.Client.Update(ctx, &cr); err != nil {
			return reconcile.Result{}, fmt.Errorf("add finalizer: %w", err)
		}
		// Re-read: the update bumped resourceVersion and we proceed with the
		// fresh object on the next pass.
		return reconcile.Result{}, nil
	}

	jobName := jobNameFor(&cr)
	var job batchv1.Job
	jobErr := r.Client.Get(ctx, types.NamespacedName{Name: jobName, Namespace: cr.Namespace}, &job)

	// Spec drift: a finished build (or terminal status) describes an image
	// built from an OLDER spec. Rebuild from the current spec instead of
	// reporting a stale outcome. An absent annotation means a pre-upgrade
	// CR — trusted once, stamped on its next build.
	if applied := cr.Annotations[AnnotationAgentImageSpecHash]; applied != "" && applied != specHashFor(&cr, r.builderImage()) {
		jobDone := false
		if jobErr == nil {
			for _, c := range job.Status.Conditions {
				if c.Type == batchv1.JobComplete && c.Status == corev1.ConditionTrue {
					jobDone = true
					break
				}
			}
		}
		if cr.Status.Phase == v1beta1.AgentImagePhaseSucceeded || cr.Status.Phase == v1beta1.AgentImagePhaseFailed || jobDone {
			if jobErr == nil {
				if err := r.Client.Delete(ctx, &job); err != nil && !apierrors.IsNotFound(err) {
					return reconcile.Result{}, fmt.Errorf("delete stale build job %s: %w", jobName, err)
				}
			}
			return r.startBuild(ctx, logger, reader, &cr, jobName)
		}
	}

	switch {
	case apierrors.IsNotFound(jobErr):
		// Job disappeared: recreate only while we never observed a terminal
		// phase (TTL GC of a finished Job must not resurrect the build).
		switch cr.Status.Phase {
		case v1beta1.AgentImagePhaseSucceeded, v1beta1.AgentImagePhaseFailed:
			return reconcile.Result{}, nil
		case v1beta1.AgentImagePhaseBuilding:
			// Was building and the Job is gone (manual delete or TTL race):
			// surface it instead of silently restarting.
			return reconcile.Result{}, r.fail(ctx, &cr, "build job %q disappeared while building", jobName)
		}
		return r.startBuild(ctx, logger, reader, &cr, jobName)

	case jobErr != nil:
		return reconcile.Result{}, fmt.Errorf("get build job: %w", jobErr)
	}

	// Job exists: project its state onto the CR.
	var failedCond, completeCond *batchv1.JobCondition
	for i := range job.Status.Conditions {
		switch job.Status.Conditions[i].Type {
		case batchv1.JobFailed:
			failedCond = &job.Status.Conditions[i]
		case batchv1.JobComplete:
			completeCond = &job.Status.Conditions[i]
		}
	}
	if failedCond != nil {
		lastError := failedCond.Message
		if len(lastError) > agentImageMaxLastError {
			lastError = lastError[:agentImageMaxLastError]
		}
		return reconcile.Result{}, r.fail(ctx, &cr, "build job failed: %s", lastError)
	}
	if completeCond != nil || job.Status.CompletionTime != nil {
		return reconcile.Result{}, r.succeed(ctx, logger, &cr, jobName)
	}
	// Still running: record Building and poll with an explicit bound.
	if cr.Status.Phase != v1beta1.AgentImagePhaseBuilding {
		if err := r.setPhase(ctx, &cr, v1beta1.AgentImagePhaseBuilding, "", "", jobName, "Building", "build job %s is running", jobName); err != nil {
			return reconcile.Result{}, err
		}
	}
	return reconcile.Result{RequeueAfter: agentImageRequeueWhileBuilding}, nil
}

// startBuild validates the dockerconfig Secret (existence only — Secret
// material is never read or logged), creates the Kaniko Job, and marks the CR
// Building. A missing Secret is a terminal spec failure, not a retryable one.
func (r *AgentImageReconciler) startBuild(ctx context.Context, logger logr.Logger, reader client.Reader, cr *v1beta1.AgentImage, jobName string) (reconcile.Result, error) {
	secretRef := cr.Spec.Push.SecretRef
	// The build Job mounts the Secret by name in the CR's namespace; a
	// cross-namespace reference would validate here and then hang the pod
	// in CreateContainerConfigError — fail fast instead.
	if secretRef.Namespace != "" && secretRef.Namespace != cr.Namespace {
		return reconcile.Result{}, r.fail(ctx, cr, "push.secretRef.namespace must be %q (build Jobs mount Secrets from the CR's namespace)", cr.Namespace)
	}
	secretNS := cr.Namespace
	secretKey := secretRef.Key
	if secretKey == "" {
		secretKey = ".dockerconfigjson"
	}
	var secret corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{Name: secretRef.Name, Namespace: secretNS}, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("dockerconfig secret missing for AgentImage build; failing CR",
				"agentImage", cr.Name, "secret", secretRef.Name, "secretNamespace", secretNS)
			return reconcile.Result{}, r.fail(ctx, cr, "push.secretRef secret %q not found in namespace %q", secretRef.Name, secretNS)
		}
		return reconcile.Result{}, fmt.Errorf("get dockerconfig secret %s/%s: %w", secretNS, secretRef.Name, err)
	}

	job := r.buildJob(cr, jobName, secretKey)
	if err := controllerutil.SetControllerReference(cr, job, r.Scheme); err != nil {
		return reconcile.Result{}, fmt.Errorf("set owner reference on build job: %w", err)
	}
	if err := r.Client.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return reconcile.Result{}, fmt.Errorf("create build job %s: %w", jobName, err)
	}
	// Stamp which spec this build reflects; the next reconcile detects
	// drift between this hash and the live spec.
	if hash := specHashFor(cr, r.builderImage()); cr.Annotations[AnnotationAgentImageSpecHash] != hash {
		base := client.MergeFrom(cr.DeepCopy())
		if cr.Annotations == nil {
			cr.Annotations = map[string]string{}
		}
		cr.Annotations[AnnotationAgentImageSpecHash] = hash
		if err := r.Client.Patch(ctx, cr, base); err != nil {
			return reconcile.Result{}, fmt.Errorf("stamp build spec hash: %w", err)
		}
	}
	if err := r.setPhase(ctx, cr, v1beta1.AgentImagePhaseBuilding, "", "", jobName, "Building", "build job %s created", jobName); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: agentImageRequeueWhileBuilding}, nil
}

// buildJob renders the Kaniko executor Job. All values come from the CR spec;
// the Secret contributes its name/key only — never its data.
func (r *AgentImageReconciler) buildJob(cr *v1beta1.AgentImage, jobName, secretKey string) *batchv1.Job {
	gitRef := cr.Spec.Source.Git.Ref
	if gitRef == "" {
		gitRef = "HEAD"
	}
	dockerfile := cr.Spec.Source.Dockerfile
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	// Kaniko resolves --dockerfile against the context root; the git context
	// root is the repo, so a contextDir moves the Dockerfile path along.
	if cr.Spec.Source.ContextDir != "" {
		dockerfile = path.Join(cr.Spec.Source.ContextDir, dockerfile)
	}

	args := []string{
		"--context=git://" + cr.Spec.Source.Git.URL + "#" + gitRef,
		"--dockerfile=" + dockerfile,
		"--destination=" + imageRefFor(cr),
	}
	if cr.Spec.Source.ContextDir != "" {
		args = append(args, "--context-sub-path="+cr.Spec.Source.ContextDir)
	}
	// Sort build-arg keys so the rendered Job is deterministic (idempotent
	// reconcile, stable diffs).
	if len(cr.Spec.BuildArgs) > 0 {
		keys := make([]string, 0, len(cr.Spec.BuildArgs))
		for k := range cr.Spec.BuildArgs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, "--build-arg", k+"="+cr.Spec.BuildArgs[k])
		}
	}

	// Mount the dockerconfig at /kaniko/.docker so kaniko finds
	// /kaniko/.docker/config.json. Secret data is never read here.
	volumeName := "docker-config"
	ttl := agentImageJobTTLSeconds
	backoff := agentImageJobBackoffLimit
	deadline := agentImageJobDeadlineSecond
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: cr.Namespace,
			Labels:    map[string]string{"agentteams.io/agentimage": cr.Name},
		},
		Spec: batchv1.JobSpec{
			TTLSecondsAfterFinished: &ttl,
			BackoffLimit:            &backoff,
			ActiveDeadlineSeconds:   &deadline,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy:      corev1.RestartPolicyNever,
					ServiceAccountName: r.BuilderServiceAccount,
					Containers: []corev1.Container{{
						Name:  "build",
						Image: r.builderImage(),
						Args:  args,
						VolumeMounts: []corev1.VolumeMount{{
							Name:      volumeName,
							MountPath: "/kaniko/.docker",
							ReadOnly:  true,
						}},
					}},
					Volumes: []corev1.Volume{{
						Name: volumeName,
						VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{
								SecretName: cr.Spec.Push.SecretRef.Name,
								Items: []corev1.KeyToPath{{
									Key:  secretKey,
									Path: "config.json",
								}},
							},
						},
					}},
				},
			},
		},
	}
}

// succeed marks the CR Succeeded with imageRef and (best-effort) digest.
func (r *AgentImageReconciler) succeed(ctx context.Context, logger logr.Logger, cr *v1beta1.AgentImage, jobName string) error {
	digest := ""
	var pods corev1.PodList
	// Pods carry the deprecated-but-universal job-name label; the batch
	// controller also sets batch.kubernetes.io/job-name on supported versions.
	if err := r.Client.List(ctx, &pods,
		client.InNamespace(cr.Namespace),
		client.MatchingLabels{"job-name": jobName},
		client.Limit(1)); err != nil {
		logger.Info("build pod list failed; digest left empty (build still succeeds)", "agentImage", cr.Name, "error", err.Error())
	} else if len(pods.Items) > 0 {
		digest = pods.Items[0].Annotations[agentImageDigestAnnotation]
	}
	return r.setPhase(ctx, cr, v1beta1.AgentImagePhaseSucceeded, imageRefFor(cr), digest, jobName, "Succeeded",
		"build job %s completed", jobName)
}

// fail marks the CR Failed with a bounded lastError.
func (r *AgentImageReconciler) fail(ctx context.Context, cr *v1beta1.AgentImage, format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	if len(msg) > agentImageMaxLastError {
		msg = msg[:agentImageMaxLastError]
	}
	return r.setPhase(ctx, cr, v1beta1.AgentImagePhaseFailed, "", "", jobNameFor(cr), "Failed", "%s", msg)
}

// setPhase writes the status transition exactly once: it is a no-op when the
// CR already carries phase/imageRef/digest/jobName/observedGeneration, so
// idempotent reconciles never churn resourceVersions.
func (r *AgentImageReconciler) setPhase(ctx context.Context, cr *v1beta1.AgentImage, phase, imageRef, digest, jobName, reason, messageFormat string, messageArgs ...any) error {
	message := fmt.Sprintf(messageFormat, messageArgs...)

	status := cr.Status.DeepCopy()
	status.Phase = phase
	status.ImageRef = imageRef
	status.Digest = digest
	status.JobName = jobName
	status.ObservedGeneration = cr.Generation
	status.LastError = ""
	if phase == v1beta1.AgentImagePhaseFailed {
		status.LastError = message
	}
	condStatus := metav1.ConditionFalse
	if phase == v1beta1.AgentImagePhaseSucceeded {
		condStatus = metav1.ConditionTrue
	}
	apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             condStatus,
		ObservedGeneration: cr.Generation,
		Reason:             reason,
		Message:            truncateConditionMessage(message),
	})

	changed := status.Phase != cr.Status.Phase ||
		status.ImageRef != cr.Status.ImageRef ||
		status.Digest != cr.Status.Digest ||
		status.JobName != cr.Status.JobName ||
		status.ObservedGeneration != cr.Status.ObservedGeneration ||
		status.LastError != cr.Status.LastError ||
		!conditionsEqual(status.Conditions, cr.Status.Conditions)
	if !changed {
		return nil
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var fresh v1beta1.AgentImage
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(cr), &fresh); err != nil {
			return client.IgnoreNotFound(err)
		}
		fresh.Status = *status
		return r.Client.Status().Update(ctx, &fresh)
	})
}

// conditionsEqual compares condition slices ignoring volatile LastTransitionTime.
func conditionsEqual(a, b []metav1.Condition) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Type != b[i].Type || a[i].Status != b[i].Status || a[i].Reason != b[i].Reason || a[i].Message != b[i].Message {
			return false
		}
	}
	return true
}

const maxConditionMessage = 1000

func truncateConditionMessage(s string) string {
	if len(s) > maxConditionMessage {
		return s[:maxConditionMessage]
	}
	return s
}

// SetupWithManager registers the reconciler: AgentImage CRs drive it, and
// owned Jobs (via the owner reference) feed status updates back.
func (r *AgentImageReconciler) SetupWithManager(mgr ctrl.Manager) (controller.Controller, error) {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1beta1.AgentImage{}).
		Owns(&batchv1.Job{}).
		Build(r)
}
