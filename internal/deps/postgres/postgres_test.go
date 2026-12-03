package postgres

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/deps"
)

func TestName(t *testing.T) {
	a, b := Name("uid-a"), Name("uid-b")
	if a == b || a != Name("uid-a") {
		t.Fatalf("Name must be deterministic and distinct: %q %q", a, b)
	}
	if len(a) != len("sy_")+12 || !strings.HasPrefix(a, "sy_") || strings.Trim(a[3:], "0123456789abcdef") != "" {
		t.Errorf("Name = %q, want sy_ + 12 hex", a)
	}
	if got := objName(a); got != "sy-"+a[3:] || len(passwordSecretName(a)) > 63 {
		t.Errorf("objName = %q", got)
	}
}

func spec() *v1.PostgresClassSpec {
	d := func(s string) *metav1.Duration { x, _ := time.ParseDuration(s); return &metav1.Duration{Duration: x} }
	return &v1.PostgresClassSpec{
		ClusterName: "shared-pg", ClusterNamespace: "databases", ConnectionLimit: 10,
		StatementTimeout: d("30s"), LockTimeout: d("10s"), IdleInTransactionSessionTimeout: d("1m"),
		ReserveConnections: ptr.To(int32(20)),
	}
}

func TestQuotingResistsInjection(t *testing.T) {
	got := dropStatements(`x"; DROP DATABASE postgres; --`)
	if !strings.Contains(got[0], `"x""; DROP DATABASE postgres; --"`) {
		t.Errorf("identifier not escaped: %s", got[0])
	}
	if !strings.Contains(got[2], `'x"; DROP DATABASE postgres; --'`) {
		t.Errorf("literal not escaped: %s", got[2])
	}
	if q := literal("a'b"); q != `'a''b'` {
		t.Errorf("literal = %s", q)
	}
}

func TestDropStatementsOrder(t *testing.T) {
	got := dropStatements("sy_ab")
	for i, prefix := range []string{"ALTER DATABASE", "REVOKE CONNECT", "SELECT pg_catalog.pg_terminate_backend", "DROP DATABASE IF EXISTS"} {
		if !strings.HasPrefix(got[i], prefix) {
			t.Errorf("statement %d = %q, want prefix %q", i, got[i], prefix)
		}
	}
	if !strings.HasSuffix(got[3], "WITH (FORCE)") {
		t.Errorf("drop must force: %s", got[3])
	}
}

func TestReassignStatementRestoresDatabaseOwners(t *testing.T) {
	s := reassignStatement("sy_new", "sy_new", "seed_owner")
	for _, want := range []string{`REASSIGN OWNED BY "seed_owner" TO "sy_new"`, `'"seed_owner"'::pg_catalog.regrole`, `datname <> 'sy_new'`, "ALTER DATABASE %I OWNER TO %I", "ALTER TABLESPACE %I OWNER TO %I"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in\n%s", want, s)
		}
	}
	if strings.Index(s, "CREATE TEMP TABLE") > strings.Index(s, "REASSIGN OWNED") {
		t.Error("database owners must be recorded before REASSIGN OWNED")
	}
}

func TestMaxConnectionsAndAdmit(t *testing.T) {
	cluster := func(v string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{}}
		if v != "" {
			_ = unstructured.SetNestedField(u.Object, v, "spec", "postgresql", "parameters", "max_connections")
		}
		return u
	}
	for _, tc := range []struct {
		param   string
		want    int64
		wantErr bool
	}{{"", 100, false}, {"250", 250, false}, {"lots", 0, true}, {"0", 0, true}} {
		got, err := MaxConnections(cluster(tc.param))
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("MaxConnections(%q) = %d, %v; want %d, err=%t", tc.param, got, err, tc.want, tc.wantErr)
		}
	}

	tests := []struct {
		name                  string
		max, reserve, used, n int64
		ok                    bool
	}{
		{"fits exactly", 100, 20, 70, 10, true},
		{"one over", 100, 20, 71, 10, false},
		{"empty cluster", 100, 20, 0, 10, true},
		{"limit larger than budget", 100, 95, 0, 10, false},
		{"no reserve", 100, 0, 90, 10, true},
	}
	for _, tc := range tests {
		err := Admit(tc.max, tc.reserve, tc.used, tc.n)
		var de *deps.Error
		if tc.ok != (err == nil) || (err != nil && (!errors.As(err, &de) || de.Reason != v1.ReasonCapacityExceeded)) {
			t.Errorf("%s: Admit = %v, want ok=%t with CapacityExceeded", tc.name, err, tc.ok)
		}
	}
}

func TestBindingData(t *testing.T) {
	s := spec()
	d := BindingData(s, "sy_ab", "p@ss/w:rd?", []byte("CA"))
	want := map[string]string{
		"host": "shared-pg-rw.databases.svc", "port": "5432", "dbname": "sy_ab", "username": "sy_ab", "password": "p@ss/w:rd?",
		"uri": "postgres://sy_ab:p%40ss%2Fw%3Ard%3F@shared-pg-rw.databases.svc:5432/sy_ab?sslmode=verify-full", "ca.crt": "CA",
	}
	for k, v := range want {
		if string(d[k]) != v {
			t.Errorf("%s = %q, want %q", k, d[k], v)
		}
	}
	if _, ok := d["pooler-uri"]; ok || len(d) != len(want) {
		t.Errorf("keys = %v, want exactly %d without pooler-uri", keys(d), len(want))
	}
	s.PoolerServiceName = "shared-pg-pooler-rw"
	d = BindingData(s, "sy_ab", "pw", []byte("CA"))
	if got := string(d["pooler-uri"]); got != "postgres://sy_ab:pw@shared-pg-pooler-rw.databases.svc:5432/sy_ab?sslmode=verify-full" {
		t.Errorf("pooler-uri = %q", got)
	}
}

func keys(m map[string][]byte) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	slices.Sort(k)
	return k
}

func TestEgress(t *testing.T) {
	class := v1.DependencyClass{Spec: v1.DependencyClassSpec{Type: v1.DependencyTypePostgres, Postgres: spec()}}
	r := (&Provider{}).Egress(class)
	if len(r) != 1 || len(r[0].To) != 1 || r[0].Ports[0].Port.IntValue() != 5432 {
		t.Fatalf("Egress = %+v", r)
	}
	if got := r[0].To[0].PodSelector.MatchLabels["cnpg.io/cluster"]; got != "shared-pg" {
		t.Errorf("pod selector = %v", r[0].To[0].PodSelector.MatchLabels)
	}
	if got := r[0].To[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]; got != "databases" {
		t.Errorf("namespace selector = %v", r[0].To[0].NamespaceSelector.MatchLabels)
	}
	class.Spec.Postgres.PoolerServiceName = "pooler"
	r = (&Provider{}).Egress(class)
	if len(r[0].To) != 2 || r[0].To[1].PodSelector.MatchLabels["cnpg.io/poolerName"] != "pooler" {
		t.Errorf("pooler peer missing: %+v", r[0].To)
	}
}

// --- provider flow against a fake API server and a fake SQL connection ---

type fakeConn struct {
	mu       *sync.Mutex
	execs    *[]string
	existing *bool  // does the database exist (for drop)
	roleOK   *bool  // does the role exist
	owner    string // template owner
	super    bool   // template owner is a superuser
	failExec func(string) error
}

func (f fakeConn) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failExec != nil {
		if err := f.failExec(sql); err != nil {
			return pgconn.CommandTag{}, err
		}
	}
	*f.execs = append(*f.execs, sql)
	return pgconn.CommandTag{}, nil
}

type row func(dest ...any) error

func (r row) Scan(dest ...any) error { return r(dest...) }

func (f fakeConn) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	return row(func(dest ...any) error {
		switch {
		case strings.Contains(sql, "rolsuper"):
			*dest[0].(*string), *dest[1].(*bool) = f.owner, f.super
		case strings.Contains(sql, "pg_roles") && !*f.roleOK, strings.Contains(sql, "pg_database") && !*f.existing:
			return pgx.ErrNoRows
		default:
			*dest[0].(*int) = 1
		}
		return nil
	})
}

func (f fakeConn) Close(context.Context) error { return nil }

type rig struct {
	p       *Provider
	c       client.Client
	execs   []string
	dbs     int // dial count
	now     time.Time
	existDB bool
	roleOK  bool
	dsns    []string // every DSN dialled
	cas     [][]byte // every CA passed to Dial
	owner   string
	super   bool
	mu      sync.Mutex
}

func newRig(t *testing.T, objs ...client.Object) *rig {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	r := &rig{now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), existDB: true, roleOK: true, owner: "seed_owner"}
	objs = append(objs, caSecret())
	r.c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	r.p = &Provider{
		Client: r.c, Reader: r.c, Now: func() time.Time { return r.now },
		Dial: func(_ context.Context, dsn string, ca []byte, _ string) (conn, error) {
			r.mu.Lock()
			r.dbs++
			r.dsns, r.cas = append(r.dsns, dsn), append(r.cas, ca)
			r.mu.Unlock()
			return fakeConn{mu: &r.mu, execs: &r.execs, existing: &r.existDB, roleOK: &r.roleOK, owner: r.owner, super: r.super}, nil
		},
	}
	return r
}

func cluster(maxConns string, superuser, ready bool) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"enableSuperuserAccess": superuser}}}
	u.SetGroupVersionKind(gvkCluster)
	u.SetNamespace("databases")
	u.SetName("shared-pg")
	if maxConns != "" {
		_ = unstructured.SetNestedField(u.Object, maxConns, "spec", "postgresql", "parameters", "max_connections")
	}
	if ready {
		_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{"type": "Ready", "status": "True"}}, "status", "conditions")
	}
	return u
}

func superuserSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-pg-superuser", Namespace: "databases"},
		Data:       map[string][]byte{"username": []byte("postgres"), "password": []byte("su")},
	}
}

func caSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-pg-ca", Namespace: "databases"},
		Data:       map[string][]byte{"ca.crt": []byte("-----BEGIN CERTIFICATE-----\nfake\n-----END CERTIFICATE-----\n")},
	}
}

func env(uid string) *v1.Environment {
	return &v1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "team", UID: types.UID(uid)}}
}

func req(uid string, mutate func(*v1.PostgresClassSpec)) deps.Request {
	s := spec()
	if mutate != nil {
		mutate(s)
	}
	return deps.Request{
		Env:   env(uid),
		Dep:   v1.RevisionDependency{Name: "postgres", ClassName: "pg-logical", BindingSecretName: "postgres-binding"},
		Class: v1.DependencyClass{Spec: v1.DependencyClassSpec{Type: v1.DependencyTypePostgres, Postgres: s}},
	}
}

// markApplied is what the CNPG controller does once it has reconciled a CR.
func (r *rig) markApplied(t *testing.T, gvk interface{ String() string }, kind, name string) {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(cnpg.WithKind(kind))
	if err := r.c.Get(t.Context(), types.NamespacedName{Namespace: "databases", Name: name}, u); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(u.Object, true, "status", "applied")
	_ = unstructured.SetNestedField(u.Object, u.GetGeneration(), "status", "observedGeneration")
	if err := r.c.Update(t.Context(), u); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) markRole(t *testing.T, name string) {
	t.Helper()
	r.markApplied(t, nil, "DatabaseRole", name)
}

func (r *rig) markDatabase(t *testing.T, name string) {
	t.Helper()
	r.markApplied(t, nil, "Database", name)
}

func (r *rig) cr(t *testing.T, kind, name string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(cnpg.WithKind(kind))
	if err := r.c.Get(t.Context(), types.NamespacedName{Namespace: "databases", Name: name}, u); err != nil {
		t.Fatal(err)
	}
	return u
}

// pendingMsg returns the message of a *deps.PendingError.
func pendingMsg(err error) (string, bool) {
	var pe *deps.PendingError
	if errors.As(err, &pe) {
		return pe.Message, true
	}
	return "", false
}

func firstMsg(err error) string { m, _ := pendingMsg(err); return m }

// failed reports a Provision error that is not just "still being created".
func failed(err error) bool { return err != nil && !isPending(err) }

func isPending(err error) bool { _, ok := pendingMsg(err); return ok }

func TestProvisionFlow(t *testing.T) {
	r := newRig(t, cluster("", true, true), superuserSecret())
	rq := req("uid-1", nil)
	name := Name("uid-1")

	// Pass 1: password Secret and DatabaseRole are created; nothing is applied yet.
	b, err := r.p.Provision(t.Context(), rq)
	if msg, _ := pendingMsg(err); !strings.Contains(msg, "DatabaseRole") {
		t.Fatalf("pass 1 = %+v, %v; want waiting on DatabaseRole", b, err)
	}
	role := r.cr(t, "DatabaseRole", objName(name))
	spec, _, _ := unstructured.NestedMap(role.Object, "spec")
	for k, want := range map[string]any{
		"name": name, "login": true, "superuser": false, "createdb": false, "createrole": false, "replication": false,
		"connectionLimit": int64(10), "databaseRoleReclaimPolicy": "delete", "ensure": "present",
	} {
		if spec[k] != want {
			t.Errorf("role spec.%s = %v (%T), want %v", k, spec[k], spec[k], want)
		}
	}
	if pw, _, _ := unstructured.NestedString(spec, "passwordSecret", "name"); pw != passwordSecretName(name) {
		t.Errorf("passwordSecret = %q", pw)
	}
	var sec corev1.Secret
	if err := r.c.Get(t.Context(), types.NamespacedName{Namespace: "databases", Name: passwordSecretName(name)}, &sec); err != nil {
		t.Fatal(err)
	}
	if sec.Type != corev1.SecretTypeBasicAuth || sec.Labels[labelEnvUID] != "uid-1" {
		t.Errorf("password Secret type/labels = %s %v", sec.Type, sec.Labels)
	}

	// Pass 2: role applied; the Database is created.
	r.markRole(t, objName(name))
	if b, err = r.p.Provision(t.Context(), rq); !strings.Contains(firstMsg(err), "Database sy_") {
		t.Fatalf("pass 2 = %+v, %v; want waiting on Database", b, err)
	}
	db := r.cr(t, "Database", objName(name))
	dspec, _, _ := unstructured.NestedMap(db.Object, "spec")
	if dspec["owner"] != name || dspec["name"] != name || dspec["databaseReclaimPolicy"] != "delete" {
		t.Errorf("database spec = %v", dspec)
	}
	if _, has := dspec["template"]; has {
		t.Error("no template configured, none may be set")
	}
	if len(r.execs) != 0 {
		t.Fatalf("SQL ran before the database was applied: %v", r.execs)
	}

	// Pass 3: database applied; hardened once, binding returned.
	r.markDatabase(t, objName(name))
	if b, err = r.p.Provision(t.Context(), rq); err != nil {
		t.Fatalf("pass 3 = %+v, %v; want Ready", b, err)
	}
	if len(r.execs) != 8 || !strings.HasPrefix(r.execs[0], "REVOKE ALL ON DATABASE") || r.execs[6] != "REVOKE ALL ON SCHEMA public FROM PUBLIC" {
		t.Errorf("SQL = %v", r.execs)
	}
	if got := string(b["username"]); got != name {
		t.Errorf("username = %q", got)
	}
	if !strings.Contains(string(b["uri"]), string(b["password"])) || len(b["password"]) < 32 {
		t.Errorf("binding = %v", keys(b))
	}

	// Pass 4: nothing to do, no SQL, same password.
	dials := r.dbs
	b2, err := r.p.Provision(t.Context(), rq)
	if err != nil || r.dbs != dials || !bytes.Equal(b2["password"], b["password"]) {
		t.Errorf("pass 4 = %v (dials %d -> %d)", err, dials, r.dbs)
	}

	// A class change re-runs the SQL.
	rq2 := req("uid-1", func(s *v1.PostgresClassSpec) { s.StatementTimeout.Duration = time.Minute })
	if _, err := r.p.Provision(t.Context(), rq2); err != nil || r.dbs == dials {
		t.Errorf("class change did not re-run SQL: %v", err)
	}
}

func TestProvisionTemplate(t *testing.T) {
	mut := func(s *v1.PostgresClassSpec) { s.Template = "seed_shop" }
	r := newRig(t, cluster("", true, true), superuserSecret())
	a, b := Name("uid-a"), Name("uid-b")

	if bind, err := r.p.Provision(t.Context(), req("uid-a", mut)); !isPending(err) {
		t.Fatalf("a pass 1: %+v %v", bind, err)
	}
	r.markRole(t, objName(a))
	if _, err := r.p.Provision(t.Context(), req("uid-a", mut)); failed(err) {
		t.Fatal(err)
	}
	if got, _, _ := unstructured.NestedString(r.cr(t, "Database", objName(a)).Object, "spec", "template"); got != "seed_shop" {
		t.Errorf("template = %q", got)
	}

	// b must wait while a's copy is unapplied...
	if _, err := r.p.Provision(t.Context(), req("uid-b", mut)); failed(err) {
		t.Fatal(err)
	}
	r.markRole(t, objName(b))
	bind, err := r.p.Provision(t.Context(), req("uid-b", mut))
	if !strings.Contains(firstMsg(err), "being copied") {
		t.Fatalf("b = %+v, %v; want waiting for the template", bind, err)
	}
	if err := r.c.Get(t.Context(), types.NamespacedName{Namespace: "databases", Name: objName(b)}, dbObj()); !apierrors.IsNotFound(err) {
		t.Errorf("b's Database must not exist yet, err = %v", err)
	}
	// ...and proceed once a is applied.
	r.markDatabase(t, objName(a))
	if bind, err = r.p.Provision(t.Context(), req("uid-b", mut)); !isPending(err) {
		t.Fatalf("b after a applied: %+v, %v", bind, err)
	}
	r.cr(t, "Database", objName(b))

	// Ownership hand-over runs on a second connection, in the new database.
	if _, err := r.p.Provision(t.Context(), req("uid-a", mut)); failed(err) {
		t.Fatal(err)
	}
	if last := r.execs[len(r.execs)-1]; !strings.Contains(last, `REASSIGN OWNED BY "seed_owner" TO "`+a+`"`) {
		t.Errorf("last SQL = %s", last)
	}
	if r.dbs != 2 {
		t.Errorf("dials = %d, want 2 (maintenance + new database)", r.dbs)
	}
}

func dbObj() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvkDatabase)
	return u
}

func TestSuperuserOwnedTemplateIsRefused(t *testing.T) {
	r := newRig(t, cluster("", true, true), superuserSecret())
	r.super = true
	mut := func(s *v1.PostgresClassSpec) { s.Template = "seed_shop" }
	name := Name("uid-a")
	_, _ = r.p.Provision(t.Context(), req("uid-a", mut))
	r.markRole(t, objName(name))
	_, _ = r.p.Provision(t.Context(), req("uid-a", mut))
	r.markDatabase(t, objName(name))
	_, err := r.p.Provision(t.Context(), req("uid-a", mut))
	var de *deps.Error
	if !errors.As(err, &de) || de.Reason != v1.ReasonDependencyFailed || !strings.Contains(err.Error(), "superuser") {
		t.Fatalf("err = %v, want DependencyFailed mentioning superuser", err)
	}
}

func TestProvisionTimesOut(t *testing.T) {
	r := newRig(t, cluster("", true, true), superuserSecret())
	rq := req("uid-1", nil)
	if b, err := r.p.Provision(t.Context(), rq); !isPending(err) {
		t.Fatalf("%+v %v", b, err)
	}
	// The fake API server does not stamp creation times.
	role := r.cr(t, "DatabaseRole", objName(Name("uid-1")))
	role.SetCreationTimestamp(metav1.NewTime(r.now))
	if err := r.c.Update(t.Context(), role); err != nil {
		t.Fatal(err)
	}
	r.now = r.now.Add(DefaultTimeout - time.Second)
	if _, err := r.p.Provision(t.Context(), rq); failed(err) {
		t.Fatalf("inside the timeout: %v", err)
	}
	r.now = r.now.Add(2 * time.Second)
	var de *deps.Error
	if _, err := r.p.Provision(t.Context(), rq); !errors.As(err, &de) || de.Reason != v1.ReasonDependencyFailed {
		t.Fatalf("past the timeout: err = %v, want DependencyFailed", err)
	}
}

func TestCapacityExceeded(t *testing.T) {
	existing := func(n, limit int64, cl string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"cluster": map[string]any{"name": cl}, "connectionLimit": limit}}}
		u.SetGroupVersionKind(gvkRole)
		u.SetNamespace("databases")
		u.SetName("sy-other" + string(rune('a'+n)))
		u.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "stackyard"})
		return u
	}
	// budget: max 100 - superuser reserve 3 - class reserve 20 = 77. 6 roles x 10 = 60 used, +10 fits; then 70 +10 does not.
	objs := []client.Object{cluster("", true, true), superuserSecret(), existing(99, 50, "another-cluster")}
	for i := range int64(6) {
		objs = append(objs, existing(i, 10, "shared-pg"))
	}
	r := newRig(t, objs...)
	if b, err := r.p.Provision(t.Context(), req("uid-new", nil)); !isPending(err) {
		t.Fatalf("seventh+1 role must be admitted: %+v %v", b, err)
	}
	var de *deps.Error
	_, err := r.p.Provision(t.Context(), req("uid-over", nil))
	if !errors.As(err, &de) || de.Reason != v1.ReasonCapacityExceeded {
		t.Fatalf("err = %v, want CapacityExceeded", err)
	}
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(cnpg.WithKind("DatabaseRoleList"))
	_ = r.c.List(t.Context(), &list)
	for _, i := range list.Items {
		if i.GetName() == objName(Name("uid-over")) {
			t.Error("a refused environment must not leave a DatabaseRole behind")
		}
	}
}

func TestConcurrentAdmissionNeverOvercommits(t *testing.T) {
	// 4 slots of 10 (max 63, reserves 3+20): ten environments race, exactly four win.
	r := newRig(t, cluster("63", true, true), superuserSecret())
	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted := 0
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := r.p.Provision(t.Context(), req("uid-"+string(rune('a'+i)), nil))
			if !failed(err) {
				mu.Lock()
				admitted++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if admitted != 4 {
		t.Errorf("admitted %d environments, want 4", admitted)
	}
}

func TestPreflight(t *testing.T) {
	crd := func(name string, established bool) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{}}
		u.SetAPIVersion("apiextensions.k8s.io/v1")
		u.SetKind("CustomResourceDefinition")
		u.SetName(name)
		st := "False"
		if established {
			st = "True"
		}
		_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{"type": "Established", "status": st}}, "status", "conditions")
		return u
	}
	allCRDs := func(established bool) []client.Object {
		var o []client.Object
		for _, n := range crds {
			o = append(o, crd(n, established))
		}
		return o
	}
	class := req("u", nil).Class
	tests := []struct {
		name   string
		objs   []client.Object
		reason string
	}{
		{"healthy", append(allCRDs(true), cluster("", true, true)), ""},
		{"no CRDs", []client.Object{cluster("", true, true)}, v1.ReasonOperatorMissing},
		{"CRDs not established", append(allCRDs(false), cluster("", true, true)), v1.ReasonOperatorMissing},
		{"cluster missing", allCRDs(true), v1.ReasonOperatorMissing},
		{"cluster not ready", append(allCRDs(true), cluster("", true, false)), v1.ReasonOperatorMissing},
		{"superuser access off", append(allCRDs(true), cluster("", false, true)), v1.ReasonDependencyFailed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := newRig(t, tc.objs...).p.Preflight(t.Context(), class)
			var de *deps.Error
			switch {
			case tc.reason == "" && err != nil:
				t.Fatal(err)
			case tc.reason != "" && (!errors.As(err, &de) || de.Reason != tc.reason):
				t.Fatalf("err = %v, want reason %s", err, tc.reason)
			}
			if tc.name == "superuser access off" && !strings.Contains(err.Error(), "enableSuperuserAccess") {
				t.Errorf("message must name the setting: %v", err)
			}
		})
	}
}

func TestDeprovisionWithoutCluster(t *testing.T) {
	r := newRig(t)
	if err := r.p.Deprovision(t.Context(), req("uid-1", nil)); err != nil {
		t.Fatalf("a missing Cluster means nothing to drop: %v", err)
	}
}

func TestDeprovisionLeavesForeignObjects(t *testing.T) {
	foreign := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{}}}
	foreign.SetGroupVersionKind(gvkDatabase)
	foreign.SetNamespace("databases")
	foreign.SetName(objName(Name("uid-1")))
	foreign.SetLabels(map[string]string{labelEnvUID: "someone-else"})
	r := newRig(t, cluster("", true, true), superuserSecret(), foreign)
	if err := r.p.Deprovision(t.Context(), req("uid-1", nil)); err != nil {
		t.Fatal(err)
	}
	r.cr(t, "Database", foreign.GetName()) // still there
}

func TestDeprovisionSQLFailureIsRetryable(t *testing.T) {
	r := newRig(t, cluster("", true, true), superuserSecret())
	r.p.Dial = func(context.Context, string, []byte, string) (conn, error) {
		return nil, errors.New("connection refused")
	}
	var de *deps.Error
	err := r.p.Deprovision(t.Context(), req("uid-1", nil))
	if !errors.As(err, &de) || de.Reason != v1.ReasonDependencyFailed || errors.Is(err, deps.ErrPending) {
		t.Fatalf("err = %v, want DependencyFailed", err)
	}
}
