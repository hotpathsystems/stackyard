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

func scoped(rq deps.Request, dep string) deps.Request {
	rq.Dep.Name, rq.ScopedNames = dep, true
	return rq
}

func TestScopedNames(t *testing.T) {
	ident := regexp.MustCompile(`^sy_[0-9a-f]{12}$`)
	seen := map[string]string{}
	for _, uid := range []string{"uid-1", "uid-2", ""} {
		seen[Name(types.UID(uid))] = "legacy " + uid
		for _, dep := range []string{"db", "cache-db", "packaging-db", "a", strings.Repeat("x", 253), "db'; DROP", "données-😀", ""} {
			got := nameOf(scoped(req(uid, nil), dep))
			if !ident.MatchString(got) {
				t.Errorf("name(%q,%q) = %q, want sy_ + 12 hex", uid, dep, got)
			}
			if got != nameOf(scoped(req(uid, nil), dep)) {
				t.Errorf("name(%q,%q) is not deterministic", uid, dep)
			}
			if prev, dup := seen[got]; dup {
				t.Errorf("name(%q,%q) = %q collides with %s", uid, dep, got, prev)
			}
			seen[got] = uid + "/" + dep
			if len(passwordSecretName(got)) > 63 {
				t.Errorf("Secret name for %q too long", got)
			}
		}
	}
	// Not scoped: the name the previous release used.
	if got := nameOf(req("uid-1", nil)); got != Name("uid-1") {
		t.Errorf("unscoped name = %q, want the legacy %q", got, Name("uid-1"))
	}
}

// Two dependencies of one Environment on the same instance: their own role,
// database and password Secret each, and releasing one leaves the other alone.
func TestDirectTwoDependenciesAreIndependent(t *testing.T) {
	r := newDirect(t, nil)
	a, b := scoped(dreq("uid-1", nil), "db"), scoped(dreq("uid-1", nil), "cache-db")
	na, nb := nameOf(a), nameOf(b)
	if na == nb {
		t.Fatalf("both dependencies are named %s", na)
	}
	secret := func(name string) error {
		return r.c.Get(t.Context(), types.NamespacedName{Namespace: adminNS, Name: passwordSecretName(name)}, &corev1.Secret{})
	}
	for _, rq := range []deps.Request{a, b} {
		// The scripted server holds one role and database: start each from nothing.
		r.s.roleExists, r.s.dbExists = false, false
		got, err := r.p.Provision(t.Context(), rq)
		if err != nil {
			t.Fatal(err)
		}
		if string(got["dbname"]) != nameOf(rq) {
			t.Errorf("%s is bound to database %q, want %s", rq.Dep.Name, got["dbname"], nameOf(rq))
		}
	}
	created := strings.Join(r.s.ran("CREATE"), "\n")
	for _, name := range []string{na, nb} {
		if strings.Count(created, `"`+name+`"`) < 3 { // role, database, and the owner of the database
			t.Errorf("no CREATE ROLE/DATABASE for %s in:\n%s", name, created)
		}
		if err := secret(name); err != nil {
			t.Errorf("password Secret of %s: %v", name, err)
		}
	}

	// Release only db: only its statements run and only its Secret goes.
	r.s.roleExists, r.s.roleComment, r.s.dbExists, r.s.dbOwner = true, roleMark+"uid-1", true, na
	r.s.execs = nil
	if err := r.p.Deprovision(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	for _, e := range r.s.execs {
		if strings.Contains(e, nb) {
			t.Errorf("releasing db touched the other dependency: %s", e)
		}
	}
	if len(r.s.ran("DROP DATABASE")) != 1 || len(r.s.ran("DROP ROLE")) != 1 {
		t.Errorf("releasing db ran %q", r.s.execs)
	}
	if err := secret(na); !apierrors.IsNotFound(err) {
		t.Errorf("db's Secret survived: %v", err)
	}
	if err := secret(nb); err != nil {
		t.Errorf("cache-db's Secret was removed: %v", err)
	}

	// Existing (the orphan-on-delete Event) lists only the dependency it is asked about.
	r.s.roleExists, r.s.roleComment, r.s.dbExists, r.s.dbOwner = true, roleMark+"uid-1", true, nb
	got, err := r.p.Existing(t.Context(), b)
	if all := strings.Join(got, "\n"); err != nil || !strings.Contains(all, "Database "+nb) || strings.Contains(all, na) {
		t.Errorf("Existing = %q, %v", got, err)
	}

	// Deleting the Environment releases the rest.
	if err := r.p.Deprovision(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if err := secret(nb); !apierrors.IsNotFound(err) {
		t.Errorf("cache-db's Secret survived: %v", err)
	}
}

// An Environment provisioned by the previous release keeps its sy_<hex> names:
// requests that are not scoped still resolve to them.
func TestDirectLegacyDependencyKeepsItsName(t *testing.T) {
	r := newDirect(t, nil)
	legacy := dreq("uid-1", nil)
	if _, err := r.p.Provision(t.Context(), legacy); err != nil {
		t.Fatal(err)
	}
	if got := r.s.ran("CREATE ROLE"); len(got) != 1 || !strings.Contains(got[0], `"`+Name("uid-1")+`"`) {
		t.Fatalf("legacy role = %q", got)
	}
	r.s.execs = nil
	if _, err := r.p.Provision(t.Context(), legacy); err != nil || len(r.s.ran("CREATE")) != 0 || len(r.s.ran("DROP")) != 0 {
		t.Fatalf("re-provision = %v, ran %q; want nothing created or dropped", err, r.s.execs)
	}
	if _, ok := r.password(t, "uid-1"); !ok {
		t.Error("legacy password Secret not found under the legacy name")
	}
}

func TestClusterTwoDependenciesAreIndependent(t *testing.T) {
	r := newRig(t, cluster("", true, true), superuserSecret())
	a, b := scoped(req("uid-1", nil), "db"), scoped(req("uid-1", nil), "cache-db")
	na, nb := nameOf(a), nameOf(b)
	secret := func(name string) error {
		return r.c.Get(t.Context(), types.NamespacedName{Namespace: "databases", Name: passwordSecretName(name)}, &corev1.Secret{})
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
