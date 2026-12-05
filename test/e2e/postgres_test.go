//go:build e2e

package e2e

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/deps/postgres"
)

const (
	psqlImg   = "postgres:17-alpine"
	clusterNS = "databases"
)

// psqlPod is a restricted-PSA pod in ns running script under sh with the
// binding Secret's keys as PG* variables (from secret, when set).
func psqlPod(ns, name, secret, script string, extraEnv ...corev1.EnvVar) *corev1.Pod {
	var env []corev1.EnvVar
	if secret != "" {
		for key, v := range map[string]string{"host": "PGHOST", "port": "PGPORT", "dbname": "PGDATABASE", "username": "PGUSER", "password": "PGPASSWORD", "uri": "DATABASE_URI"} {
			env = append(env, corev1.EnvVar{Name: v, ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: key},
			}})
		}
	}
	env = append(env, corev1.EnvVar{Name: "HOME", Value: "/tmp"}, corev1.EnvVar{Name: "PGSSLROOTCERT", Value: "/etc/pgca/ca.crt"})
	volumes := []corev1.Volume{{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	mounts := []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}}
	if secret != "" { // the binding's ca.crt: the URIs use sslmode=verify-full
		volumes = append(volumes, corev1.Volume{Name: "ca", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secret, Items: []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}}}})
		mounts = append(mounts, corev1.VolumeMount{Name: "ca", MountPath: "/etc/pgca", ReadOnly: true})
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: ptr.To(false),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   ptr.To(true),
				RunAsUser:      ptr.To[int64](70), // postgres in the alpine image
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Volumes: volumes,
			Containers: []corev1.Container{{
				Name:         "psql",
				Image:        psqlImg,
				Command:      []string{"sh", "-c", script},
				Env:          append(env, extraEnv...),
				VolumeMounts: mounts,
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					ReadOnlyRootFilesystem:   ptr.To(true),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
				},
			}},
		},
	}
}

// runPsql runs pod to completion and returns whether it succeeded, with its logs.
func runPsql(t *testing.T, pod *corev1.Pod) (bool, string) {
	t.Helper()
	if err := c.Create(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	var phase corev1.PodPhase
	eventually(t, 3*time.Minute, "pod "+pod.Name+" to finish", func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
			return false, err
		}
		phase = pod.Status.Phase
		return phase == corev1.PodSucceeded || phase == corev1.PodFailed, nil
	})
	logs, err := cs.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{}).DoRaw(t.Context())
	if err != nil {
		t.Fatalf("logs of %s: %v", pod.Name, err)
	}
	return phase == corev1.PodSucceeded, string(logs)
}

// superuserPSQL runs sql as the superuser inside the CloudNativePG primary and returns its output.
func superuserPSQL(t *testing.T, sql string) string {
	t.Helper()
	kc := os.Getenv("E2E_KUBECONFIG")
	if kc == "" {
		kc = "../../bin/e2e.kubeconfig"
	}
	out, err := exec.CommandContext(t.Context(), "kubectl", "--kubeconfig", kc, "-n", clusterNS, "exec", "shared-pg-1", "-c", "postgres", "--",
		"psql", "-U", "postgres", "-X", "-tAc", sql).CombinedOutput()
	if err != nil {
		t.Fatalf("psql %q: %v\n%s", sql, err, out)
	}
	return strings.TrimSpace(string(out))
}

func bindingSecret(t *testing.T, ns string) map[string]string {
	t.Helper()
	var s corev1.Secret
	if err := c.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "postgres-binding"}, &s); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for k, v := range s.Data {
		out[k] = string(v)
	}
	return out
}

// cnpgObjects counts the CNPG Databases and DatabaseRoles and the password
// Secrets stackyard made for the environment with the given UID.
func leftovers(t *testing.T, uid types.UID) []string {
	t.Helper()
	var left []string
	for _, kind := range []string{"DatabaseList", "DatabaseRoleList"} {
		var l unstructured.UnstructuredList
		l.SetAPIVersion("postgresql.cnpg.io/v1")
		l.SetKind(kind)
		if err := c.List(t.Context(), &l, client.InNamespace(clusterNS), client.MatchingLabels{"stackyard.dev/environment-uid": string(uid)}); err != nil {
			t.Fatal(err)
		}
		for _, i := range l.Items {
			left = append(left, i.GetKind()+"/"+i.GetName())
		}
	}
	var secrets corev1.SecretList
	if err := c.List(t.Context(), &secrets, client.InNamespace(clusterNS), client.MatchingLabels{"stackyard.dev/environment-uid": string(uid)}); err != nil {
		t.Fatal(err)
	}
	for _, s := range secrets.Items {
		left = append(left, "Secret/"+s.Name)
	}
	return left
}

func TestPostgresDependency(t *testing.T) {
	ctx := t.Context()
	dumpOnFailure(t)
	if err := resetTeamNS(ctx); err != nil {
		t.Fatalf("reset %s: %v", teamNS, err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			return
		}
		if err := resetTeamNS(context.Background()); err != nil {
			t.Errorf("cleanup %s: %v", teamNS, err)
		}
	})
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: teamNS}}); err != nil {
		t.Fatal(err)
	}
	class := &v1.DependencyClass{}
	load(t, "shop-pg/class.yaml", class)
	if err := c.Create(ctx, class); client.IgnoreAlreadyExists(err) != nil {
		t.Fatal(err)
	}
	sys := &v1.System{}
	load(t, "shop-pg/system.yaml", sys)
	sys.Namespace = teamNS
	// A second dependency on the same cluster: each has its own database and role.
	db2 := sys.Spec.Dependencies[0]
	db2.Name = "db2"
	sys.Spec.Dependencies = append(sys.Spec.Dependencies, db2)
	if err := c.Create(ctx, sys); err != nil {
		t.Fatal(err)
	}

	var a, b *v1.Environment
	var dbA, dbB, dbA2, dbB2 string // the databases of each environment's dependencies postgres and db2
	t.Run("EnvironmentsReady", func(t *testing.T) {
		newEnv(t, "shop-pg", "pg-a")
		newEnv(t, "shop-pg", "pg-b")
		a = waitEnv(t, "pg-a", 5*time.Minute, "pg-a Ready", ready)
		b = waitEnv(t, "pg-b", 5*time.Minute, "pg-b Ready", ready)
		if c := cond(a, "DependenciesReady"); c == nil || c.Status != metav1.ConditionTrue {
			t.Fatalf("DependenciesReady = %+v", c)
		}
		dbA, dbB = postgres.ScopedName(a.UID, "postgres"), postgres.ScopedName(b.UID, "postgres")
		dbA2, dbB2 = postgres.ScopedName(a.UID, "db2"), postgres.ScopedName(b.UID, "db2")
		for _, db := range []string{dbA, dbB, dbA2, dbB2} {
			if got := superuserPSQL(t, dbAndRoleSQL(db)); got != "2" {
				t.Errorf("database and role %s count = %s, want 2", db, got)
			}
		}

		bind := bindingSecret(t, a.Status.Namespace)
		for _, k := range []string{"host", "port", "dbname", "username", "password", "uri", "ca.crt"} {
			if bind[k] == "" {
				t.Errorf("binding Secret has no %q", k)
			}
		}
		if bind["dbname"] != dbA || bind["username"] != dbA || bind["host"] != "shared-pg-rw.databases.svc" || !strings.Contains(bind["uri"], "sslmode=verify-full") {
			t.Errorf("binding = dbname %q username %q host %q", bind["dbname"], bind["username"], bind["host"])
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
		// The role is not a superuser and cannot create roles or databases.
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
		script := `
psql -X -tAc 'select 1' >/dev/null || { echo OWN_DATABASE_FAILED; exit 1; }
for db in "$OTHER_DB" postgres template1; do
  if psql -X -tAc 'select 1' "postgres://$PGUSER:$PGPASSWORD@$PGHOST:$PGPORT/$db?sslmode=verify-full" >/dev/null 2>/tmp/err; then echo "ALLOWED:$db"; exit 1; fi
  cat /tmp/err
done
echo ISOLATED`
		ok, out := runPsql(t, psqlPod(b.Status.Namespace, "psql-b-cross", "postgres-binding", script, corev1.EnvVar{Name: "OTHER_DB", Value: dbA}))
		if !ok || !strings.Contains(out, "ISOLATED") || !strings.Contains(out, "permission denied for database") || strings.Count(out, "permission denied for database") != 3 {
			t.Fatalf("cross-environment connect: ok=%t\n%s", ok, out)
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
		if err := c.Get(ctx, types.NamespacedName{Namespace: teamNS, Name: sys.Name}, &cur); err != nil {
			t.Fatal(err)
		}
		cur.Spec.Dependencies = cur.Spec.Dependencies[:1] // db2 goes
		if err := c.Update(ctx, &cur); err != nil {
			t.Fatal(err)
		}
		// db2's CRs and password Secret go (the Secret last); postgres's three stay.
		eventually(t, 4*time.Minute, "only the postgres dependency's objects to be left", func(context.Context) (bool, error) {
			left := leftovers(t, b.UID)
			return len(left) == 3 && !slices.ContainsFunc(left, func(o string) bool { return strings.Contains(o, dbB2[3:]) }) &&
				!slices.ContainsFunc(left, func(o string) bool { return !strings.Contains(o, dbB[3:]) }), nil
		})
		if got := superuserPSQL(t, dbAndRoleSQL(dbB2)); got != "0" {
			t.Errorf("db2's database and role count = %s, want 0", got)
		}
		if got := superuserPSQL(t, dbAndRoleSQL(dbB)); got != "2" {
			t.Errorf("postgres's database and role count = %s, want 2", got)
		}
		ok, out = runPsql(t, psqlPod(nsB, "psql-b-after", "postgres-binding", `psql -X -tA "$DATABASE_URI" -c 'select id from keep'`))
		if !ok || strings.TrimSpace(out) != "7" {
			t.Errorf("data after removing the other dependency: ok=%t %q", ok, out)
		}
	})

	t.Run("DeleteWhileSessionIsOpen", func(t *testing.T) {
		if a == nil {
			t.Skip("EnvironmentsReady did not complete")
		}
		nsA := a.Status.Namespace
		// A session holding a transaction open for an hour.
		held := psqlPod(nsA, "psql-held", "postgres-binding", `psql -X "$DATABASE_URI" -c 'begin' -c 'select pg_sleep(3600)'`)
		if err := c.Create(ctx, held); err != nil {
			t.Fatal(err)
		}
		eventually(t, 3*time.Minute, "the held session to appear", func(context.Context) (bool, error) {
			return superuserPSQL(t, "select count(*) from pg_stat_activity where datname = '"+dbA+"'") != "0", nil
		})

		if err := c.Delete(ctx, &v1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "pg-a", Namespace: teamNS}}); err != nil {
			t.Fatal(err)
		}
		eventually(t, 4*time.Minute, "pg-a gone", func(ctx context.Context) (bool, error) {
			err := c.Get(ctx, types.NamespacedName{Namespace: teamNS, Name: "pg-a"}, &v1.Environment{})
			return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
		})
		eventually(t, 3*time.Minute, "namespace "+nsA+" removed", func(ctx context.Context) (bool, error) {
			err := c.Get(ctx, types.NamespacedName{Name: nsA}, &corev1.Namespace{})
			return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
		})

		if got := superuserPSQL(t, `select string_agg(datname, ',') from pg_database where datname = '`+dbA+`'`); got != "" {
			t.Errorf("database %s still exists: %q", dbA, got)
		}
		if got := superuserPSQL(t, `select string_agg(rolname, ',') from pg_roles where rolname = '`+dbA+`'`); got != "" {
			t.Errorf("role %s still exists: %q", dbA, got)
		}
		if left := leftovers(t, a.UID); len(left) != 0 {
			t.Errorf("objects left in %s: %v", clusterNS, left)
		}
		if got := superuserPSQL(t, dbAndRoleSQL(dbA2)); got != "0" {
			t.Errorf("pg-a's second database and role count = %s, want 0", got)
		}
		// Only A went: B is untouched.
		if got := superuserPSQL(t, `select count(*) from pg_database where datname = '`+dbB+`'`); got != "1" {
			t.Errorf("pg-b's database count = %s, want 1", got)
		}
	})

	t.Run("NothingLeftAfterAllDeleted", func(t *testing.T) {
		if b == nil {
			t.Skip("EnvironmentsReady did not complete")
		}
		if err := resetTeamNS(ctx); err != nil {
			t.Fatal(err)
		}
		if got := superuserPSQL(t, `select count(*) from pg_database where datname like 'sy\_%'`); got != "0" {
			t.Errorf("%s sy_ databases left", got)
		}
		if got := superuserPSQL(t, `select count(*) from pg_roles where rolname like 'sy\_%'`); got != "0" {
			t.Errorf("%s sy_ roles left", got)
		}
		if left := leftovers(t, b.UID); len(left) != 0 {
			t.Errorf("objects left in %s: %v", clusterNS, left)
		}
	})
}
