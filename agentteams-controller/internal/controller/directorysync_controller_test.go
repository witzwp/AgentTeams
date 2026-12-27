package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func boolPtr(b bool) *bool        { return &b }
func syncInt32Ptr(i int32) *int32 { return &i }

func newSyncScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := v1beta1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

type staticSource struct {
	users []DirectoryUser
	err   error
}

func (s *staticSource) ListUsers(_ context.Context) ([]DirectoryUser, error) {
	return s.users, s.err
}

func newSyncReconciler(t *testing.T, objs ...client.Object) (*DirectorySyncReconciler, client.Client) {
	t.Helper()
	s := newSyncScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&v1beta1.IdentityProvider{}).
		Build()
	r := &DirectorySyncReconciler{
		Client:    c,
		APIReader: c,
		Namespace: "agentteams",
		SourceFor: func(_ *v1beta1.IdentityProvider) (DirectorySource, error) {
			return &staticSource{}, nil
		},
		Now: func() time.Time { return time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC) },
	}
	return r, c
}

func syncIDP() *v1beta1.IdentityProvider {
	return &v1beta1.IdentityProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "corp", Namespace: "agentteams", Generation: 1},
		Spec: v1beta1.IdentityProviderSpec{
			Type:   "oidc",
			Issuer: "https://idp.example.com",
			DirectorySync: &v1beta1.DirectorySyncSpec{
				Enabled:           boolPtr(true),
				IntervalSeconds:   syncInt32Ptr(60),
				DeactivateMissing: boolPtr(true),
				TeamMapping: map[string]string{
					"engineering": "eng-team",
					"everyone":    "all-team",
				},
			},
		},
	}
}

func reconcileSync(t *testing.T, r *DirectorySyncReconciler) reconcile.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: "agentteams", Name: "corp"},
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return res
}

func getHuman(t *testing.T, c client.Client, name string) *v1beta1.Human {
	t.Helper()
	var h v1beta1.Human
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "agentteams", Name: name}, &h); err != nil {
		t.Fatalf("get human %s: %v", name, err)
	}
	return &h
}

func getIDPStatus(t *testing.T, c client.Client) v1beta1.IdentityProviderStatus {
	t.Helper()
	var idp v1beta1.IdentityProvider
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "agentteams", Name: "corp"}, &idp); err != nil {
		t.Fatalf("get idp: %v", err)
	}
	return idp.Status
}

func TestDirectorySyncCreatesHumans(t *testing.T) {
	idp := syncIDP()
	r, c := newSyncReconciler(t, idp)
	r.SourceFor = func(_ *v1beta1.IdentityProvider) (DirectorySource, error) {
		return &staticSource{users: []DirectoryUser{
			{Username: "Alice", Email: "alice@example.com", DisplayName: "Alice A", Groups: []string{"engineering"}, Active: true},
			{Username: "bob", Email: "bob@example.com", DisplayName: "Bob B", Active: true},
		}}, nil
	}

	res := reconcileSync(t, r)
	if res.RequeueAfter != 60*time.Second {
		t.Fatalf("expected 60s requeue, got %v", res.RequeueAfter)
	}

	alice := getHuman(t, c, "alice")
	if alice.Labels[v1beta1.LabelHumanIdentitySource] != "corp" {
		t.Fatalf("identity-source label missing: %+v", alice.Labels)
	}
	if alice.Spec.Email != "alice@example.com" || alice.Spec.DisplayName != "Alice A" || alice.Spec.PermissionLevel != 2 {
		t.Fatalf("unexpected alice spec: %+v", alice.Spec)
	}
	if alice.Spec.IdentitySource == nil || alice.Spec.IdentitySource.Issuer != "https://idp.example.com" {
		t.Fatalf("identity source not recorded: %+v", alice.Spec.IdentitySource)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "agentteams", Name: "bob"}, &v1beta1.Human{}); err != nil {
		t.Fatalf("bob not created: %v", err)
	}

	status := getIDPStatus(t, c)
	if status.Phase != v1beta1.IdentityProviderPhaseReady || status.SyncedUsers != 2 || status.LastSync == nil {
		t.Fatalf("unexpected status: %+v", status)
	}
	if !meta.IsStatusConditionTrue(status.Conditions, "Ready") {
		t.Fatalf("Ready condition not true: %+v", status.Conditions)
	}
}

func TestDirectorySyncUpdatesChangedFields(t *testing.T) {
	idp := syncIDP()
	existing := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "alice",
			Namespace: "agentteams",
			Labels:    map[string]string{v1beta1.LabelHumanIdentitySource: "corp"},
		},
		Spec: v1beta1.HumanSpec{Username: "alice", Email: "old@example.com", DisplayName: "Old", PermissionLevel: 2},
	}
	r, c := newSyncReconciler(t, idp, existing)
	r.SourceFor = func(_ *v1beta1.IdentityProvider) (DirectorySource, error) {
		return &staticSource{users: []DirectoryUser{
			{Username: "alice", Email: "new@example.com", DisplayName: "New Alice", Active: true},
		}}, nil
	}

	reconcileSync(t, r)
	alice := getHuman(t, c, "alice")
	if alice.Spec.Email != "new@example.com" || alice.Spec.DisplayName != "New Alice" {
		t.Fatalf("fields not updated: %+v", alice.Spec)
	}
}

func TestDirectorySyncDeactivatesMissingUsers(t *testing.T) {
	idp := syncIDP()
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "eng-team", Namespace: "agentteams"},
		Spec: v1beta1.TeamSpec{
			HumanMembers:  []v1beta1.TeamMemberSpec{{Name: "alice"}, {Name: "carol"}},
			WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "w1"}},
		},
	}
	gone := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "carol",
			Namespace: "agentteams",
			Labels:    map[string]string{v1beta1.LabelHumanIdentitySource: "corp"},
		},
		Spec: v1beta1.HumanSpec{Username: "carol", PermissionLevel: 2},
	}
	r, c := newSyncReconciler(t, idp, team, gone)
	r.SourceFor = func(_ *v1beta1.IdentityProvider) (DirectorySource, error) {
		return &staticSource{users: []DirectoryUser{
			{Username: "alice", Email: "alice@example.com", Active: true, Groups: []string{"engineering"}},
		}}, nil
	}

	reconcileSync(t, r)

	carol := getHuman(t, c, "carol")
	if carol.Annotations[AnnotationDirectoryDisabled] != "true" {
		t.Fatalf("carol not annotated as disabled: %+v", carol.Annotations)
	}

	var gotTeam v1beta1.Team
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "agentteams", Name: "eng-team"}, &gotTeam); err != nil {
		t.Fatal(err)
	}
	for _, m := range gotTeam.Spec.HumanMembers {
		if m.Name == "carol" {
			t.Fatalf("carol still a member of eng-team: %+v", gotTeam.Spec.HumanMembers)
		}
	}
	if len(gotTeam.Spec.HumanMembers) != 1 || gotTeam.Spec.HumanMembers[0].Name != "alice" {
		t.Fatalf("unexpected members: %+v", gotTeam.Spec.HumanMembers)
	}
}

func TestDirectorySyncSkipsInactiveUsers(t *testing.T) {
	idp := syncIDP()
	r, c := newSyncReconciler(t, idp)
	r.SourceFor = func(_ *v1beta1.IdentityProvider) (DirectorySource, error) {
		return &staticSource{users: []DirectoryUser{
			{Username: "ghost", Active: false},
		}}, nil
	}

	reconcileSync(t, r)
	err := c.Get(context.Background(), types.NamespacedName{Namespace: "agentteams", Name: "ghost"}, &v1beta1.Human{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("inactive user must not be provisioned, got err=%v", err)
	}
	if status := getIDPStatus(t, c); status.SyncedUsers != 0 {
		t.Fatalf("syncedUsers should count active users only: %+v", status)
	}
}

func TestDirectorySyncMapsGroupsToTeams(t *testing.T) {
	idp := syncIDP()
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "eng-team", Namespace: "agentteams"},
		Spec:       v1beta1.TeamSpec{WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "w1"}}},
	}
	allTeam := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "all-team", Namespace: "agentteams"},
		Spec:       v1beta1.TeamSpec{WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "w2"}}},
	}
	otherTeam := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "agentteams"},
		Spec:       v1beta1.TeamSpec{HumanMembers: []v1beta1.TeamMemberSpec{{Name: "alice"}}},
	}
	r, c := newSyncReconciler(t, idp, team, allTeam, otherTeam)
	r.SourceFor = func(_ *v1beta1.IdentityProvider) (DirectorySource, error) {
		return &staticSource{users: []DirectoryUser{
			{Username: "alice", Active: true, Groups: []string{"engineering"}},
			{Username: "bob", Active: true, Groups: []string{"unmapped-group"}},
		}}, nil
	}

	reconcileSync(t, r)

	var eng v1beta1.Team
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "agentteams", Name: "eng-team"}, &eng); err != nil {
		t.Fatal(err)
	}
	if len(eng.Spec.HumanMembers) != 1 || eng.Spec.HumanMembers[0].Name != "alice" || eng.Spec.HumanMembers[0].Role != "member" {
		t.Fatalf("alice not added to eng-team: %+v", eng.Spec.HumanMembers)
	}

	var all v1beta1.Team
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "agentteams", Name: "all-team"}, &all); err != nil {
		t.Fatal(err)
	}
	if len(all.Spec.HumanMembers) != 0 {
		t.Fatalf("unmapped group must not create membership: %+v", all.Spec.HumanMembers)
	}

	// Idempotent: second reconcile does not duplicate memberships.
	reconcileSync(t, r)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "agentteams", Name: "eng-team"}, &eng); err != nil {
		t.Fatal(err)
	}
	if len(eng.Spec.HumanMembers) != 1 {
		t.Fatalf("membership duplicated on second reconcile: %+v", eng.Spec.HumanMembers)
	}

	// Teams not referenced by teamMapping are never modified.
	var unrelated v1beta1.Team
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "agentteams", Name: "unrelated"}, &unrelated); err != nil {
		t.Fatal(err)
	}
	if len(unrelated.Spec.HumanMembers) != 1 {
		t.Fatalf("unrelated team must stay untouched: %+v", unrelated.Spec.HumanMembers)
	}
}

func TestDirectorySyncDisabledMarksCondition(t *testing.T) {
	idp := syncIDP()
	idp.Spec.DirectorySync.Enabled = boolPtr(false)
	r, c := newSyncReconciler(t, idp)

	res := reconcileSync(t, r)
	if res.RequeueAfter != 0 {
		t.Fatalf("disabled sync must not requeue, got %v", res.RequeueAfter)
	}
	status := getIDPStatus(t, c)
	if meta.IsStatusConditionTrue(status.Conditions, "Ready") {
		t.Fatalf("Ready should be false when disabled: %+v", status.Conditions)
	}
}

func TestDirectorySyncSourceFailureMarksFailed(t *testing.T) {
	idp := syncIDP()
	r, c := newSyncReconciler(t, idp)
	r.SourceFor = func(_ *v1beta1.IdentityProvider) (DirectorySource, error) {
		return &staticSource{err: errors.New("directory down")}, nil
	}

	res, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: "agentteams", Name: "corp"},
	})
	if err != nil {
		t.Fatalf("Reconcile should record failure, not raise: %v", err)
	}
	if res.RequeueAfter != 60*time.Second {
		t.Fatalf("expected requeue after failure, got %v", res.RequeueAfter)
	}
	status := getIDPStatus(t, c)
	if status.Phase != v1beta1.IdentityProviderPhaseFailed || status.LastError == "" {
		t.Fatalf("failure not recorded: %+v", status)
	}
}

func TestStaticDirectorySourceParsesConfigMapPayload(t *testing.T) {
	src, err := NewStaticDirectorySource([]byte(`[
		{"username":"alice","email":"a@x.com","active":true},
		{"username":"bob","active":false}
	]`))
	if err != nil {
		t.Fatal(err)
	}
	users, err := src.ListUsers(context.Background())
	if err != nil || len(users) != 2 {
		t.Fatalf("unexpected users: %v %v", users, err)
	}

	if _, err := NewStaticDirectorySource([]byte(`[{"email":"no-name"}]`)); err == nil {
		t.Fatal("expected error for entry without username")
	}
	if _, err := NewStaticDirectorySource([]byte(`not-json`)); err == nil {
		t.Fatal("expected error for invalid json")
	}
}

func TestOIDCClaimsSourceNotSupported(t *testing.T) {
	src := NewOIDCClaimsSource("")
	if _, err := src.ListUsers(context.Background()); err == nil {
		t.Fatal("expected not-supported error without directory endpoint")
	}
}

func TestDirectorySyncDefaultConfigMapSource(t *testing.T) {
	idp := syncIDP()
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "corp-directory", Namespace: "agentteams"},
		Data: map[string]string{
			"users.json": `[{"username":"dave","email":"dave@x.com","active":true,"groups":["everyone"]}]`,
		},
	}
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "all-team", Namespace: "agentteams"},
		Spec:       v1beta1.TeamSpec{WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "w1"}}},
	}
	r, c := newSyncReconciler(t, idp, cm, team)
	r.SourceFor = nil // exercise the default ConfigMap resolution

	reconcileSync(t, r)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "agentteams", Name: "dave"}, &v1beta1.Human{}); err != nil {
		t.Fatalf("dave not provisioned from ConfigMap: %v", err)
	}
	var all v1beta1.Team
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "agentteams", Name: "all-team"}, &all); err != nil {
		t.Fatal(err)
	}
	if len(all.Spec.HumanMembers) != 1 || all.Spec.HumanMembers[0].Name != "dave" {
		t.Fatalf("dave not added via ConfigMap source: %+v", all.Spec.HumanMembers)
	}
}

func TestDirectorySyncMissingConfigMapFailsLoud(t *testing.T) {
	idp := syncIDP()
	r, _ := newSyncReconciler(t, idp)
	r.SourceFor = nil
	res, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: "agentteams", Name: "corp"},
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Fatal("expected requeue after source failure")
	}
}

func TestDirectoryHumanNameSanitizes(t *testing.T) {
	cases := map[string]string{
		"Alice":        "alice",
		"alice@ex.com": "alice-ex-com",
		"a b/c":        "a-b-c",
		"@@@":          "user-" + DirectoryHumanName("@@@")[5:], // non-empty hash fallback
	}
	for in, out := range cases {
		got := DirectoryHumanName(in)
		if in == "@@@" {
			if len(got) != 13 || got[:5] != "user-" {
				t.Fatalf("fallback name malformed: %q", got)
			}
			continue
		}
		if got != out {
			t.Fatalf("DirectoryHumanName(%q) = %q, want %q", in, got, out)
		}
	}
}

// TestDirectorySyncRevokesMembershipOnGroupRemoval pins the stale-access
// fix: a user dropped from a directory group must lose the mapped team
// membership on the next sync, even though they are still in the directory.
func TestDirectorySyncRevokesMembershipOnGroupRemoval(t *testing.T) {
	idp := syncIDP()
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "eng-team", Namespace: "agentteams"},
		Spec:       v1beta1.TeamSpec{WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "w1"}}},
	}
	r, c := newSyncReconciler(t, idp, team)

	users := []DirectoryUser{
		{Username: "alice", Active: true, Groups: []string{"engineering", "everyone"}},
	}
	r.SourceFor = func(_ *v1beta1.IdentityProvider) (DirectorySource, error) {
		return &staticSource{users: users}, nil
	}
	reconcileSync(t, r)

	var eng v1beta1.Team
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "agentteams", Name: "eng-team"}, &eng); err != nil {
		t.Fatal(err)
	}
	if len(eng.Spec.HumanMembers) != 1 || eng.Spec.HumanMembers[0].Name != "alice" {
		t.Fatalf("alice must start in eng-team: %+v", eng.Spec.HumanMembers)
	}

	// alice is dropped from the engineering group but stays in everyone.
	users = []DirectoryUser{
		{Username: "alice", Active: true, Groups: []string{"everyone"}},
	}
	reconcileSync(t, r)

	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "agentteams", Name: "eng-team"}, &eng); err != nil {
		t.Fatal(err)
	}
	if len(eng.Spec.HumanMembers) != 0 {
		t.Fatalf("group removal must revoke eng-team membership: %+v", eng.Spec.HumanMembers)
	}
}
