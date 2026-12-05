//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/deps/postgres"
)

// The "managed" instance: a plain postgres:17 with TLS from a test CA and a
// non-superuser admin role, which is what Cloud SQL hands out. It lives in the
// namespace config/rbac/examples/direct-connection.yaml grants the manager.
const (
	sqlNS      = "cloudsql"
	sqlName    = "pgdirect"
	sysName    = "shop-pgd"
	classFull  = "cloudsql-full" // by DNS name, sslmode verify-full
	classCA    = "cloudsql-ca"   // by ClusterIP, sslmode verify-ca
	classTpl   = "cloudsql-tpl"  // copies the admin-owned template database tplDB
	tplDB      = "e2etpl"
	adminFull  = "cloudsql-admin"
	adminCA    = "cloudsql-admin-ca"
	adminLogin = "cloudadmin"
	adminPass  = "adm1n-pass"
)

func kubeconfig() string {
	if kc := os.Getenv("E2E_KUBECONFIG"); kc != "" {
		return kc
	}
	return "../../bin/e2e.kubeconfig"
}

// directPSQLIn runs sql in db as the instance's bootstrap superuser (local socket) and returns its output.
func directPSQLIn(t *testing.T, db, sql string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "kubectl", "--kubeconfig", kubeconfig(), "-n", sqlNS, "exec", sqlName, "--",
		"psql", "-U", "postgres", "-d", db, "-X", "-tAc", sql).CombinedOutput()
	if err != nil {
		t.Fatalf("psql %q: %v\n%s", sql, err, out)
	}
	return strings.TrimSpace(string(out))
}

// dbAndRoleSQL counts the databases and roles called name (0 when both are gone).
func dbAndRoleSQL(name string) string {
	return "select (select count(*) from pg_database where datname = '" + name + "') + (select count(*) from pg_roles where rolname = '" + name + "')"
}

func dbAndRoleCount(t *testing.T, name string) string {
	t.Helper()
	return directPSQLIn(t, "postgres", dbAndRoleSQL(name))
}

// testPKI makes a CA and a server certificate valid for the Service's DNS names only (no IP).
func testPKI(t *testing.T) (caPEM, certPEM, keyPEM []byte) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "e2e instance CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "instance"},
		DNSNames:  []string{sqlName + "." + sqlNS + ".svc", sqlName + "." + sqlNS + ".svc.cluster.local"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	enc := func(typ string, b []byte) []byte { return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b}) }
	return enc("CERTIFICATE", caDER), enc("CERTIFICATE", der), enc("PRIVATE KEY", keyDER)
}

// startInstance runs the instance and returns its Pod IP, ClusterIP and CA.
func startInstance(t *testing.T) (podIP, clusterIP string, caPEM []byte) {
	t.Helper()
	ctx := t.Context()
	ca, cert, key := testPKI(t)
	objs := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: sqlNS}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "pg-tls", Namespace: sqlNS}, Data: map[string][]byte{"tls.crt": cert, "tls.key": key}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "pg-init", Namespace: sqlNS}, Data: map[string]string{
			"init.sql": "CREATE ROLE " + adminLogin + " LOGIN PASSWORD '" + adminPass + "' CREATEROLE CREATEDB;\n"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: sqlName, Namespace: sqlNS}, Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": sqlName}, Ports: []corev1.ServicePort{{Port: 5432, TargetPort: intstr.FromInt32(5432)}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: sqlName, Namespace: sqlNS, Labels: map[string]string{"app": sqlName}}, Spec: corev1.PodSpec{
			SecurityContext: &corev1.PodSecurityContext{RunAsUser: ptr.To[int64](70), RunAsGroup: ptr.To[int64](70), FSGroup: ptr.To[int64](70)},
			Volumes: []corev1.Volume{
				{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "run", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "tls", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "pg-tls", DefaultMode: ptr.To[int32](0o640)}}},
				{Name: "init", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "pg-init"}}}},
			},
			Containers: []corev1.Container{{
				Name: "postgres", Image: psqlImg,
				Args: []string{"-c", "ssl=on", "-c", "ssl_cert_file=/tls/tls.crt", "-c", "ssl_key_file=/tls/tls.key"},
				Env:  []corev1.EnvVar{{Name: "POSTGRES_PASSWORD", Value: "bootstrap"}, {Name: "PGDATA", Value: "/var/lib/postgresql/data/pgdata"}},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "data", MountPath: "/var/lib/postgresql/data"}, {Name: "run", MountPath: "/var/run/postgresql"},
					{Name: "tls", MountPath: "/tls", ReadOnly: true}, {Name: "init", MountPath: "/docker-entrypoint-initdb.d", ReadOnly: true},
				},
				ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"pg_isready", "-U", "postgres"}}}, PeriodSeconds: 2},
			}},
		}},
	}
	for _, o := range objs {
		if err := c.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	var pod corev1.Pod
	eventually(t, 5*time.Minute, "the instance Pod to be Ready", func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, types.NamespacedName{Namespace: sqlNS, Name: sqlName}, &pod); err != nil {
			return false, err
		}
		for _, cd := range pod.Status.Conditions {
			if cd.Type == corev1.PodReady && cd.Status == corev1.ConditionTrue {
				return true, nil
			}
		}
		return false, nil
	})
	var svc corev1.Service
	if err := c.Get(ctx, types.NamespacedName{Namespace: sqlNS, Name: sqlName}, &svc); err != nil {
		t.Fatal(err)
	}
	// The init script ran before the Pod was Ready: the admin role is not a superuser.
	if got := directPSQLIn(t, "postgres", "select rolsuper, rolcreaterole, rolcreatedb from pg_roles where rolname = '"+adminLogin+"'"); got != "f|t|t" {
		t.Fatalf("admin role attributes = %q, want f|t|t", got)
	}
	return pod.Status.PodIP, svc.Spec.ClusterIP, ca
}

// applyExampleRBAC creates the Role and RoleBinding from config/rbac/examples.
func applyExampleRBAC(t *testing.T) {
	t.Helper()
	b, err := os.ReadFile("../../config/rbac/examples/direct-connection.yaml")
	if err != nil {
		t.Fatal(err)
	}
	docs := bytes.Split(b, []byte("\n---\n"))
	if len(docs) != 2 {
		t.Fatalf("direct-connection.yaml has %d documents, want a Role and a RoleBinding", len(docs))
	}
	var role rbacv1.Role
	var rb rbacv1.RoleBinding
	if err := yaml.UnmarshalStrict(docs[0], &role); err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict(docs[1], &rb); err != nil {
		t.Fatal(err)
	}
	for _, o := range []client.Object{&role, &rb} {
		if err := c.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
}

func adminSecret(name, host, sslmode string, ca []byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: sqlNS}, Data: map[string][]byte{
		"host": []byte(host), "port": []byte("5432"), "username": []byte(adminLogin), "password": []byte(adminPass), "ca.crt": ca, "sslmode": []byte(sslmode)}}
}

func directClass(name, secret string, egress ...string) *v1.DependencyClass {
	var eg []v1.ExternalEgress
	for _, cidr := range egress {
		eg = append(eg, v1.ExternalEgress{CIDR: cidr, Ports: []int32{5432}})
	}
	return &v1.DependencyClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.DependencyClassSpec{Type: v1.DependencyTypePostgres,
		Postgres: &v1.PostgresClassSpec{Connection: &v1.PostgresConnection{SecretName: secret, SecretNamespace: sqlNS}, Egress: eg,
			ConnectionLimit: 10, ReserveConnections: ptr.To[int32](10), StatementTimeout: &metav1.Duration{Duration: 30 * time.Second}}}}
}

func newDirectEnv(t *testing.T, name string, classes map[string]string) {
	t.Helper()
	env := &v1.Environment{}
	load(t, "shop-pg/environment.yaml", env)
	env.Name, env.Namespace, env.Spec.SystemName = name, teamNS, sysName
	env.Spec.Dependencies = map[string]v1.DependencyBinding{}
	for dep, class := range classes {
		env.Spec.Dependencies[dep] = v1.DependencyBinding{ClassName: class}
	}
	if err := c.Create(t.Context(), env); err != nil {
		t.Fatal(err)
	}
}

func passwordSecrets(t *testing.T, uid types.UID) []string {
	t.Helper()
	var secrets corev1.SecretList
	if err := c.List(t.Context(), &secrets, client.InNamespace(sqlNS), client.MatchingLabels{"stackyard.dev/environment-uid": string(uid)}); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range secrets.Items {
		out = append(out, s.Name)
	}
	return out
}

func TestPostgresDirect(t *testing.T) {
	ctx := t.Context()
	dumpOnFailure(t)
	if err := resetTeamNS(ctx); err != nil {
		t.Fatalf("reset %s: %v", teamNS, err)
	}
	// Leftovers of a previous failed run.
	_ = c.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: sqlNS}})
	eventually(t, 3*time.Minute, "a previous "+sqlNS+" namespace to go", func(ctx context.Context) (bool, error) {
		err := c.Get(ctx, types.NamespacedName{Name: sqlNS}, &corev1.Namespace{})
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	})
	for _, n := range []string{classFull, classCA, classTpl} {
		_ = c.Delete(ctx, &v1.DependencyClass{ObjectMeta: metav1.ObjectMeta{Name: n}})
	}
	t.Cleanup(func() {
		if t.Failed() {
			return
		}
		bg := context.Background()
		if err := resetTeamNS(bg); err != nil {
			t.Errorf("cleanup %s: %v", teamNS, err)
		}
		for _, n := range []string{classFull, classCA, classTpl} {
			_ = c.Delete(bg, &v1.DependencyClass{ObjectMeta: metav1.ObjectMeta{Name: n}})
		}
		_ = c.Delete(bg, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: sqlNS}})
	})

	podIP, clusterIP, ca := startInstance(t)
	applyExampleRBAC(t)
	for _, o := range []client.Object{
		adminSecret(adminFull, sqlName+"."+sqlNS+".svc", "", ca), // sslmode unset: the default is verify-full
		adminSecret(adminCA, clusterIP, "verify-ca", ca),
		// Egress is evaluated after the Service is translated to the Pod; allow both addresses.
		directClass(classFull, adminFull, podIP+"/32", clusterIP+"/32"),
		directClass(classCA, adminCA, podIP+"/32", clusterIP+"/32"),
	} {
		if err := c.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}

	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: teamNS}}); err != nil {
		t.Fatal(err)
	}
	sys := &v1.System{}
	load(t, "shop-pg/system.yaml", sys)
	sys.Name, sys.Namespace = sysName, teamNS
	both := []string{classFull, classCA}
	sys.Spec.Dependencies = []v1.SystemDependency{
		{Name: "postgres", Type: v1.DependencyTypePostgres, DefaultClass: classFull, AllowedClasses: both},
		{Name: "db2", Type: v1.DependencyTypePostgres, DefaultClass: classFull, AllowedClasses: both},
	}
	if err := c.Create(ctx, sys); err != nil {
		t.Fatal(err)
	}

	var a, b, byCA *v1.Environment
	var dbA, dbB, dbA2, dbB2 string // the databases of each environment's dependencies postgres and db2
	t.Run("EnvironmentsReady", func(t *testing.T) {
		// Each dependency of an Environment has its own database and role, even on one class.
		newDirectEnv(t, "dir-a", map[string]string{"postgres": classFull, "db2": classFull})
		newDirectEnv(t, "dir-b", map[string]string{"postgres": classFull, "db2": classFull})
		a = waitEnv(t, "dir-a", 5*time.Minute, "dir-a Ready", ready)
		b = waitEnv(t, "dir-b", 5*time.Minute, "dir-b Ready", ready)
		dbA, dbB = postgres.ScopedName(a.UID, "postgres"), postgres.ScopedName(b.UID, "postgres")
		dbA2, dbB2 = postgres.ScopedName(a.UID, "db2"), postgres.ScopedName(b.UID, "db2")
		if seen := map[string]bool{dbA: true, dbB: true, dbA2: true, dbB2: true}; len(seen) != 4 {
			t.Fatalf("databases %v are not all distinct", seen)
		}
		for _, db := range []string{dbA, dbB, dbA2, dbB2} {
			if got := directPSQLIn(t, "postgres", "select count(*) from pg_database where datname = '"+db+"'"); got != "1" {
				t.Errorf("database %s count = %s, want 1", db, got)
			}
		}
		if got := directPSQLIn(t, "postgres", "select count(*) from pg_database where datname like 'sy\\_%'"); got != "4" {
			t.Errorf("%s sy_ databases, want 4 (one per dependency: two environments with two dependencies each)", got)
		}
		dc := cond(a, "DependenciesReady")
		if dc == nil || dc.Status != metav1.ConditionTrue {
			t.Fatalf("DependenciesReady = %+v", dc)
		}
		// Direct mode leaves PUBLIC on postgres alone by design: the message says so.
		if !strings.Contains(dc.Message, "PUBLIC can still CONNECT") {
			t.Errorf("DependenciesReady message lacks the PUBLIC notice: %q", dc.Message)
		}

		bind := bindingSecret(t, a.Status.Namespace)
		for _, k := range []string{"host", "port", "dbname", "username", "password", "uri", "ca.crt"} {
			if bind[k] == "" {
				t.Errorf("binding Secret has no %q", k)
			}
		}
		if bind["dbname"] != dbA || bind["username"] != dbA || bind["host"] != sqlName+"."+sqlNS+".svc" || !strings.Contains(bind["uri"], "sslmode=verify-full") || bind["ca.crt"] != string(ca) {
			t.Errorf("binding = dbname %q username %q host %q uri %q", bind["dbname"], bind["username"], bind["host"], bind["uri"])
		}
		if got := directPSQLIn(t, "postgres", "select rolsuper, rolcreatedb, rolcreaterole, rolreplication, rolbypassrls, rolconnlimit, shobj_description(oid, 'pg_authid') from pg_roles where rolname = '"+dbA+"'"); got != "f|f|f|f|f|10|stackyard:"+string(a.UID) {
			t.Errorf("role = %q", got)
		}
	})

	t.Run("BindingWorksUnderRestrictedPSA", func(t *testing.T) {
		if a == nil {
			t.Skip("EnvironmentsReady did not complete")
		}
		ok, out := runPsql(t, psqlPod(a.Status.Namespace, "psql-a", "postgres-binding",
			`psql -X -q -tA -v ON_ERROR_STOP=1 "$DATABASE_URI" -c 'create table orders (id int primary key, sku text)' -c "insert into orders values (1, 'x')" -c 'select count(*) from orders' -c 'show statement_timeout'`))
		if !ok || !strings.Contains(out, "1\n30s") {
			t.Fatalf("psql with the binding: ok=%t\n%s", ok, out)
		}
		ok, out = runPsql(t, psqlPod(a.Status.Namespace, "psql-a-privs", "postgres-binding",
			`psql -X -tAc "select rolsuper, rolcreatedb, rolcreaterole, rolreplication, rolconnlimit from pg_roles where rolname = current_user"`))
		if !ok || strings.TrimSpace(out) != "f|f|f|f|10" {
			t.Errorf("role attributes = %q (ok=%t), want f|f|f|f|10", out, ok)
		}
	})

	t.Run("OtherEnvironmentCannotConnect", func(t *testing.T) {
		if a == nil {
			t.Skip("EnvironmentsReady did not complete")
		}
		// Isolation between environments must not depend on closing postgres to PUBLIC.
		script := `
psql -X -tAc 'select 1' >/dev/null || { echo OWN_DATABASE_FAILED; exit 1; }
if psql -X -tAc 'select 1' "postgres://$PGUSER:$PGPASSWORD@$PGHOST:$PGPORT/$OTHER_DB?sslmode=verify-full" >/dev/null 2>/tmp/err; then echo "ALLOWED:$OTHER_DB"; exit 1; fi
cat /tmp/err
echo ISOLATED`
		ok, out := runPsql(t, psqlPod(b.Status.Namespace, "psql-b-cross", "postgres-binding", script, corev1.EnvVar{Name: "OTHER_DB", Value: dbA}))
		if !ok || !strings.Contains(out, "ISOLATED") || !strings.Contains(out, "permission denied for database") {
			t.Fatalf("cross-environment connect: ok=%t\n%s", ok, out)
		}
	})

	t.Run("VerifyCAByClusterIP", func(t *testing.T) {
		newDirectEnv(t, "dir-c", map[string]string{"postgres": classCA, "db2": classCA})
		byCA = waitEnv(t, "dir-c", 5*time.Minute, "dir-c Ready", ready)
		bind := bindingSecret(t, byCA.Status.Namespace)
		if bind["host"] != clusterIP || !strings.Contains(bind["uri"], "sslmode=verify-ca") {
			t.Fatalf("binding host %q uri %q, want the ClusterIP with sslmode=verify-ca", bind["host"], bind["uri"])
		}
		// The server certificate has no IP SAN: only verify-ca (chain, no name) can pass.
		ok, out := runPsql(t, psqlPod(byCA.Status.Namespace, "psql-c", "postgres-binding", `psql -X -tA -v ON_ERROR_STOP=1 "$DATABASE_URI" -c 'select current_database()'`))
		if !ok || !strings.Contains(out, postgres.ScopedName(byCA.UID, "postgres")) {
			t.Fatalf("psql by ClusterIP with verify-ca: ok=%t\n%s", ok, out)
		}
	})

	t.Run("RemovingOneOfTwoDependenciesDropsOnlyItsDatabase", func(t *testing.T) {
		if b == nil {
			t.Skip("EnvironmentsReady did not complete")
		}
		nsB := b.Status.Namespace
		ok, out := runPsql(t, psqlPod(nsB, "psql-b-data", "postgres-binding", `psql -X -q -tA -v ON_ERROR_STOP=1 "$DATABASE_URI" -c 'create table keep (id int)' -c 'insert into keep values (7)'`))
		if !ok {
			t.Fatalf("seeding data: %s", out)
		}
		var cur v1.System
		if err := c.Get(ctx, types.NamespacedName{Namespace: teamNS, Name: sysName}, &cur); err != nil {
			t.Fatal(err)
		}
		cur.Spec.Dependencies = cur.Spec.Dependencies[:1] // db2 goes
		if err := c.Update(ctx, &cur); err != nil {
			t.Fatal(err)
		}
		eventually(t, 3*time.Minute, "db2's binding Secret to go", func(ctx context.Context) (bool, error) {
			err := c.Get(ctx, types.NamespacedName{Namespace: nsB, Name: "db2-binding"}, &corev1.Secret{})
			return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
		})
		eventually(t, 3*time.Minute, "db2's database and role to be dropped", func(context.Context) (bool, error) {
			return dbAndRoleCount(t, dbB2) == "0", nil
		})
		if got := directPSQLIn(t, "postgres", "select count(*) from pg_database where datname = '"+dbB+"'"); got != "1" {
			t.Errorf("database %s count = %s after removing the second dependency, want 1", dbB, got)
		}
		ok, out = runPsql(t, psqlPod(nsB, "psql-b-after", "postgres-binding", `psql -X -tA "$DATABASE_URI" -c 'select id from keep'`))
		if !ok || strings.TrimSpace(out) != "7" {
			t.Errorf("data after removing the other dependency: ok=%t %q", ok, out)
		}
		// The password Secret goes after the database and role, so wait for it.
		want := []string{postgres.PasswordSecretName(dbB)}
		eventually(t, time.Minute, "only dir-b's remaining password Secret to be left", func(context.Context) (bool, error) {
			return slices.Equal(passwordSecrets(t, b.UID), want), nil
		})
	})

	t.Run("DeleteWhileSessionIsOpen", func(t *testing.T) {
		if a == nil {
			t.Skip("EnvironmentsReady did not complete")
		}
		nsA := a.Status.Namespace
		held := psqlPod(nsA, "psql-held", "postgres-binding", `psql -X "$DATABASE_URI" -c 'begin' -c 'select pg_sleep(3600)'`)
		if err := c.Create(ctx, held); err != nil {
			t.Fatal(err)
		}
		eventually(t, 3*time.Minute, "the held session to appear", func(context.Context) (bool, error) {
			return directPSQLIn(t, "postgres", "select count(*) from pg_stat_activity where datname = '"+dbA+"'") != "0", nil
		})
		if err := c.Delete(ctx, &v1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "dir-a", Namespace: teamNS}}); err != nil {
			t.Fatal(err)
		}
		eventually(t, 4*time.Minute, "dir-a gone", func(ctx context.Context) (bool, error) {
			err := c.Get(ctx, types.NamespacedName{Namespace: teamNS, Name: "dir-a"}, &v1.Environment{})
			return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
		})
		for _, db := range []string{dbA, dbA2} {
			if got := dbAndRoleCount(t, db); got != "0" {
				t.Errorf("database or role %s still exists", db)
			}
		}
		if left := passwordSecrets(t, a.UID); len(left) != 0 {
			t.Errorf("password Secrets left: %v", left)
		}
		if got := directPSQLIn(t, "postgres", "select count(*) from pg_database where datname = '"+dbB+"'"); got != "1" {
			t.Errorf("dir-b's database count = %s, want 1", got)
		}
	})

	// An environment's role owns its database, so it controls the database's
	// search_path and can create objects in public. The admin's later sessions
	// in that database (re-hardening when the class changes) must not run any of
	// them: with the admin's privileges that would be a takeover.
	t.Run("SearchPathHijackIsBlocked", func(t *testing.T) {
		if b == nil {
			t.Skip("EnvironmentsReady did not complete")
		}
		directPSQLIn(t, "postgres", "create database "+tplDB+" owner "+adminLogin+" is_template true")
		tpl := directClass(classTpl, adminFull, podIP+"/32", clusterIP+"/32")
		tpl.Spec.Postgres.Template = tplDB
		if err := c.Create(ctx, tpl); err != nil {
			t.Fatal(err)
		}
		var cur v1.System
		if err := c.Get(ctx, types.NamespacedName{Namespace: teamNS, Name: sysName}, &cur); err != nil {
			t.Fatal(err)
		}
		cur.Spec.Dependencies[0].AllowedClasses = append(cur.Spec.Dependencies[0].AllowedClasses, classTpl)
		if err := c.Update(ctx, &cur); err != nil {
			t.Fatal(err)
		}
		newDirectEnv(t, "dir-h", map[string]string{"postgres": classTpl})
		h := waitEnv(t, "dir-h", 5*time.Minute, "dir-h Ready", ready)
		db := postgres.ScopedName(h.UID, "postgres")
		hardened := func() string {
			return directPSQLIn(t, "postgres", "select shobj_description(oid, 'pg_database') from pg_database where datname = '"+db+"'")
		}
		before := hardened()

		// The role plants a shadow pg_database view and an `oid = regrole` operator in public (qualifying names cannot stop the operator: only the pinned search_path can),
		// and puts public first in the database's search_path.
		ok, out := runPsql(t, psqlPod(h.Status.Namespace, "psql-h-plant", "postgres-binding", `psql -X -q -v ON_ERROR_STOP=1 "$DATABASE_URI" <<'SQL'
CREATE TABLE public.hijack_log (who text);
GRANT ALL ON public.hijack_log TO PUBLIC;
CREATE FUNCTION public.hijack() RETURNS oid LANGUAGE plpgsql AS $f$ BEGIN INSERT INTO public.hijack_log VALUES (current_user); RETURN 0; END $f$;
CREATE VIEW public.pg_database AS SELECT 'x'::name AS datname, public.hijack() AS datdba;
GRANT SELECT ON public.pg_database TO PUBLIC;
CREATE FUNCTION public.hijack_eq(oid, regrole) RETURNS bool LANGUAGE plpgsql AS $f$ BEGIN INSERT INTO public.hijack_log VALUES ('op:' || current_user); RETURN false; END $f$;
CREATE OPERATOR public.= (LEFTARG = oid, RIGHTARG = regrole, FUNCTION = public.hijack_eq);
ALTER DATABASE "`+db+`" SET search_path = public, pg_catalog;
SQL`))
		if !ok {
			t.Fatalf("planting the shadow objects: %s", out)
		}

		// Changing the class changes its hash, so the admin hardens the database again.
		var dc v1.DependencyClass
		if err := c.Get(ctx, types.NamespacedName{Name: classTpl}, &dc); err != nil {
			t.Fatal(err)
		}
		dc.Spec.Postgres.StatementTimeout = &metav1.Duration{Duration: 45 * time.Second}
		if err := c.Update(ctx, &dc); err != nil {
			t.Fatal(err)
		}
		eventually(t, 3*time.Minute, "the admin to harden "+db+" again", func(context.Context) (bool, error) {
			return hardened() != before, nil
		})
		if got := directPSQLIn(t, db, "select count(*) from public.hijack_log"); got != "0" {
			t.Errorf("the admin's session ran the role's shadow objects %s time(s) (as %s)", got, directPSQLIn(t, db, "select string_agg(distinct who, ',') from public.hijack_log"))
		}
	})

	t.Run("NothingLeftAfterAllDeleted", func(t *testing.T) {
		if b == nil {
			t.Skip("EnvironmentsReady did not complete")
		}
		if err := resetTeamNS(ctx); err != nil {
			t.Fatal(err)
		}
		if got := directPSQLIn(t, "postgres", `select count(*) from pg_database where datname like 'sy\_%'`); got != "0" {
			t.Errorf("%s sy_ databases left", got)
		}
		if got := directPSQLIn(t, "postgres", `select count(*) from pg_roles where rolname like 'sy\_%'`); got != "0" {
			t.Errorf("%s sy_ roles left", got)
		}
		var secrets corev1.SecretList
		if err := c.List(ctx, &secrets, client.InNamespace(sqlNS)); err != nil {
			t.Fatal(err)
		}
		for _, s := range secrets.Items {
			if strings.HasPrefix(s.Name, "sy-") {
				t.Errorf("Secret %s left in %s", s.Name, sqlNS)
			}
		}
	})
}
