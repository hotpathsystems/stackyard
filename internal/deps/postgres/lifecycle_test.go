package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	v1 "github.com/Jacobbrewer1/stackyard/api/v1alpha1"
	"github.com/Jacobbrewer1/stackyard/internal/deps"
)

// provisioned brings uid's database fully up and clears the recorded SQL.
func (r *rig) provisioned(t *testing.T, uid string, mut func(*v1.PostgresClassSpec)) deps.Request {
	t.Helper()
	rq := req(uid, mut)
	name := Name(types.UID(uid))
	_, _ = r.p.Provision(t.Context(), rq)
	r.markRole(t, objName(name))
	_, _ = r.p.Provision(t.Context(), rq)
	r.markDatabase(t, objName(name))
	if b, err := r.p.Provision(t.Context(), rq); err != nil || !b.Ready {
		t.Fatalf("provisioning %s: %+v %v", uid, b, err)
	}
	r.execs, r.dbs, r.dsns, r.cas = nil, 0, nil, nil
	return rq
}

func (r *rig) policy(t *testing.T, kind, name, field string) string {
	t.Helper()
	got, _, _ := unstructured.NestedString(r.cr(t, kind, name).Object, "spec", field)
	return got
}

func TestDeprovisionOrder(t *testing.T) {
	r := newRig(t, cluster("", true, true), superuserSecret())
	rq := r.provisioned(t, "uid-1", nil)
	name := Name("uid-1")
	cr := objName(name)
	pass := func(n int) error {
		t.Helper()
		err := r.p.Deprovision(t.Context(), rq)
		t.Logf("pass %d: %v (SQL %d)", n, err, len(r.execs))
		return err
	}

	// 1. The Database CR goes to retain before any SQL runs.
	if err := pass(1); !errors.Is(err, deps.ErrPending) {
		t.Fatalf("pass 1 = %v, want ErrPending", err)
	}
	if got := r.policy(t, "Database", cr, "databaseReclaimPolicy"); got != "retain" {
		t.Errorf("databaseReclaimPolicy = %q, want retain", got)
	}
	if len(r.execs) != 0 {
		t.Fatalf("SQL ran before the Database CR was on retain: %v", r.execs)
	}

	// 2-3. The database is force-dropped, then the CR deleted.
	if err := pass(2); !errors.Is(err, deps.ErrPending) {
		t.Fatalf("pass 2 = %v, want ErrPending", err)
	}
	if len(r.execs) != 4 || !strings.HasPrefix(r.execs[0], "ALTER DATABASE") || !strings.HasSuffix(r.execs[3], "WITH (FORCE)") {
		t.Errorf("SQL = %v", r.execs)
	}
	if err := r.c.Get(t.Context(), types.NamespacedName{Namespace: "databases", Name: cr}, dbObj()); !apierrors.IsNotFound(err) {
		t.Errorf("Database CR not deleted: %v", err)
	}
	r.existDB, r.execs = false, nil

	// 4-5. DROP OWNED in postgres and template1, then the role CR goes to retain.
	if err := pass(3); !errors.Is(err, deps.ErrPending) {
		t.Fatalf("pass 3 = %v, want ErrPending", err)
	}
	if len(r.execs) != 2 || r.execs[0] != `DROP OWNED BY "`+name+`"` || r.execs[1] != r.execs[0] ||
		!strings.Contains(strings.Join(r.dsns, " "), "/template1?") {
		t.Errorf("DROP OWNED: SQL %v on %v", r.execs, r.dsns)
	}
	if got := r.policy(t, "DatabaseRole", cr, "databaseRoleReclaimPolicy"); got != "retain" {
		t.Errorf("databaseRoleReclaimPolicy = %q, want retain", got)
	}
	r.execs = nil

	// Role CR deleted, then DROP ROLE and the password Secret.
	if err := pass(4); !errors.Is(err, deps.ErrPending) {
		t.Fatalf("pass 4 = %v, want ErrPending", err)
	}
	r.roleOK, r.execs = false, nil
	if err := pass(5); err != nil {
		t.Fatalf("pass 5 = %v", err)
	}
	if len(r.execs) != 1 || r.execs[0] != `DROP ROLE IF EXISTS "`+name+`"` {
		t.Errorf("SQL = %v, want DROP ROLE IF EXISTS", r.execs)
	}
	var sec corev1.Secret
	if err := r.c.Get(t.Context(), types.NamespacedName{Namespace: "databases", Name: passwordSecretName(name)}, &sec); !apierrors.IsNotFound(err) {
		t.Errorf("password Secret left behind: %v", err)
	}

	// Again: everything is gone and that is success.
	if err := pass(6); err != nil {
		t.Errorf("repeat = %v", err)
	}
}

func TestDeprovisionPendingCarriesCNPGMessage(t *testing.T) {
	r := newRig(t, cluster("", true, true), superuserSecret())
	rq := r.provisioned(t, "uid-1", nil)
	db := r.cr(t, "Database", objName(Name("uid-1")))
	_ = unstructured.SetNestedField(db.Object, false, "status", "applied")
	_ = unstructured.SetNestedField(db.Object, "cannot drop: in use", "status", "message")
	if err := r.c.Update(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	_ = r.p.Deprovision(t.Context(), rq) // to retain
	err := r.p.Deprovision(t.Context(), rq)
	if !errors.Is(err, deps.ErrPending) || !strings.Contains(err.Error(), "cannot drop: in use") {
		t.Fatalf("err = %v, want pending with CNPG's message", err)
	}
}

// The target comes from the request's class, not from anything re-read.
func TestDeprovisionUsesTheClassItIsGiven(t *testing.T) {
	other := cluster("", true, true)
	other.SetName("elsewhere")
	r := newRig(t, cluster("", true, true), other, superuserSecret())
	rq := req("uid-1", func(s *v1.PostgresClassSpec) { s.ClusterName = "elsewhere" })
	if err := r.p.Deprovision(t.Context(), rq); err == nil || errors.Is(err, deps.ErrPending) {
		t.Fatalf("err = %v: the Secrets of cluster elsewhere do not exist, so this must fail there, not on shared-pg", err)
	} else if !strings.Contains(err.Error(), "elsewhere-superuser") {
		t.Errorf("err = %v, want it to name elsewhere-superuser", err)
	}
}

func TestExisting(t *testing.T) {
	r := newRig(t, cluster("", true, true), superuserSecret())
	rq := req("uid-1", nil)
	if got, err := r.p.Existing(t.Context(), rq); err != nil || len(got) != 0 {
		t.Fatalf("nothing provisioned yet: %v, %v", got, err)
	}
	_, _ = r.p.Provision(t.Context(), rq) // password Secret + role
	got, err := r.p.Existing(t.Context(), rq)
	if err != nil || len(got) != 2 || !strings.HasPrefix(got[0], "DatabaseRole ") || !strings.HasPrefix(got[1], "Secret ") {
		t.Errorf("Existing = %v, %v; want the role and the Secret only", got, err)
	}
}

func TestTLSIsVerifiedWithTheClusterCA(t *testing.T) {
	r := newRig(t, cluster("", true, true), superuserSecret())
	r.provisioned(t, "uid-1", nil)
	// A class change makes the SQL run again.
	b, err := r.p.Provision(t.Context(), req("uid-1", func(s *v1.PostgresClassSpec) { s.StatementTimeout.Duration = time.Minute }))
	if err != nil || !b.Ready {
		t.Fatal(b, err)
	}
	if len(r.dsns) == 0 {
		t.Fatal("no connection made")
	}
	for i, dsn := range r.dsns {
		for _, want := range []string{"sslmode=verify-full", "application_name=stackyard", "statement_timeout=60s", "lock_timeout=10s", "shared-pg-rw.databases.svc"} {
			if !strings.Contains(dsn, want) {
				t.Errorf("dsn %d lacks %q: %s", i, want, dsn)
			}
		}
		if !strings.Contains(string(r.cas[i]), "BEGIN CERTIFICATE") {
			t.Errorf("connection %d got no CA", i)
		}
	}
	if string(b.Data["ca.crt"]) != string(caSecret().Data["ca.crt"]) || !strings.Contains(string(b.Data["uri"]), "sslmode=verify-full") {
		t.Errorf("binding does not carry the CA / verify-full: %v", keys(b.Data))
	}
}

func TestMissingCAIsAFailure(t *testing.T) {
	r := newRig(t, cluster("", true, true), superuserSecret())
	rq := r.provisioned(t, "uid-1", nil)
	if err := r.c.Delete(t.Context(), caSecret()); err != nil {
		t.Fatal(err)
	}
	var de *deps.Error
	if _, err := r.p.Provision(t.Context(), rq); !errors.As(err, &de) || !strings.Contains(err.Error(), "shared-pg-ca") {
		t.Fatalf("err = %v, want DependencyFailed naming the CA Secret", err)
	}
}

func TestConnectionLimitDriftIsReconciled(t *testing.T) {
	r := newRig(t, cluster("", true, true), superuserSecret())
	name := Name("uid-1")
	r.provisioned(t, "uid-1", nil)
	bigger := req("uid-1", func(s *v1.PostgresClassSpec) { s.ConnectionLimit = 25 })
	_, err := r.p.Provision(t.Context(), bigger)
	if err != nil {
		t.Fatal(err)
	}
	got, _, _ := unstructured.NestedInt64(r.cr(t, "DatabaseRole", objName(name)).Object, "spec", "connectionLimit")
	if got != 25 {
		t.Errorf("connectionLimit = %d, want 25 after the class changed", got)
	}

	// The new limit is admitted like a new role: 77 budget, nothing else used, so 80 is too much.
	huge := req("uid-1", func(s *v1.PostgresClassSpec) { s.ConnectionLimit = 80 })
	var de *deps.Error
	if _, err := r.p.Provision(t.Context(), huge); !errors.As(err, &de) || de.Reason != deps.ReasonCapacityExceeded {
		t.Fatalf("err = %v, want CapacityExceeded", err)
	}
	got, _, _ = unstructured.NestedInt64(r.cr(t, "DatabaseRole", objName(name)).Object, "spec", "connectionLimit")
	if got != 25 {
		t.Errorf("a refused increase must not be applied: connectionLimit = %d", got)
	}
}

func TestAdmissionIgnoresTerminatingRolesAndHonoursReserves(t *testing.T) {
	role := func(n string, limit int64, terminating bool) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"cluster": map[string]any{"name": "shared-pg"}, "connectionLimit": limit}}}
		u.SetGroupVersionKind(gvkRole)
		u.SetNamespace("databases")
		u.SetName(n)
		u.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "stackyard"})
		if terminating {
			now := metav1.Now()
			u.SetDeletionTimestamp(&now)
			u.SetFinalizers([]string{"x"})
		}
		return u
	}
	// Default budget: 100 - 3 (superuser) - 20 (class) = 77. A terminating 70 does not count.
	r := newRig(t, cluster("", true, true), superuserSecret(), role("sy-gone", 70, true))
	if b, err := r.p.Provision(t.Context(), req("uid-1", nil)); err != nil || b.Ready {
		t.Fatalf("a terminating role must not use budget: %+v %v", b, err)
	}

	// superuser_reserved_connections is read from the Cluster.
	c := cluster("100", true, true)
	_ = unstructured.SetNestedField(c.Object, "75", "spec", "postgresql", "parameters", "superuser_reserved_connections")
	r = newRig(t, c, superuserSecret())
	var de *deps.Error
	// 100 - 75 - default class reserve 10 = 15 connections left: 10 fit, 20 do not.
	over := func(s *v1.PostgresClassSpec) { s.ReserveConnections, s.ConnectionLimit = nil, 20 }
	if _, err := r.p.Provision(t.Context(), req("uid-1", over)); !errors.As(err, &de) || de.Reason != deps.ReasonCapacityExceeded {
		t.Fatalf("err = %v, want CapacityExceeded", err)
	}
	fits := func(s *v1.PostgresClassSpec) { s.ReserveConnections, s.ConnectionLimit = nil, 10 }
	if b, err := r.p.Provision(t.Context(), req("uid-2", fits)); err != nil || b.Ready {
		t.Fatalf("10 must be admitted: %+v %v", b, err)
	}
}

func TestDefaultReserveIsTen(t *testing.T) {
	if got := classReserve(&v1.PostgresClassSpec{}); got != 10 {
		t.Errorf("default reserve = %d, want 10", got)
	}
	zero := int32(0)
	if got := classReserve(&v1.PostgresClassSpec{ReserveConnections: &zero}); got != 0 {
		t.Errorf("explicit 0 must stay 0, got %d", got)
	}
}

func TestTemplateGateNamesTheBlockerAndIgnoresStuckOnes(t *testing.T) {
	mut := func(s *v1.PostgresClassSpec) { s.Template = "seed_shop" }
	r := newRig(t, cluster("", true, true), superuserSecret())
	a, b := Name("uid-a"), Name("uid-b")
	_, _ = r.p.Provision(t.Context(), req("uid-a", mut))
	r.markRole(t, objName(a))
	_, _ = r.p.Provision(t.Context(), req("uid-a", mut)) // a's copy, unapplied
	_, _ = r.p.Provision(t.Context(), req("uid-b", mut))
	r.markRole(t, objName(b))

	bind, err := r.p.Provision(t.Context(), req("uid-b", mut))
	if err != nil || !strings.Contains(bind.Message, "Database "+objName(a)) {
		t.Fatalf("b = %+v, %v; want the message to name Database %s", bind, err, objName(a))
	}

	// a's copy has been stuck longer than the timeout: it stops blocking b.
	db := r.cr(t, "Database", objName(a))
	db.SetCreationTimestamp(metav1.NewTime(r.now.Add(-2 * DefaultTimeout)))
	if err := r.c.Update(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if bind, err = r.p.Provision(t.Context(), req("uid-b", mut)); err != nil || strings.Contains(bind.Message, "being copied") {
		t.Fatalf("b = %+v, %v; a stuck copy must not block", bind, err)
	}
	r.cr(t, "Database", objName(b))
}

func TestDeprovisionSQLFailureKeepsGoing(t *testing.T) {
	r := newRig(t, cluster("", true, true), superuserSecret())
	rq := r.provisioned(t, "uid-1", nil)
	r.p.Dial = func(context.Context, string, []byte) (conn, error) { return nil, errors.New("boom") }
	_ = r.p.Deprovision(t.Context(), rq) // retain
	var de *deps.Error
	if err := r.p.Deprovision(t.Context(), rq); !errors.As(err, &de) {
		t.Fatalf("err = %v, want a typed failure", err)
	}
	// The CR is still there: nothing was deleted without the SQL having run.
	r.cr(t, "Database", objName(Name("uid-1")))
}
