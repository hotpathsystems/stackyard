package postgres

import (
	"regexp"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"github.com/hotpathsystems/stackyard/internal/deps"
)

// scoped is rq for dependency dep with the current naming scheme (the helpers
// that build requests use the legacy one).
func scoped(rq deps.Request, dep string) deps.Request {
	rq.Dep.Name, rq.LegacyNames = dep, false
	return rq
}

func TestScopedNames(t *testing.T) {
	ident := regexp.MustCompile(`^sy_[0-9a-f]{12}$`)
	seen := map[string]string{}
	for _, uid := range []string{"uid-1", "uid-2"} {
		seen[Name(types.UID(uid))] = "legacy " + uid
		if got := nameOf(req(uid, nil)); got != Name(types.UID(uid)) {
			t.Errorf("legacy request name = %q, want %q", got, Name(types.UID(uid)))
		}
		for _, dep := range []string{"db", "cache-db", "données-😀'; DROP"} {
			got := nameOf(scoped(req(uid, nil), dep))
			if !ident.MatchString(got) || len(PasswordSecretName(got)) > 63 {
				t.Errorf("name(%q,%q) = %q, want sy_ + 12 hex", uid, dep, got)
			}
			if got != nameOf(scoped(req(uid, nil), dep)) {
				t.Errorf("name(%q,%q) is not deterministic", uid, dep)
			}
			if prev, dup := seen[got]; dup {
				t.Errorf("name(%q,%q) = %q collides with %s", uid, dep, got, prev)
			}
			seen[got] = uid + "/" + dep
		}
	}
	if nameOf(deps.Request{Env: env("uid-1")}) == Name("uid-1") {
		t.Error("a zero deps.Request must use the current scheme")
	}
}

// These literals key live databases and roles: changing them would orphan or
// drop data, whatever the code says.
func TestNamesAreStable(t *testing.T) {
	for _, tc := range []struct{ got, want string }{
		{Name("uid-1"), "sy_4a49acf8a6bd"},
		{ScopedName("uid-1", "postgres"), "sy_2e8a7ecfd046"},
		{ScopedName("uid-1", "données-😀"), "sy_b04f04d32efc"},
	} {
		if tc.got != tc.want {
			t.Errorf("name = %s, want %s", tc.got, tc.want)
		}
	}
}

// Dependencies recorded by the previous release share one database, role and
// Secret: both provision onto the same objects (the controller keeps them until
// the last one is released, see its tests), and the final release removes all.
func TestDirectLegacyDependenciesShareOneDatabase(t *testing.T) {
	r := newDirect(t, nil)
	a, b := dreq("uid-1", nil), dreq("uid-1", nil)
	a.Dep.Name, b.Dep.Name = "postgres", "db2"
	for _, rq := range []deps.Request{a, b} {
		if got, err := r.p.Provision(t.Context(), rq); err != nil || string(got["dbname"]) != Name("uid-1") {
			t.Fatalf("%s: %v, dbname %q, want %s", rq.Dep.Name, err, got["dbname"], Name("uid-1"))
		}
	}
	if len(r.s.ran("CREATE ROLE")) != 1 || len(r.s.ran("CREATE DATABASE")) != 1 {
		t.Errorf("created %q and %q, want one role and one database for both", r.s.ran("CREATE ROLE"), r.s.ran("CREATE DATABASE"))
	}
	var secrets corev1.SecretList
	if err := r.c.List(t.Context(), &secrets); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, sec := range secrets.Items {
		if sec.Name == PasswordSecretName(Name("uid-1")) {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d password Secrets, want 1", n)
	}
	if err := r.p.Deprovision(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if r.s.roleExists || r.s.dbExists {
		t.Errorf("role %t database %t still exist after the release", r.s.roleExists, r.s.dbExists)
	}
	if _, ok := r.password(t, "uid-1"); ok {
		t.Error("password Secret not deleted")
	}
}

// Two dependencies of one Environment on the same instance: their own role,
// database and password Secret each, with both on the instance at once, and
// releasing one leaves the other alone.
func TestDirectTwoDependenciesAreIndependent(t *testing.T) {
	r := newDirect(t, nil)
	r.s.track = true
	a, b := scoped(dreq("uid-1", nil), "db"), scoped(dreq("uid-1", nil), "cache-db")
	na, nb := nameOf(a), nameOf(b)
	if na == nb {
		t.Fatalf("both dependencies are named %s", na)
	}
	secret := func(name string) error {
		return r.c.Get(t.Context(), types.NamespacedName{Namespace: adminNS, Name: PasswordSecretName(name)}, &corev1.Secret{})
	}
	for _, rq := range []deps.Request{a, b} {
		got, err := r.p.Provision(t.Context(), rq)
		if err != nil {
			t.Fatal(err)
		}
		if string(got["dbname"]) != nameOf(rq) || string(got["username"]) != nameOf(rq) {
			t.Errorf("%s is bound to %q/%q, want %s", rq.Dep.Name, got["dbname"], got["username"], nameOf(rq))
		}
		if err := secret(nameOf(rq)); err != nil {
			t.Errorf("password Secret of %s: %v", rq.Dep.Name, err)
		}
	}
	for _, n := range []string{na, nb} {
		if st := r.s.named[n]; !st.roleExists || !st.dbExists || st.dbOwner != n || st.roleComment != roleMark+"uid-1" {
			t.Errorf("%s on the instance = %+v", n, st)
		}
	}

	// Release db: only its statements run, only its role, database and Secret go.
	r.s.execs = nil
	if err := r.p.Deprovision(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	for _, e := range r.s.execs {
		if strings.Contains(e, nb) {
			t.Errorf("releasing db touched the other dependency: %s", e)
		}
	}
	if st := r.s.named[na]; st.roleExists || st.dbExists {
		t.Errorf("db is still on the instance: %+v", st)
	}
	if st := r.s.named[nb]; !st.roleExists || !st.dbExists {
		t.Errorf("cache-db was dropped: %+v", st)
	}
	if err := secret(na); !apierrors.IsNotFound(err) {
		t.Errorf("db's Secret survived: %v", err)
	}
	if err := secret(nb); err != nil {
		t.Errorf("cache-db's Secret was removed: %v", err)
	}

	// Existing (the orphan-on-delete Event) lists only the dependency it is asked about.
	got, err := r.p.Existing(t.Context(), b)
	if all := strings.Join(got, "\n"); err != nil || !strings.Contains(all, "Database "+nb) || strings.Contains(all, na) {
		t.Errorf("Existing = %q, %v", got, err)
	}

	// Deleting the Environment releases the rest.
	if err := r.p.Deprovision(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if st := r.s.named[nb]; st.roleExists || st.dbExists {
		t.Errorf("cache-db is still on the instance: %+v", st)
	}
	if err := secret(nb); !apierrors.IsNotFound(err) {
		t.Errorf("cache-db's Secret survived: %v", err)
	}
}

func TestClusterTwoDependenciesAreIndependent(t *testing.T) {
	r := newRig(t, cluster("", true, true), superuserSecret())
	a, b := scoped(req("uid-1", nil), "db"), scoped(req("uid-1", nil), "cache-db")
	na, nb := nameOf(a), nameOf(b)
	secret := func(name string) error {
		return r.c.Get(t.Context(), types.NamespacedName{Namespace: "databases", Name: PasswordSecretName(name)}, &corev1.Secret{})
	}
	for _, rq := range []deps.Request{a, b} {
		name := nameOf(rq)
		_, _ = r.p.Provision(t.Context(), rq)
		r.markRole(t, objName(name))
		_, _ = r.p.Provision(t.Context(), rq)
		r.markDatabase(t, objName(name))
		if _, err := r.p.Provision(t.Context(), rq); err != nil {
			t.Fatalf("provisioning %s: %v", rq.Dep.Name, err)
		}
	}
	for _, n := range []string{na, nb} {
		r.cr(t, "Database", objName(n)) // fails the test when absent
		r.cr(t, "DatabaseRole", objName(n))
		if err := secret(n); err != nil {
			t.Fatal(err)
		}
	}

	// Release db (a few passes while the CRs finalize): cache-db's CRs and Secret stay.
	r.execs = nil
	var err error
	for range 10 {
		if err = r.p.Deprovision(t.Context(), a); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatalf("db not released: %v", err)
	}
	for _, c := range r.execs {
		if strings.Contains(c, nb) {
			t.Errorf("releasing db touched cache-db: %s", c)
		}
	}
	r.cr(t, "Database", objName(nb))
	r.cr(t, "DatabaseRole", objName(nb))
	if err := secret(na); !apierrors.IsNotFound(err) {
		t.Errorf("db's Secret survived: %v", err)
	}
	if err := secret(nb); err != nil {
		t.Errorf("cache-db's Secret was removed: %v", err)
	}
	if got, err := r.p.Existing(t.Context(), a); err != nil || len(got) != 0 {
		t.Errorf("Existing(db) after release = %q, %v", got, err)
	}
}
