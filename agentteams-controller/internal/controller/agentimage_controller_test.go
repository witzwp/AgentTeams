package controller

import (
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func aiScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add v1beta1 to scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 to scheme: %v", err)
	}
	if err := batchv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add batchv1 to scheme: %v", err)
	}
	return scheme
}

// aiRig builds a reconciler over a fake client seeded with objs and runs one
// reconcile for name.
func aiRig(t *testing.T, objs ...client.Object) (*AgentImageReconciler, client.Client) {
	t.Helper()
	scheme := aiScheme(t)
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1beta1.AgentImage{}, &batchv1.Job{}).
		WithObjects(objs...).
		Build()
	r := &AgentImageReconciler{
		Client:       k8sClient,
		APIReader:    k8sClient,
		Scheme:       scheme,
		BuilderImage: "kaniko:test",
	}
	return r, k8sClient
}

func aiReconcile(t *testing.T, r *AgentImageReconciler, name string) reconcile.Result {
	t.Helper()
	res, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: "default"}})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return res
}

func aiCR(name string) *v1beta1.AgentImage {
	return &v1beta1.AgentImage{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1beta1.AgentImageSpec{
			Source: v1beta1.AgentImageSource{
				Git:        v1beta1.AgentImageGitSource{URL: "github.com/acme/agent-img.git", Ref: "main"},
				ContextDir: "docker",
				Dockerfile: "Dockerfile.custom",
			},
			Push: v1beta1.AgentImagePush{
				Image:     "registry.example.com/acme/worker-a",
				Tag:       "1.2.0",
				SecretRef: v1beta1.SecretKeyRef{Name: "registry-cred", Key: ".dockerconfigjson"},
			},
			BuildArgs: map[string]string{"MODEL": "qwen3-max", "TARGET": "prod"},
		},
	}
}

func aiSecret(name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Data:       map[string][]byte{".dockerconfigjson": []byte(`{"auths":{}}`)},
	}
}

func aiFetch(t *testing.T, c client.Client, name string) *v1beta1.AgentImage {
	t.Helper()
	var cr v1beta1.AgentImage
	if err := c.Get(t.Context(), types.NamespacedName{Name: name, Namespace: "default"}, &cr); err != nil {
		t.Fatalf("get agentimage: %v", err)
	}
	return &cr
}

// Two reconcile passes: the first adds the finalizer, the second starts work.
func aiReconcileTwice(t *testing.T, r *AgentImageReconciler, name string) reconcile.Result {
	t.Helper()
	aiReconcile(t, r, name)
	return aiReconcile(t, r, name)
}

func TestAgentImageCreatesBuildJob(t *testing.T) {
	r, c := aiRig(t, aiCR("img-1"), aiSecret("registry-cred"))
	res := aiReconcileTwice(t, r, "img-1")

	var job batchv1.Job
	if err := c.Get(t.Context(), types.NamespacedName{Name: "build-img-1", Namespace: "default"}, &job); err != nil {
		t.Fatalf("build job not created: %v", err)
	}

	// Owner reference: job GCs with the CR, and the CR carries the finalizer.
	if !controllerutil.ContainsFinalizer(aiFetch(t, c, "img-1"), agentImageFinalizer) {
		t.Fatal("finalizer not added")
	}
	if len(job.OwnerReferences) != 1 || job.OwnerReferences[0].Name != "img-1" {
		t.Fatalf("owner refs = %v, want one ref to img-1", job.OwnerReferences)
	}

	// Bounds.
	if job.Spec.TTLSecondsAfterFinished == nil || *job.Spec.TTLSecondsAfterFinished != 3600 {
		t.Fatalf("ttl = %v, want 3600", job.Spec.TTLSecondsAfterFinished)
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 1 {
		t.Fatalf("backoffLimit = %v, want 1", job.Spec.BackoffLimit)
	}
	if job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds != 1800 {
		t.Fatalf("activeDeadline = %v, want 1800", job.Spec.ActiveDeadlineSeconds)
	}

	// Kaniko args: git context with ref, dockerfile under contextDir, sorted
	// build args, destination with tag.
	if len(job.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(job.Spec.Template.Spec.Containers))
	}
	args := job.Spec.Template.Spec.Containers[0].Args
	argStr := strings.Join(args, " ")
	for _, want := range []string{
		"--context=git://github.com/acme/agent-img.git#main",
		"--context-sub-path=docker",
		"--dockerfile=docker/Dockerfile.custom",
		"--destination=registry.example.com/acme/worker-a:1.2.0",
		"--build-arg",
	} {
		if !strings.Contains(argStr, want) {
			t.Errorf("job args missing %q: %s", want, argStr)
		}
	}
	if !strings.Contains(argStr, "MODEL=qwen3-max") || !strings.Contains(argStr, "TARGET=prod") {
		t.Errorf("build args missing in: %s", argStr)
	}
	if job.Spec.Template.Spec.Containers[0].Image != "kaniko:test" {
		t.Errorf("builder image = %q, want override kaniko:test", job.Spec.Template.Spec.Containers[0].Image)
	}

	// Secret mounted at /kaniko/.docker as config.json.
	vols := job.Spec.Template.Spec.Volumes
	if len(vols) != 1 || vols[0].Secret == nil || vols[0].Secret.SecretName != "registry-cred" {
		t.Fatalf("secret volume mismatch: %+v", vols)
	}
	if vols[0].Secret.Items[0].Key != ".dockerconfigjson" || vols[0].Secret.Items[0].Path != "config.json" {
		t.Fatalf("secret volume items mismatch: %+v", vols[0].Secret.Items)
	}
	mounts := job.Spec.Template.Spec.Containers[0].VolumeMounts
	if len(mounts) != 1 || mounts[0].MountPath != "/kaniko/.docker" || !mounts[0].ReadOnly {
		t.Fatalf("volume mounts mismatch: %+v", mounts)
	}

	// Status: Building with a poll requeue.
	cr := aiFetch(t, c, "img-1")
	if cr.Status.Phase != v1beta1.AgentImagePhaseBuilding {
		t.Fatalf("phase = %q, want Building", cr.Status.Phase)
	}
	if cr.Status.JobName != "build-img-1" {
		t.Fatalf("jobName = %q, want build-img-1", cr.Status.JobName)
	}
	if cr.Status.ObservedGeneration != cr.Generation {
		t.Fatalf("observedGeneration = %d, want %d", cr.Status.ObservedGeneration, cr.Generation)
	}
	if res.RequeueAfter != agentImageRequeueWhileBuilding {
		t.Fatalf("requeue = %v, want %v", res.RequeueAfter, agentImageRequeueWhileBuilding)
	}
}

func TestAgentImageDefaults(t *testing.T) {
	cr := aiCR("img-defaults")
	cr.Spec.Source.Git.Ref = ""
	cr.Spec.Source.Dockerfile = ""
	cr.Spec.Source.ContextDir = ""
	cr.Spec.Push.Tag = ""
	cr.Spec.BuildArgs = nil
	cr.Spec.Push.SecretRef.Key = ""
	r, c := aiRig(t, cr, aiSecret("registry-cred"))
	aiReconcileTwice(t, r, "img-defaults")

	var job batchv1.Job
	if err := c.Get(t.Context(), types.NamespacedName{Name: "build-img-defaults", Namespace: "default"}, &job); err != nil {
		t.Fatalf("build job not created: %v", err)
	}
	args := strings.Join(job.Spec.Template.Spec.Containers[0].Args, " ")
	if !strings.Contains(args, "--context=git://github.com/acme/agent-img.git#HEAD") {
		t.Errorf("default ref HEAD missing: %s", args)
	}
	if !strings.Contains(args, "--dockerfile=Dockerfile") {
		t.Errorf("default dockerfile missing: %s", args)
	}
	if strings.Contains(args, "--context-sub-path") {
		t.Errorf("unexpected context-sub-path without contextDir: %s", args)
	}
	if !strings.Contains(args, "--destination=registry.example.com/acme/worker-a:latest") {
		t.Errorf("default tag latest missing: %s", args)
	}
	// Empty secret key defaults to .dockerconfigjson.
	if job.Spec.Template.Spec.Volumes[0].Secret.Items[0].Key != ".dockerconfigjson" {
		t.Errorf("default secret key missing: %+v", job.Spec.Template.Spec.Volumes[0].Secret.Items)
	}
}

func TestAgentImageMissingSecretFails(t *testing.T) {
	r, c := aiRig(t, aiCR("img-nosecret")) // no secret in the cluster
	aiReconcileTwice(t, r, "img-nosecret")

	cr := aiFetch(t, c, "img-nosecret")
	if cr.Status.Phase != v1beta1.AgentImagePhaseFailed {
		t.Fatalf("phase = %q, want Failed", cr.Status.Phase)
	}
	if !strings.Contains(cr.Status.LastError, "registry-cred") {
		t.Fatalf("lastError = %q, want it to name the missing secret", cr.Status.LastError)
	}
	var job batchv1.Job
	if err := c.Get(t.Context(), types.NamespacedName{Name: "build-img-nosecret", Namespace: "default"}, &job); err == nil {
		t.Fatal("build job must not be created when the dockerconfig secret is missing")
	}
}

func TestAgentImageJobSucceeded(t *testing.T) {
	r, c := aiRig(t, aiCR("img-ok"), aiSecret("registry-cred"))
	aiReconcileTwice(t, r, "img-ok")

	// Build pod reports the pushed digest via annotation.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "build-img-ok-pod",
			Namespace: "default",
			Labels:    map[string]string{"job-name": "build-img-ok"},
			Annotations: map[string]string{
				agentImageDigestAnnotation: "sha256:abc123",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "build", Image: "kaniko:test"}},
		},
	}
	if err := c.Create(t.Context(), pod); err != nil {
		t.Fatalf("create build pod: %v", err)
	}

	var job batchv1.Job
	if err := c.Get(t.Context(), types.NamespacedName{Name: "build-img-ok", Namespace: "default"}, &job); err != nil {
		t.Fatalf("get job: %v", err)
	}
	job.Status.Conditions = []batchv1.JobCondition{{
		Type:   batchv1.JobComplete,
		Status: corev1.ConditionTrue,
		Reason: "Completed",
	}}
	now := metav1.Now()
	job.Status.CompletionTime = &now
	if err := c.Status().Update(t.Context(), &job); err != nil {
		t.Fatalf("update job status: %v", err)
	}

	aiReconcile(t, r, "img-ok")
	cr := aiFetch(t, c, "img-ok")
	if cr.Status.Phase != v1beta1.AgentImagePhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (lastError=%q)", cr.Status.Phase, cr.Status.LastError)
	}
	if cr.Status.ImageRef != "registry.example.com/acme/worker-a:1.2.0" {
		t.Fatalf("imageRef = %q", cr.Status.ImageRef)
	}
	if cr.Status.Digest != "sha256:abc123" {
		t.Fatalf("digest = %q, want sha256:abc123", cr.Status.Digest)
	}
}

func TestAgentImageSucceededWithoutDigestAnnotation(t *testing.T) {
	r, c := aiRig(t, aiCR("img-nodigest"), aiSecret("registry-cred"))
	aiReconcileTwice(t, r, "img-nodigest")

	var job batchv1.Job
	if err := c.Get(t.Context(), types.NamespacedName{Name: "build-img-nodigest", Namespace: "default"}, &job); err != nil {
		t.Fatalf("get job: %v", err)
	}
	job.Status.Conditions = []batchv1.JobCondition{{
		Type:   batchv1.JobComplete,
		Status: corev1.ConditionTrue,
		Reason: "Completed",
	}}
	if err := c.Status().Update(t.Context(), &job); err != nil {
		t.Fatalf("update job status: %v", err)
	}

	aiReconcile(t, r, "img-nodigest")
	cr := aiFetch(t, c, "img-nodigest")
	if cr.Status.Phase != v1beta1.AgentImagePhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded", cr.Status.Phase)
	}
	if cr.Status.Digest != "" {
		t.Fatalf("digest = %q, want empty (annotation absent must not fail)", cr.Status.Digest)
	}
}

func TestAgentImageJobFailedSurfacesLastError(t *testing.T) {
	r, c := aiRig(t, aiCR("img-bad"), aiSecret("registry-cred"))
	aiReconcileTwice(t, r, "img-bad")

	longMessage := strings.Repeat("x", 600)
	var job batchv1.Job
	if err := c.Get(t.Context(), types.NamespacedName{Name: "build-img-bad", Namespace: "default"}, &job); err != nil {
		t.Fatalf("get job: %v", err)
	}
	job.Status.Conditions = []batchv1.JobCondition{{
		Type:    batchv1.JobFailed,
		Status:  corev1.ConditionTrue,
		Reason:  "DeadlineExceeded",
		Message: "Job active deadline exceeded: " + longMessage,
	}}
	if err := c.Status().Update(t.Context(), &job); err != nil {
		t.Fatalf("update job status: %v", err)
	}

	aiReconcile(t, r, "img-bad")
	cr := aiFetch(t, c, "img-bad")
	if cr.Status.Phase != v1beta1.AgentImagePhaseFailed {
		t.Fatalf("phase = %q, want Failed", cr.Status.Phase)
	}
	if len(cr.Status.LastError) > agentImageMaxLastError {
		t.Fatalf("lastError not truncated: %d chars", len(cr.Status.LastError))
	}
	if !strings.Contains(cr.Status.LastError, "deadline exceeded") {
		t.Fatalf("lastError = %q, want the job condition message", cr.Status.LastError)
	}
}

func TestAgentImageJobDisappearedWhileBuilding(t *testing.T) {
	r, c := aiRig(t, aiCR("img-gone"), aiSecret("registry-cred"))
	aiReconcileTwice(t, r, "img-gone")

	var job batchv1.Job
	if err := c.Get(t.Context(), types.NamespacedName{Name: "build-img-gone", Namespace: "default"}, &job); err != nil {
		t.Fatalf("get job: %v", err)
	}
	if err := c.Delete(t.Context(), &job); err != nil {
		t.Fatalf("delete job: %v", err)
	}

	aiReconcile(t, r, "img-gone")
	cr := aiFetch(t, c, "img-gone")
	if cr.Status.Phase != v1beta1.AgentImagePhaseFailed {
		t.Fatalf("phase = %q, want Failed", cr.Status.Phase)
	}
	if !strings.Contains(cr.Status.LastError, "disappeared") {
		t.Fatalf("lastError = %q, want disappearance message", cr.Status.LastError)
	}
}

func TestAgentImageTerminalPhasesAreStable(t *testing.T) {
	// Succeeded without a Job in the cluster (TTL GC): reconcile is a no-op
	// and must not recreate the Job.
	cr := aiCR("img-done")
	cr.Status.Phase = v1beta1.AgentImagePhaseSucceeded
	cr.Status.ImageRef = "registry.example.com/acme/worker-a:1.2.0"
	cr.Status.JobName = "build-img-done"
	r, c := aiRig(t, cr, aiSecret("registry-cred"))
	aiReconcile(t, r, "img-done")
	var job batchv1.Job
	if err := c.Get(t.Context(), types.NamespacedName{Name: "build-img-done", Namespace: "default"}, &job); err == nil {
		t.Fatal("terminal Succeeded CR must not recreate its build job")
	}
	got := aiFetch(t, c, "img-done")
	if got.Status.Phase != v1beta1.AgentImagePhaseSucceeded {
		t.Fatalf("phase changed: %q", got.Status.Phase)
	}
}

func TestAgentImageFinalizerRemovedOnDelete(t *testing.T) {
	cr := aiCR("img-del")
	controllerutil.AddFinalizer(cr, agentImageFinalizer)
	now := metav1.Now()
	cr.DeletionTimestamp = &now
	r, c := aiRig(t, cr)
	res, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "img-del", Namespace: "default"}})
	if err != nil {
		t.Fatalf("reconcile delete: %v", err)
	}
	_ = res
	// With the finalizer gone the fake client garbage-collects the object:
	// deletion is complete.
	var got v1beta1.AgentImage
	err = c.Get(t.Context(), types.NamespacedName{Name: "img-del", Namespace: "default"}, &got)
	if err == nil && controllerutil.ContainsFinalizer(&got, agentImageFinalizer) {
		t.Fatal("finalizer not removed on delete")
	}
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("unexpected get error: %v", err)
	}
}

// TestAgentImageBuildJobServiceAccount pins the imageBuilder.serviceAccount
// wiring: a non-empty BuilderServiceAccount lands on the Job pod spec, and
// the zero value leaves the namespace default in charge.
func TestAgentImageBuildJobServiceAccount(t *testing.T) {
	cr := aiCR("img-sa")
	r := &AgentImageReconciler{BuilderServiceAccount: "builder-sa"}
	job := r.buildJob(cr, "build-img-sa", ".dockerconfigjson")
	if got := job.Spec.Template.Spec.ServiceAccountName; got != "builder-sa" {
		t.Fatalf("serviceAccountName = %q, want builder-sa", got)
	}

	rDefault := &AgentImageReconciler{}
	jobDefault := rDefault.buildJob(cr, "build-img-sa", ".dockerconfigjson")
	if got := jobDefault.Spec.Template.Spec.ServiceAccountName; got != "" {
		t.Fatalf("default serviceAccountName = %q, want empty (namespace default)", got)
	}
}

// TestAgentImageSpecChangeTriggersRebuild pins the drift rebuild: a spec
// edit after a finished build must start a new build (and re-stamp the
// hash), not report the old build's outcome against the new spec.
func TestAgentImageSpecChangeTriggersRebuild(t *testing.T) {
	r, c := aiRig(t, aiCR("img-drift"), aiSecret("registry-cred"))
	aiReconcileTwice(t, r, "img-drift")

	// Finish the first build.
	var job batchv1.Job
	if err := c.Get(t.Context(), types.NamespacedName{Name: "build-img-drift", Namespace: "default"}, &job); err != nil {
		t.Fatalf("get job: %v", err)
	}
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := c.Status().Update(t.Context(), &job); err != nil {
		t.Fatalf("complete job: %v", err)
	}
	aiReconcileTwice(t, r, "img-drift")

	stamped := aiFetch(t, c, "img-drift").Annotations[AnnotationAgentImageSpecHash]
	if stamped == "" {
		t.Fatal("spec hash not stamped after first build")
	}
	if aiFetch(t, c, "img-drift").Status.Phase != v1beta1.AgentImagePhaseSucceeded {
		t.Fatal("first build did not succeed")
	}

	// Change the spec (retag) and reconcile: a fresh build must start.
	var cr v1beta1.AgentImage
	if err := c.Get(t.Context(), types.NamespacedName{Name: "img-drift", Namespace: "default"}, &cr); err != nil {
		t.Fatalf("get cr: %v", err)
	}
	cr.Spec.Push.Tag = "2.0.0"
	if err := c.Update(t.Context(), &cr); err != nil {
		t.Fatalf("retag: %v", err)
	}
	aiReconcileTwice(t, r, "img-drift")

	out := aiFetch(t, c, "img-drift")
	if out.Status.Phase != v1beta1.AgentImagePhaseBuilding && out.Status.Phase != v1beta1.AgentImagePhasePending {
		t.Fatalf("phase = %q, want rebuild (Building/Pending) after spec drift", out.Status.Phase)
	}
	if out.Annotations[AnnotationAgentImageSpecHash] == stamped {
		t.Fatal("spec hash was not re-stamped after drift rebuild")
	}
	if out.Status.ImageRef == "registry.example.com/acme/worker-a:2.0.0" {
		t.Fatal("imageRef claims the new tag before the new build finished")
	}
}
