package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/deps"
)

// server is a scripted PostgreSQL instance: just the state the direct provider
// reads, updated by the statements it executes.
type server struct {
	mu sync.Mutex

	// what the admin role is, and the server's version
	version                     int
	super, createRole, createDB bool
	maxConns, superReserved     int64
	reserved                    int64    // reserved_connections (PostgreSQL 16+), 0 below
	used                        int64    // connection limits of other stackyard roles
	connectable                 []string // other databases the env role can still CONNECT to (PUBLIC grants)

	roleExists  bool
	roleComment string
	roleLimit   int64
	dbExists    bool
	dbOwner     string
	dbComment   string

	// track keeps the role and database fields above per name (in named), for
	// tests with several dependencies on one instance: each statement and query
	// sees and updates the state of the role or database it names.
	track bool
	named map[string]*server

	execs     []string
	queries   []string
	qargs     [][]any
	failExec  func(sql string) error
	failQuery func(sql string) error

	dsns        []string
	cas         [][]byte
	serverNames []string
	secretSeen  func() bool // evaluated at the first dial
}

func newServer() *server {
	return &server{version: 170000, createRole: true, createDB: true, maxConns: 100, superReserved: 3}
}

var commentRE = regexp.MustCompile(`IS '([^']*)'`)

var quotedRE = regexp.MustCompile(`"([^"]+)"`)

// swap switches the role and database fields to name's state (when tracking),
// and returns what puts the current state back under that name.
func (s *server) swap(name string) func() {
	if !s.track {
		return func() {}
	}
	if s.named == nil {
		s.named = map[string]*server{}
	}
	n := s.named[name]
	if n == nil {
		n = &server{}
		s.named[name] = n
	}
	s.roleExists, s.roleComment, s.roleLimit, s.dbExists, s.dbOwner, s.dbComment = n.roleExists, n.roleComment, n.roleLimit, n.dbExists, n.dbOwner, n.dbComment
	return func() {
		n.roleExists, n.roleComment, n.roleLimit, n.dbExists, n.dbOwner, n.dbComment = s.roleExists, s.roleComment, s.roleLimit, s.dbExists, s.dbOwner, s.dbComment
	}
}

func (s *server) dial(_ context.Context, dsn string, ca []byte, serverName string) (conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.dsns) == 0 && s.secretSeen != nil && !s.secretSeen() {
		return nil, errors.New("dialled before the password Secret existed")
	}
	s.dsns, s.cas, s.serverNames = append(s.dsns, dsn), append(s.cas, ca), append(s.serverNames, serverName)
	return (*sconn)(s), nil
}

type sconn server

func (c *sconn) Close(context.Context) error { return nil }

func (c *sconn) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	s := (*server)(c)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failExec != nil {
		if err := s.failExec(sql); err != nil {
			return pgconn.CommandTag{}, err
		}
	}
	s.execs = append(s.execs, sql)
	if m := quotedRE.FindStringSubmatch(sql); m != nil {
		defer s.swap(m[1])()
	}
	comment := ""
	if m := commentRE.FindStringSubmatch(sql); m != nil {
		comment = m[1]
	}
	switch {
	case strings.HasPrefix(sql, "CREATE ROLE"):
		s.roleExists, s.roleComment = true, comment
		if m := regexp.MustCompile(`CONNECTION LIMIT (\d+)`).FindStringSubmatch(sql); m != nil {
			_, _ = fmt.Sscan(m[1], &s.roleLimit) // m[1] is \d+
		}
	case strings.HasPrefix(sql, "ALTER ROLE") && strings.Contains(sql, "CONNECTION LIMIT"):
		if m := regexp.MustCompile(`CONNECTION LIMIT (\d+)`).FindStringSubmatch(sql); m != nil {
			_, _ = fmt.Sscan(m[1], &s.roleLimit) // m[1] is \d+
		}
	case strings.HasPrefix(sql, "CREATE DATABASE"):
		s.dbExists, s.dbOwner = true, strings.Split(sql, `"`)[3]
	case strings.HasPrefix(sql, "COMMENT ON DATABASE"):
		s.dbComment = comment
	case strings.HasPrefix(sql, "DROP DATABASE"):
		s.dbExists = false
	case strings.HasPrefix(sql, "DROP ROLE"):
		s.roleExists = false
	}
	return pgconn.CommandTag{}, nil
}

func assign(dest []any, vals ...any) error {
	for i, v := range vals {
		switch d := dest[i].(type) {
		case *string:
			*d = v.(string)
		case *bool:
			*d = v.(bool)
		case *int:
			*d = int(v.(int64))
		case *int64:
			*d = v.(int64)
		case *[]string:
			*d = v.([]string)
		case *int32:
			*d = int32(v.(int64))
		default:
			return fmt.Errorf("unsupported scan target %T", d)
		}
	}
	return nil
}

func (c *sconn) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	s := (*server)(c)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries, s.qargs = append(s.queries, sql), append(s.qargs, args)
	if len(args) > 0 {
		if name, ok := args[0].(string); ok {
			s.swap(name) // read-only: the state is only read, so nothing is stored back
		}
	}
	return row(func(dest ...any) error {
		if s.failQuery != nil {
			if err := s.failQuery(sql); err != nil {
				return err
			}
		}
		switch {
		case strings.Contains(sql, "server_version_num"):
			return assign(dest, "postgres", s.super, s.createRole, s.createDB, int64(s.version))
		case strings.Contains(sql, "max_connections"):
			return assign(dest, s.maxConns, s.superReserved, s.reserved, s.used)
		case strings.Contains(sql, "rolconnlimit") && strings.Contains(sql, "shobj_description"):
			if !s.roleExists {
				return pgx.ErrNoRows
			}
			return assign(dest, s.roleComment, s.roleLimit)
		case strings.Contains(sql, "shobj_description(d.oid"):
			if !s.dbExists {
				return pgx.ErrNoRows
			}
			return assign(dest, s.dbOwner, s.dbComment)
		case strings.Contains(sql, "has_database_privilege"):
			return assign(dest, s.connectable)
		case strings.Contains(sql, "rolsuper"): // owner of the template database
			return assign(dest, "seed_owner", false)
		case strings.Contains(sql, "FROM pg_roles") && !s.roleExists:
			return pgx.ErrNoRows
		default:
			return assign(dest, int64(1))
		}
	})
}

const (
	adminNS     = "cloud"
	adminSecret = "sql-admin"
)

func adminData(mut func(map[string][]byte)) *corev1.Secret {
	d := map[string][]byte{
		"host": []byte("10.1.2.3"), "port": []byte("5433"), "username": []byte("postgres"), "password": []byte("adminpw"),
		"ca.crt": []byte("-----BEGIN CERTIFICATE-----\nfake\n-----END CERTIFICATE-----\n"),
	}
	if mut != nil {
		mut(d)
	}
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecret, Namespace: adminNS}, Data: d}
}

type drig struct {
	p *Provider
	c client.Client
	s *server
}

func newDirect(t *testing.T, mut func(map[string][]byte)) *drig {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	r := &drig{s: newServer()}
	r.c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(adminData(mut)).Build()
	r.p = &Provider{Client: r.c, Reader: r.c, Dial: r.s.dial}
	return r
}

func dreq(uid string, mut func(*v1.PostgresClassSpec)) deps.Request {
	s := spec()
	s.ClusterName, s.ClusterNamespace = "", ""
	s.Connection = &v1.PostgresConnection{SecretName: adminSecret, SecretNamespace: adminNS}
	s.Egress = []v1.ExternalEgress{{CIDR: "10.1.2.0/24", Ports: []int32{5433}}}
	if mut != nil {
		mut(s)
	}
	return deps.Request{
		Env:         env(uid),
		Dep:         v1.RevisionDependency{Name: "postgres", ClassName: "cloudsql", BindingSecretName: "postgres-binding"},
		Class:       v1.DependencyClass{Spec: v1.DependencyClassSpec{Type: v1.DependencyTypePostgres, Postgres: s}},
		LegacyNames: true, // most tests name things with Name(uid)
	}
}

func (r *drig) password(t *testing.T, uid string) (string, bool) {
	t.Helper()
	var sec corev1.Secret
	err := r.c.Get(t.Context(), types.NamespacedName{Namespace: adminNS, Name: PasswordSecretName(Name(types.UID(uid)))}, &sec)
	if apierrors.IsNotFound(err) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(sec.Data["password"]), true
}

func (r *drig) provision(t *testing.T, uid string, mut func(*v1.PostgresClassSpec)) (map[string][]byte, error) {
	t.Helper()
	return r.p.Provision(t.Context(), dreq(uid, mut))
}

// ran reports the executed statements that start with prefix, in order.
func (s *server) ran(prefix string) []string {
	var out []string
	for _, e := range s.execs {
		if strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return out
}

// order checks that the statements with the given prefixes ran in that order.
func (s *server) order(t *testing.T, prefixes ...string) {
	t.Helper()
	i := 0
	for _, e := range s.execs {
		if i < len(prefixes) && strings.HasPrefix(e, prefixes[i]) {
			i++
		}
	}
	if i != len(prefixes) {
		t.Errorf("statements %q not found in that order in:\n%s", prefixes, strings.Join(s.execs, "\n"))
	}
}

func reason(err error) string {
	var de *deps.Error
	if errors.As(err, &de) {
		return de.Reason
	}
	return ""
}

func TestDirectProvisionOrderAndBinding(t *testing.T) {
	r := newDirect(t, nil)
	r.s.secretSeen = func() bool { _, ok := r.password(t, "uid-1"); return ok }
	b, err := r.provision(t, "uid-1", func(s *v1.PostgresClassSpec) { s.Template = "seed" })
	if err != nil {
		t.Fatal(err)
	}
	name := Name("uid-1")
	r.s.order(t, "CREATE ROLE", "GRANT", "CREATE DATABASE", "REVOKE ALL ON DATABASE", "ALTER ROLE", "REVOKE ALL ON SCHEMA", "DO $stackyard$", "COMMENT ON DATABASE")
	create := r.s.ran("CREATE ROLE")[0]
	for _, want := range []string{`CREATE ROLE "` + name + `" LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS CONNECTION LIMIT 10 PASSWORD '`,
		`COMMENT ON ROLE "` + name + `" IS 'stackyard:uid-1'`} {
		if !strings.Contains(create, want) {
			t.Errorf("role statement lacks %q:\n%s", want, create)
		}
	}
	if !strings.Contains(create, ";") {
		t.Error("CREATE ROLE and COMMENT must be one multi-statement (atomic) query")
	}
	if got := r.s.ran(`GRANT "`); len(got) != 1 || got[0] != `GRANT "`+name+`" TO "postgres" WITH INHERIT TRUE, SET TRUE` {
		t.Errorf("PG17 grant = %q", got)
	}
	if got := r.s.ran("CREATE DATABASE"); len(got) != 1 || got[0] != `CREATE DATABASE "`+name+`" OWNER "`+name+`" TEMPLATE "seed"` {
		t.Errorf("create database = %q", got)
	}
	if !strings.HasPrefix(r.s.dbComment, "stackyard:cfg:") {
		t.Errorf("configured marker = %q", r.s.dbComment)
	}

	pw, _ := r.password(t, "uid-1")
	for _, e := range r.s.execs {
		if strings.Contains(e, pw) {
			t.Errorf("a statement carries the plaintext password: %s", e)
		}
	}
	if !regexp.MustCompile(`PASSWORD 'SCRAM-SHA-256\$4096:[A-Za-z0-9+/=]+\$[A-Za-z0-9+/=]+:[A-Za-z0-9+/=]+'`).MatchString(create) {
		t.Errorf("the role is not created with a SCRAM verifier: %s", create)
	}
	want := map[string]string{
		"host": "10.1.2.3", "port": "5433", "dbname": name, "username": name, "password": pw,
		"uri":    "postgres://" + name + ":" + pw + "@10.1.2.3:5433/" + name + "?sslmode=verify-full",
		"ca.crt": string(adminData(nil).Data["ca.crt"]),
	}
	for k, v := range want {
		if string(b[k]) != v {
			t.Errorf("binding %s = %q, want %q", k, b[k], v)
		}
	}
	if len(b) != len(want) {
		t.Errorf("binding keys = %v", slices.Sorted(maps.Keys(b)))
	}
	for _, dsn := range r.s.dsns {
		if !strings.Contains(dsn, "10.1.2.3:5433") || !strings.Contains(dsn, "sslmode=verify-full") || !strings.Contains(dsn, "adminpw") {
			t.Errorf("admin dsn = %s", dsn)
		}
	}
}

func TestDirectGrantDependsOnVersionAndPrivilege(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
		super   bool
		want    []string
	}{
		{"PG15", 150000, false, []string{`GRANT "SY" TO "postgres"`}},
		{"PG16", 160000, false, []string{`GRANT "SY" TO "postgres" WITH INHERIT TRUE, SET TRUE`}},
		{"PG17", 170005, false, []string{`GRANT "SY" TO "postgres" WITH INHERIT TRUE, SET TRUE`}},
		{"superuser", 170000, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDirect(t, nil)
			r.s.version, r.s.super = tc.version, tc.super
			if _, err := r.provision(t, "uid-1", nil); err != nil {
				t.Fatal(err)
			}
			var want []string
			for _, w := range tc.want {
				want = append(want, strings.ReplaceAll(w, "SY", Name("uid-1")))
			}
			if got := r.s.ran(`GRANT "`); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("GRANT = %q, want %q", got, want)
			}
		})
	}
}

func TestDirectReprovisionAltersRoleAndSkipsConfiguredWork(t *testing.T) {
	r := newDirect(t, nil)
	if _, err := r.provision(t, "uid-1", nil); err != nil {
		t.Fatal(err)
	}
	r.s.execs = nil
	if _, err := r.provision(t, "uid-1", func(s *v1.PostgresClassSpec) { s.ConnectionLimit = 5 }); err != nil {
		t.Fatal(err)
	}
	alter := r.s.ran("ALTER ROLE")
	if len(alter) != 1 || !strings.Contains(alter[0], "CONNECTION LIMIT 5") {
		t.Errorf("ALTER ROLE = %q, want one carrying the new connection limit", alter)
	}
	if got := append(r.s.ran("CREATE ROLE"), r.s.ran("CREATE DATABASE")...); len(got) != 0 {
		t.Errorf("re-provision created again: %q", got)
	}
	if len(r.s.ran(`GRANT "`)) != 1 {
		t.Errorf("the grant must be re-asserted: %q", r.s.ran(`GRANT "`))
	}

	// Unchanged class: the hardening marker matches, so no hardening SQL.
	r.s.execs = nil
	if _, err := r.provision(t, "uid-1", func(s *v1.PostgresClassSpec) { s.ConnectionLimit = 5 }); err != nil {
		t.Fatal(err)
	}
	for _, e := range r.s.execs {
		if strings.HasPrefix(e, "REVOKE") || strings.HasPrefix(e, "COMMENT ON DATABASE") {
			t.Errorf("configured database hardened again: %s", e)
		}
	}
}

// A steady-state reconcile must not write pg_authid (and the instance's audit
// log) again: the password is set when the role is created, when its Secret
// was just (re)created, or never.
func TestDirectPasswordIsSetOnlyWhenNeeded(t *testing.T) {
	r := newDirect(t, nil)
	if _, err := r.provision(t, "uid-1", nil); err != nil {
		t.Fatal(err)
	}
	if got := r.s.ran("CREATE ROLE"); len(got) != 1 || !strings.Contains(got[0], "PASSWORD") {
		t.Fatalf("CREATE ROLE = %q, want one with the password", got)
	}
	r.s.execs = nil
	if _, err := r.provision(t, "uid-1", nil); err != nil {
		t.Fatal(err)
	}
	if got := r.s.ran("ALTER ROLE"); len(got) != 0 {
		t.Errorf("steady state altered the role: %q", got)
	}

	// Rotation: the Secret is gone, a new one is generated and applied.
	old, _ := r.password(t, "uid-1")
	if err := r.c.Delete(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: adminNS, Name: PasswordSecretName(Name("uid-1"))}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.provision(t, "uid-1", nil); err != nil {
		t.Fatal(err)
	}
	if got := r.s.ran("ALTER ROLE"); len(got) != 1 || !strings.Contains(got[0], "PASSWORD '") {
		t.Errorf("rotation: ALTER ROLE = %q, want one with the new password", got)
	}
	if pw, _ := r.password(t, "uid-1"); pw == old {
		t.Error("password Secret was not regenerated")
	}

}

func TestDirectRefusesPostgres14AndOlder(t *testing.T) {
	for _, tc := range []struct {
		version int
		ok      bool
	}{{140013, false}, {149999, false}, {150000, true}, {170000, true}} {
		r := newDirect(t, nil)
		r.s.version = tc.version
		_, err := r.provision(t, "uid-1", nil)
		if tc.ok != (err == nil) || (err != nil && (reason(err) != v1.ReasonDependencyFailed || !strings.Contains(err.Error(), "15"))) {
			t.Errorf("version %d: err = %v, want ok=%t (DependencyFailed naming PostgreSQL 15 otherwise)", tc.version, err, tc.ok)
		}
		if !tc.ok && len(r.s.execs) != 0 {
			t.Errorf("version %d: refused instance must not be touched: %q", tc.version, r.s.execs)
		}
	}
}

func TestDirectAdmissionSubtractsReservedConnections(t *testing.T) {
	// budget = 100 - (3 + 10 default reserve + 5 reserved_connections) = 82
	for _, tc := range []struct {
		used int64
		ok   bool
	}{{72, true}, {73, false}} {
		r := newDirect(t, nil)
		r.s.reserved, r.s.used = 5, tc.used
		_, err := r.provision(t, "uid-1", func(s *v1.PostgresClassSpec) { s.ReserveConnections = nil })
		if tc.ok != (err == nil) {
			t.Errorf("used %d: err = %v, want ok=%t", tc.used, err, tc.ok)
		}
	}
}

// Every admin connection, in both modes, pins search_path: an environment's
// role owns its database and can ALTER DATABASE ... SET search_path.
func TestAdminConnectionsPinSearchPath(t *testing.T) {
	const want = "search_path=pg_catalog%2Cpg_temp"
	r := newDirect(t, nil)
	if _, err := r.provision(t, "uid-1", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.provision(t, "uid-1", func(s *v1.PostgresClassSpec) { s.StatementTimeout.Duration = time.Minute }); err != nil {
		t.Fatal(err)
	}
	if len(r.s.dsns) < 3 { // maintenance database and the environment's database
		t.Fatalf("only %d connections", len(r.s.dsns))
	}
	for _, dsn := range r.s.dsns {
		if !strings.Contains(dsn, want) {
			t.Errorf("direct dsn lacks %q: %s", want, dsn)
		}
	}

	c := newRig(t, cluster("", true, true), superuserSecret())
	c.provisioned(t, "uid-1", nil)
	if _, err := c.p.Provision(t.Context(), req("uid-1", func(s *v1.PostgresClassSpec) { s.StatementTimeout.Duration = time.Minute })); err != nil {
		t.Fatal(err)
	}
	if len(c.dsns) == 0 {
		t.Fatal("no CNPG connection made")
	}
	for _, dsn := range c.dsns {
		if !strings.Contains(dsn, want) {
			t.Errorf("CNPG dsn lacks %q: %s", want, dsn)
		}
	}
}

func TestDirectDeprovisionForgetsTheNotice(t *testing.T) {
	r := newDirect(t, nil)
	r.s.connectable = []string{"postgres"}
	rq := dreq("uid-1", nil)
	if _, err := r.p.Provision(t.Context(), rq); err != nil {
		t.Fatal(err)
	}
	if err := r.p.Deprovision(t.Context(), rq); err != nil {
		t.Fatal(err)
	}
	if n := r.p.Notice(rq); n != "" {
		t.Errorf("notice %q outlived the environment", n)
	}
}

func TestDirectRefusesForeignRoleAndDatabase(t *testing.T) {
	name := Name("uid-1")
	for _, tc := range []struct {
		name  string
		setup func(*server)
	}{
		{"role with another environment's comment", func(s *server) { s.roleExists, s.roleComment = true, "stackyard:other" }},
		{"role with no comment", func(s *server) { s.roleExists, s.roleComment = true, "" }},
		{"role owned by someone else's tool", func(s *server) { s.roleExists, s.roleComment = true, "managed by terraform" }},
		{"database owned by another role", func(s *server) {
			s.roleExists, s.roleComment, s.dbExists, s.dbOwner = true, "stackyard:uid-1", true, "someone"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDirect(t, nil)
			tc.setup(r.s)
			_, err := r.provision(t, "uid-1", nil)
			if reason(err) != v1.ReasonDependencyFailed || !strings.Contains(err.Error(), name) {
				t.Fatalf("err = %v, want DependencyFailed naming %s", err, name)
			}
			if len(r.s.execs) != 0 {
				t.Errorf("a refused provision changed things: %q", r.s.execs)
			}
		})
	}
}

func TestDirectAdminSecretValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(map[string][]byte)
		want string
	}{
		{"sslmode require", func(d map[string][]byte) { d["sslmode"] = []byte("require") }, "sslmode"},
		{"sslmode disable", func(d map[string][]byte) { d["sslmode"] = []byte("disable") }, "sslmode"},
		{"no host", func(d map[string][]byte) { delete(d, "host") }, "host"},
		{"no username", func(d map[string][]byte) { delete(d, "username") }, "username"},
		{"no password", func(d map[string][]byte) { delete(d, "password") }, "password"},
		{"no ca", func(d map[string][]byte) { delete(d, "ca.crt") }, "ca.crt"},
		{"bad port", func(d map[string][]byte) { d["port"] = []byte("http") }, "port"},
		{"port out of range", func(d map[string][]byte) { d["port"] = []byte("70000") }, "port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDirect(t, tc.mut)
			rq := dreq("uid-1", nil)
			if err := r.p.Preflight(t.Context(), rq.Class); reason(err) != v1.ReasonDependencyFailed || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Preflight = %v, want DependencyFailed about %s", err, tc.want)
			}
			_, err := r.p.Provision(t.Context(), rq)
			if reason(err) != v1.ReasonDependencyFailed || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Provision = %v, want DependencyFailed about %s", err, tc.want)
			}
			if len(r.s.dsns) != 0 {
				t.Error("a bad admin Secret must not be dialled")
			}
		})
	}
}

func TestDirectAdminSecretDefaultsAndModes(t *testing.T) {
	r := newDirect(t, func(d map[string][]byte) {
		delete(d, "port")
		d["sslmode"] = []byte("verify-ca\n")
		d["tlsServerName"] = []byte("db.internal")
		d["database"] = []byte("app")
	})
	b, err := r.provision(t, "uid-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(b["port"]) != "5432" || !strings.Contains(string(b["uri"]), ":5432/") || !strings.HasSuffix(string(b["uri"]), "sslmode=verify-ca") {
		t.Errorf("binding port/uri = %s %s", b["port"], b["uri"])
	}
	for i, dsn := range r.s.dsns {
		if !strings.Contains(dsn, "sslmode=verify-ca") {
			t.Errorf("dsn = %s", dsn)
		}
		if r.s.serverNames[i] != "db.internal" {
			t.Errorf("serverName = %q, want db.internal", r.s.serverNames[i])
		}
	}
	// The maintenance connection goes to the admin Secret's database; the binding's host is not the TLS name.
	if !strings.Contains(r.s.dsns[0], "/app?") || string(b["host"]) != "10.1.2.3" {
		t.Errorf("first dsn %s, host %s", r.s.dsns[0], b["host"])
	}
}

func TestDirectRefusesUnprivilegedAdmin(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		createRole, createDB bool
	}{
		{"neither", false, false}, {"createrole only", true, false}, {"createdb only", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDirect(t, nil)
			r.s.createRole, r.s.createDB = tc.createRole, tc.createDB
			_, err := r.provision(t, "uid-1", nil)
			if reason(err) != v1.ReasonDependencyFailed || !strings.Contains(err.Error(), "CREATEROLE") || !strings.Contains(err.Error(), "postgres") {
				t.Fatalf("err = %v, want DependencyFailed naming the admin role and CREATEROLE/CREATEDB", err)
			}
			if len(r.s.execs) != 0 {
				t.Errorf("statements ran: %q", r.s.execs)
			}
		})
	}
	r := newDirect(t, nil)
	r.s.super, r.s.createRole, r.s.createDB = true, false, false
	if _, err := r.provision(t, "uid-1", nil); err != nil {
		t.Errorf("a superuser admin must be accepted: %v", err)
	}
}

func TestDirectAdmission(t *testing.T) {
	// budget = max_connections 100 - (superuser_reserved 3 + reserveConnections 20) = 77
	for _, tc := range []struct {
		used int64
		ok   bool
	}{{67, true}, {68, false}, {0, true}} {
		r := newDirect(t, nil)
		r.s.used = tc.used
		_, err := r.provision(t, "uid-1", nil)
		if tc.ok != (err == nil) || (err != nil && reason(err) != v1.ReasonCapacityExceeded) {
			t.Errorf("used %d: err = %v, want ok=%t (CapacityExceeded otherwise)", tc.used, err, tc.ok)
		}
		if !tc.ok && (len(r.s.execs) != 0 || r.s.roleExists) {
			t.Errorf("used %d: refused admission must not create the role: %q", tc.used, r.s.execs)
		}
	}

	// Only stackyard's roles count, and never the role itself.
	r := newDirect(t, nil)
	if _, err := r.provision(t, "uid-1", nil); err != nil {
		t.Fatal(err)
	}
	var q string
	for i, s := range r.s.queries {
		if strings.Contains(s, "max_connections") {
			q = s
			if r.s.qargs[i][0] != Name("uid-1") {
				t.Errorf("admission excludes %v, want the role itself", r.s.qargs[i])
			}
		}
	}
	for _, want := range []string{"superuser_reserved_connections", "sum(", "rolconnlimit", "'stackyard:%'"} {
		if !strings.Contains(q, want) {
			t.Errorf("admission query lacks %q:\n%s", want, q)
		}
	}

	// A healing re-provision of a role whose limit is unchanged is not re-admitted.
	r.s.used = 1000
	if _, err := r.provision(t, "uid-1", nil); err != nil {
		t.Errorf("unchanged role re-admitted against a full budget: %v", err)
	}
	if _, err := r.provision(t, "uid-1", func(s *v1.PostgresClassSpec) { s.ConnectionLimit = 11 }); reason(err) != v1.ReasonCapacityExceeded {
		t.Errorf("raising the limit past the budget: err = %v, want CapacityExceeded", err)
	}
}

func TestDirectErrorsNeverContainThePassword(t *testing.T) {
	r := newDirect(t, nil)
	var pw string
	var ok bool
	r.s.failExec = func(sql string) error {
		if strings.HasPrefix(sql, "CREATE ROLE") {
			pw, ok = r.password(t, "uid-1")              // the Secret is removed again after the failure
			return errors.New("syntax error in: " + sql) // the worst case: the driver echoes the statement
		}
		return nil
	}
	_, err := r.provision(t, "uid-1", nil)
	if err == nil || !ok || pw == "" {
		t.Fatalf("err = %v, password present = %t", err, ok)
	}
	if strings.Contains(err.Error(), pw) || strings.Contains(err.Error(), "adminpw") {
		t.Errorf("error leaks a password: %v", err)
	}
	if reason(err) != v1.ReasonDependencyFailed {
		t.Errorf("reason = %s", reason(err))
	}
}

func TestDirectTemplateBusyIsPending(t *testing.T) {
	r := newDirect(t, nil)
	r.s.failExec = func(sql string) error {
		if strings.HasPrefix(sql, "CREATE DATABASE") {
			return &pgconn.PgError{Code: "55006", Message: "source database \"seed\" is being accessed by other users"}
		}
		return nil
	}
	_, err := r.provision(t, "uid-1", func(s *v1.PostgresClassSpec) { s.Template = "seed" })
	if !isPending(err) || !strings.Contains(firstMsg(err), "seed") {
		t.Fatalf("err = %v, want pending naming the template", err)
	}
}

func TestDirectNoticeWhenPublicCanStillConnect(t *testing.T) {
	r := newDirect(t, nil)
	r.s.connectable = []string{"postgres", "template1", "other_app"}
	if _, err := r.provision(t, "uid-1", nil); err != nil {
		t.Fatal(err)
	}
	if n := r.p.Notice(dreq("uid-1", nil)); !strings.Contains(n, "PUBLIC") || !strings.Contains(n, "instance owner") || !strings.Contains(n, "other_app") || !strings.Contains(n, "postgres") {
		t.Errorf("notice = %q", n)
	}
	// Fixed later: the notice goes away.
	r.s.connectable = nil
	if _, err := r.provision(t, "uid-1", nil); err != nil {
		t.Fatal(err)
	}
	if n := r.p.Notice(dreq("uid-1", nil)); n != "" {
		t.Errorf("notice = %q, want none", n)
	}
	var _ deps.Noter = r.p
}

func provisionedDirect(t *testing.T) (*drig, deps.Request) {
	t.Helper()
	r := newDirect(t, nil)
	rq := dreq("uid-1", nil)
	if _, err := r.p.Provision(t.Context(), rq); err != nil {
		t.Fatal(err)
	}
	r.s.execs = nil
	return r, rq
}

func TestDirectDeprovisionOrder(t *testing.T) {
	r, rq := provisionedDirect(t)
	if err := r.p.Deprovision(t.Context(), rq); err != nil {
		t.Fatal(err)
	}
	r.s.order(t, "GRANT", "ALTER DATABASE", "REVOKE CONNECT", "SELECT pg_catalog.pg_terminate_backend", "DROP DATABASE", "DROP OWNED", "DROP ROLE")
	if got := r.s.ran("DROP OWNED"); len(got) != 1 {
		t.Errorf("DROP OWNED ran %d times, want once (the admin database only): %q", len(got), got)
	}
	if !strings.HasSuffix(r.s.ran("DROP DATABASE")[0], "WITH (FORCE)") {
		t.Error("the drop must be forced")
	}
	for _, dsn := range r.s.dsns {
		if strings.Contains(dsn, "/template1?") {
			t.Errorf("template1 must not be connected to: %s", dsn)
		}
	}
	if _, ok := r.password(t, "uid-1"); ok {
		t.Error("password Secret not deleted")
	}
	if r.s.roleExists || r.s.dbExists {
		t.Errorf("role %t database %t still exist", r.s.roleExists, r.s.dbExists)
	}
	// Idempotent: a second teardown has nothing left to do.
	r.s.execs = nil
	if err := r.p.Deprovision(t.Context(), rq); err != nil || len(r.s.execs) != 0 {
		t.Errorf("second Deprovision = %v, statements %q", err, r.s.execs)
	}
}

func TestDirectDeprovisionNeverTouchesForeignObjects(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setup     func(*server)
		forbidden []string
		wantErr   bool // a database of this name is left behind: teardown fails and keeps the password Secret
	}{
		{"role of another environment", func(s *server) { s.roleComment = "stackyard:other" }, []string{"DROP", "ALTER DATABASE", "REVOKE", "SELECT pg_terminate", "GRANT"}, true},
		{"role without comment", func(s *server) { s.roleComment = "" }, []string{"DROP", "ALTER DATABASE", "REVOKE", "SELECT pg_terminate", "GRANT"}, true},
		{"role gone, database left", func(s *server) { s.roleExists = false }, []string{"DROP", "ALTER DATABASE", "REVOKE", "SELECT pg_terminate", "GRANT"}, true},
		{"role of another environment, no database", func(s *server) { s.roleComment, s.dbExists = "stackyard:other", false }, []string{"DROP", "ALTER DATABASE", "REVOKE", "SELECT pg_terminate", "GRANT"}, false},
		{"database owned by someone else", func(s *server) { s.dbOwner = "someone" }, []string{"DROP DATABASE", "ALTER DATABASE", "REVOKE", "SELECT pg_terminate"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rq := provisionedDirect(t)
			tc.setup(r.s)
			wasRole, wasDB := r.s.roleExists, r.s.dbExists
			err := r.p.Deprovision(t.Context(), rq)
			for _, e := range r.s.execs {
				for _, f := range tc.forbidden {
					if strings.HasPrefix(e, f) {
						t.Errorf("statement against a foreign object: %s", e)
					}
				}
			}
			_, secret := r.password(t, "uid-1")
			if tc.wantErr {
				if reason(err) != v1.ReasonDependencyFailed || !strings.Contains(err.Error(), Name("uid-1")) || !strings.Contains(err.Error(), "orphan") {
					t.Errorf("err = %v, want DependencyFailed naming the database and the orphan-on-delete way out", err)
				}
				if !secret {
					t.Error("the password Secret must stay while the database is left behind")
				}
				if r.s.roleExists != wasRole || r.s.dbExists != wasDB {
					t.Error("teardown changed objects it does not own")
				}
				return
			}
			if err != nil {
				t.Errorf("err = %v", err)
			}
			if secret {
				t.Error("nothing left behind: the password Secret is ours and must go")
			}
		})
	}
}

func TestDirectDeprovisionFailsWithoutAdminSecret(t *testing.T) {
	r, rq := provisionedDirect(t)
	if err := r.c.Delete(t.Context(), adminData(nil)); err != nil {
		t.Fatal(err)
	}
	if err := r.p.Deprovision(t.Context(), rq); reason(err) != v1.ReasonDependencyFailed {
		t.Errorf("err = %v, want DependencyFailed (the database cannot be dropped without the admin Secret)", err)
	}
	if _, ok := r.password(t, "uid-1"); !ok {
		t.Error("the password Secret must stay until the role is gone")
	}
}

func TestDirectDeprovisionSQLFailureIsRetryable(t *testing.T) {
	r, rq := provisionedDirect(t)
	r.s.failExec = func(sql string) error {
		if strings.HasPrefix(sql, "DROP DATABASE") {
			return errors.New("boom")
		}
		return nil
	}
	err := r.p.Deprovision(t.Context(), rq)
	if reason(err) != v1.ReasonDependencyFailed || errors.Is(err, deps.ErrPending) {
		t.Fatalf("err = %v", err)
	}
	if _, ok := r.password(t, "uid-1"); !ok {
		t.Error("password Secret deleted before the role was dropped")
	}
	r.s.failExec = nil
	if err := r.p.Deprovision(t.Context(), rq); err != nil || r.s.roleExists {
		t.Errorf("retry = %v, role exists %t", err, r.s.roleExists)
	}
}

func TestDirectExisting(t *testing.T) {
	r, rq := provisionedDirect(t)
	got, err := r.p.Existing(t.Context(), rq)
	if err != nil {
		t.Fatal(err)
	}
	name := Name("uid-1")
	for _, want := range []string{"Role " + name, "Database " + name, "Secret " + adminNS + "/" + PasswordSecretName(name)} {
		if !strings.Contains(strings.Join(got, "\n"), want) {
			t.Errorf("Existing = %q, missing %q", got, want)
		}
	}
	r.s.roleComment = "stackyard:other"
	r.s.dbOwner = "someone"
	got, _ = r.p.Existing(t.Context(), rq)
	if len(got) != 1 || !strings.HasPrefix(got[0], "Secret") {
		t.Errorf("Existing lists foreign objects: %q", got)
	}
}

func TestDirectEgressAndPreflight(t *testing.T) {
	r := newDirect(t, nil)
	rq := dreq("uid-1", nil)
	rules := r.p.Egress(rq.Class)
	if len(rules) != 1 || rules[0].To[0].IPBlock.CIDR != "10.1.2.0/24" || rules[0].Ports[0].Port.IntValue() != 5433 {
		t.Errorf("Egress = %+v", rules)
	}
	if err := r.p.Preflight(t.Context(), rq.Class); err != nil {
		t.Errorf("Preflight = %v", err)
	}
	if err := r.c.Delete(t.Context(), adminData(nil)); err != nil {
		t.Fatal(err)
	}
	if err := r.p.Preflight(t.Context(), rq.Class); reason(err) != v1.ReasonDependencyFailed {
		t.Errorf("Preflight without the Secret = %v", err)
	}
}

// applied reports whether the password Secret carries the password-applied mark.
func (r *drig) applied(t *testing.T, uid string) bool {
	t.Helper()
	var sec corev1.Secret
	if err := r.c.Get(t.Context(), types.NamespacedName{Namespace: adminNS, Name: PasswordSecretName(Name(types.UID(uid)))}, &sec); err != nil {
		t.Fatal(err)
	}
	return sec.Annotations[annPasswordApplied] == "true"
}

func failOn(prefix string) func(string) error {
	return func(sql string) error {
		if strings.HasPrefix(sql, prefix) {
			return errors.New("boom")
		}
		return nil
	}
}

func (r *drig) dropPassword(t *testing.T, uid string) {
	t.Helper()
	if err := r.c.Delete(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: adminNS, Name: PasswordSecretName(Name(types.UID(uid)))}}); err != nil {
		t.Fatal(err)
	}
}

// The password Secret is marked only once the role has the password, and the
// password is set whenever the mark is missing: a crash between creating the
// Secret and setting the password, or a failed provision, never leaves a
// binding whose password the role does not have.
func TestDirectPasswordAppliedMark(t *testing.T) {
	t.Run("marked after the role got it, then never set again", func(t *testing.T) {
		r := newDirect(t, nil)
		if _, err := r.provision(t, "uid-1", nil); err != nil {
			t.Fatal(err)
		}
		if !r.applied(t, "uid-1") {
			t.Fatal("password Secret not marked as applied")
		}
		r.s.execs = nil
		if _, err := r.provision(t, "uid-1", nil); err != nil || len(r.s.ran("ALTER ROLE")) != 0 {
			t.Errorf("steady state: err %v, ALTER ROLE %q", err, r.s.ran("ALTER ROLE"))
		}
	})
	t.Run("crash after the Secret was created: next provision sets the password", func(t *testing.T) {
		r := newDirect(t, nil)
		if _, err := r.provision(t, "uid-1", nil); err != nil {
			t.Fatal(err)
		}
		var sec corev1.Secret
		key := types.NamespacedName{Namespace: adminNS, Name: PasswordSecretName(Name("uid-1"))}
		if err := r.c.Get(t.Context(), key, &sec); err != nil {
			t.Fatal(err)
		}
		sec.Annotations = nil // the Secret exists, the role never got its password
		if err := r.c.Update(t.Context(), &sec); err != nil {
			t.Fatal(err)
		}
		r.s.execs = nil
		b, err := r.provision(t, "uid-1", nil)
		if err != nil {
			t.Fatal(err)
		}
		alter := r.s.ran("ALTER ROLE")
		if len(alter) != 1 || !strings.Contains(alter[0], "PASSWORD '") {
			t.Fatalf("ALTER ROLE = %q, want one setting the password", alter)
		}
		if !verifierMatches(t, verifierIn(t, alter[0]), string(sec.Data["password"])) || !bytes.Equal(b["password"], sec.Data["password"]) {
			t.Error("the role's password is not the one in the Secret and the binding")
		}
		if !r.applied(t, "uid-1") {
			t.Error("not marked after setting the password")
		}
	})
	t.Run("failure after the password was set: same password, no second ALTER", func(t *testing.T) {
		for _, tc := range []struct {
			name, failing string
			rotate        bool // the role exists already, so the password goes through ALTER ROLE
		}{
			{"create role, then CREATE DATABASE fails", "CREATE DATABASE", false},
			{"create role, then the grant fails", `GRANT "`, false},
			{"alter role, then the grant fails", `GRANT "`, true},
			{"create role, then hardening fails", "REVOKE ALL ON DATABASE", false},
			{"create role, then COMMENT ON DATABASE fails", "COMMENT ON DATABASE", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := newDirect(t, nil)
				if tc.rotate {
					if _, err := r.provision(t, "uid-1", nil); err != nil {
						t.Fatal(err)
					}
					r.dropPassword(t, "uid-1")
				}
				r.s.execs, r.s.failExec = nil, failOn(tc.failing)
				if _, err := r.provision(t, "uid-1", nil); err == nil {
					t.Fatal("want the failure")
				}
				pw, ok := r.password(t, "uid-1")
				if !ok || !r.applied(t, "uid-1") {
					t.Fatalf("Secret kept %t, marked %t: the role has this password, so both must hold", ok, ok && r.applied(t, "uid-1"))
				}
				r.s.execs, r.s.failExec = nil, nil
				b, err := r.provision(t, "uid-1", nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, a := range r.s.ran("ALTER ROLE") {
					if strings.Contains(a, "PASSWORD") {
						t.Errorf("password set again: %q", a)
					}
				}
				if string(b["password"]) != pw {
					t.Error("the binding's password changed")
				}
			})
		}
	})
	t.Run("a failed ALTER keeps the Secret unmarked and is retried", func(t *testing.T) {
		r := newDirect(t, nil)
		if _, err := r.provision(t, "uid-1", nil); err != nil {
			t.Fatal(err)
		}
		r.dropPassword(t, "uid-1")
		r.s.failExec = failOn("ALTER ROLE")
		if _, err := r.provision(t, "uid-1", nil); err == nil {
			t.Fatal("want the ALTER failure")
		}
		if _, ok := r.password(t, "uid-1"); !ok || r.applied(t, "uid-1") {
			t.Fatal("the Secret must survive, unmarked")
		}
		r.s.failExec = nil
		if _, err := r.provision(t, "uid-1", nil); err != nil || len(r.s.ran("ALTER ROLE")) == 0 || !r.applied(t, "uid-1") {
			t.Errorf("retry: err %v, ALTER ROLE %q, marked %t", err, r.s.ran("ALTER ROLE"), r.applied(t, "uid-1"))
		}
	})
}

// The stored SCRAM verifier is the one of the password in the Secret and the
// binding, on creation and on rotation.
func TestDirectVerifierMatchesStoredPassword(t *testing.T) {
	r := newDirect(t, nil)
	b, err := r.provision(t, "uid-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := r.password(t, "uid-1")
	create := verifierIn(t, r.s.ran("CREATE ROLE")[0])
	if string(b["password"]) != pw || !verifierMatches(t, create, pw) {
		t.Error("CREATE ROLE's verifier does not belong to the stored password")
	}
	r.dropPassword(t, "uid-1")
	r.s.execs = nil
	b, err = r.provision(t, "uid-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	npw, _ := r.password(t, "uid-1")
	alter := verifierIn(t, r.s.ran("ALTER ROLE")[0])
	if npw == pw || string(b["password"]) != npw || !verifierMatches(t, alter, npw) || verifierMatches(t, alter, pw) {
		t.Error("ALTER ROLE's verifier does not belong to the rotated password (or still accepts the old one)")
	}
}

// A new limit and a new password are one ALTER and one admission check; a
// rotation alone never asks for admission.
func TestDirectLimitDriftAndPasswordRotationTogether(t *testing.T) {
	admissions := func(s *server) (n int) {
		for _, q := range s.queries {
			if strings.Contains(q, "max_connections") {
				n++
			}
		}
		return n
	}
	t.Run("both", func(t *testing.T) {
		r := newDirect(t, nil)
		if _, err := r.provision(t, "uid-1", nil); err != nil {
			t.Fatal(err)
		}
		r.dropPassword(t, "uid-1")
		r.s.execs, r.s.queries = nil, nil
		if _, err := r.provision(t, "uid-1", func(s *v1.PostgresClassSpec) { s.ConnectionLimit = 5 }); err != nil {
			t.Fatal(err)
		}
		alter := r.s.ran("ALTER ROLE")
		if len(alter) != 1 || !strings.Contains(alter[0], "CONNECTION LIMIT 5") || !strings.Contains(alter[0], "PASSWORD '") {
			t.Errorf("ALTER ROLE = %q, want exactly one with the limit and the password", alter)
		}
		if n := admissions(r.s); n != 1 {
			t.Errorf("%d admission checks, want 1", n)
		}
	})
	t.Run("password only, budget full", func(t *testing.T) {
		r := newDirect(t, nil)
		if _, err := r.provision(t, "uid-1", nil); err != nil {
			t.Fatal(err)
		}
		r.dropPassword(t, "uid-1")
		r.s.execs, r.s.queries = nil, nil
		r.s.used = 1000 // nothing more fits, but the role's limit is unchanged
		if _, err := r.provision(t, "uid-1", nil); err != nil {
			t.Fatalf("rotation must not need admission: %v", err)
		}
		if n := admissions(r.s); n != 0 {
			t.Errorf("%d admission checks, want 0", n)
		}
		if got := r.s.ran("ALTER ROLE"); len(got) != 1 || !strings.Contains(got[0], "PASSWORD '") {
			t.Errorf("ALTER ROLE = %q", got)
		}
	})
}

// Direct mode never revokes on postgres or template1: on a shared instance the
// admin may own them, and revoking would cut off every other app's users.
func TestDirectDoesNotRevokeOnSharedDatabases(t *testing.T) {
	r := newDirect(t, nil)
	if _, err := r.provision(t, "uid-1", func(s *v1.PostgresClassSpec) { s.Template = "seed" }); err != nil {
		t.Fatal(err)
	}
	name := Name("uid-1")
	var revokes []string
	for _, e := range r.s.execs {
		if strings.HasPrefix(e, "REVOKE CONNECT") {
			revokes = append(revokes, e)
		}
	}
	if want := []string{`REVOKE CONNECT, TEMPORARY ON DATABASE "seed" FROM PUBLIC`}; !slices.Equal(revokes, want) {
		t.Errorf("REVOKE CONNECT statements = %q, want only the template's", revokes)
	}
	if got := r.s.ran(`REVOKE ALL ON DATABASE "` + name + `"`); len(got) != 1 {
		t.Errorf("the environment's own database must still be revoked: %q", got)
	}
	// The notice looks at TEMPORARY as well as CONNECT.
	if !strings.Contains(qPublicConnect, "has_database_privilege($1, oid, 'CONNECT') OR pg_catalog.has_database_privilege($1, oid, 'TEMPORARY')") {
		t.Errorf("qPublicConnect = %s", qPublicConnect)
	}
}

func TestDirectNoticeIsPerDependency(t *testing.T) {
	r := newDirect(t, nil)
	r.s.connectable = []string{"other_app"}
	a, b := dreq("uid-1", nil), dreq("uid-1", nil)
	a.Dep.Name, b.Dep.Name = "primary", "reports"
	if _, err := r.p.Provision(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	r.s.connectable = nil
	if _, err := r.p.Provision(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if n := r.p.Notice(a); !strings.Contains(n, "other_app") {
		t.Errorf("notice of the first dependency = %q (clobbered by the second)", n)
	}
	if n := r.p.Notice(b); n != "" {
		t.Errorf("notice of the second dependency = %q, want none", n)
	}
}

func TestDirectNoticeWhenThePublicCheckFails(t *testing.T) {
	failCheck := func(sql string) error {
		if strings.Contains(sql, "has_database_privilege") {
			return errors.New("boom")
		}
		return nil
	}
	r := newDirect(t, nil)
	r.s.connectable = []string{"other_app"}
	rq := dreq("uid-1", nil)
	if _, err := r.p.Provision(t.Context(), rq); err != nil {
		t.Fatal(err)
	}
	r.s.failQuery = failCheck
	for range 2 { // twice: the message is not appended again
		if _, err := r.p.Provision(t.Context(), rq); err != nil {
			t.Fatalf("a failed check must not fail the provision: %v", err)
		}
	}
	n := r.p.Notice(rq)
	if !strings.Contains(n, "other_app") || strings.Count(n, "could not verify PUBLIC access") != 1 {
		t.Errorf("notice = %q, want the previous notice kept plus one \"could not verify PUBLIC access\"", n)
	}

	fresh := newDirect(t, nil)
	fresh.s.failQuery = failCheck
	if _, err := fresh.p.Provision(t.Context(), rq); err != nil {
		t.Fatal(err)
	}
	if n := fresh.p.Notice(rq); !strings.Contains(n, "could not verify PUBLIC access") {
		t.Errorf("notice = %q", n)
	}
}

func TestDirectNoticeSurvivesAFailedProvisionAndGoesOnOrphan(t *testing.T) {
	r := newDirect(t, nil)
	r.s.connectable = []string{"other_app"}
	rq := dreq("uid-1", nil)
	if _, err := r.p.Provision(t.Context(), rq); err != nil {
		t.Fatal(err)
	}
	// A later reconcile that fails keeps the last known notice: the controller
	// shows it only next to a ready dependency, and the instance did not change.
	r.s.failExec = failOn(`GRANT "`)
	if _, err := r.p.Provision(t.Context(), rq); err == nil {
		t.Fatal("want the failure")
	}
	if n := r.p.Notice(rq); !strings.Contains(n, "other_app") {
		t.Errorf("notice = %q, want it kept", n)
	}
	// Orphan-on-delete lists what exists (Existing) and never calls Deprovision.
	if _, err := r.p.Existing(t.Context(), rq); err != nil {
		t.Fatal(err)
	}
	if n := r.p.Notice(rq); n != "" {
		t.Errorf("notice %q outlived an orphaned environment", n)
	}
}

// Every step of teardown that fails is retryable and keeps the password Secret
// (the only record of the role's password until the role is gone).
func TestDirectDeprovisionFailureBranches(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*server)
	}{
		{"reading the role", func(s *server) {
			s.failQuery = func(sql string) error {
				if strings.Contains(sql, "rolconnlimit") {
					return errors.New("boom")
				}
				return nil
			}
		}},
		{"granting the role to the admin", func(s *server) { s.failExec = failOn(`GRANT "`) }},
		{"DROP OWNED", func(s *server) { s.failExec = failOn("DROP OWNED") }},
		{"DROP ROLE", func(s *server) { s.failExec = failOn("DROP ROLE") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rq := provisionedDirect(t)
			tc.setup(r.s)
			err := r.p.Deprovision(t.Context(), rq)
			if reason(err) != v1.ReasonDependencyFailed || errors.Is(err, deps.ErrPending) {
				t.Fatalf("err = %v, want a retryable DependencyFailed", err)
			}
			if _, ok := r.password(t, "uid-1"); !ok {
				t.Error("password Secret deleted although teardown failed")
			}
		})
	}
}

// A non-superuser admin is made a member of the role before anything is
// dropped (from PostgreSQL 16 it only has ADMIN); a superuser needs no grant.
func TestDirectDeprovisionGrantPrecedesDrops(t *testing.T) {
	r, rq := provisionedDirect(t)
	if err := r.p.Deprovision(t.Context(), rq); err != nil {
		t.Fatal(err)
	}
	grant := slices.IndexFunc(r.s.execs, func(e string) bool { return strings.HasPrefix(e, `GRANT "`) })
	first := slices.IndexFunc(r.s.execs, func(e string) bool { return strings.HasPrefix(e, "DROP") || strings.HasPrefix(e, "ALTER DATABASE") })
	if grant < 0 || first < 0 || grant > first {
		t.Errorf("GRANT at %d, first drop at %d in:\n%s", grant, first, strings.Join(r.s.execs, "\n"))
	}

	su, rq := provisionedDirect(t)
	su.s.super = true
	if err := su.p.Deprovision(t.Context(), rq); err != nil || len(su.s.ran(`GRANT "`)) != 0 {
		t.Errorf("superuser: err %v, GRANT %q", err, su.s.ran(`GRANT "`))
	}
}
