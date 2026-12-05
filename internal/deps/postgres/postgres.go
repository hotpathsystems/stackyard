// Package postgres provisions a logical database per postgres dependency of an Environment on a shared
// CloudNativePG cluster or, in direct mode (direct.go), on any PostgreSQL
// reached with an admin connection Secret. CNPG objects are handled as
// unstructured so the CNPG Go module (and its dependency tree) is not imported.
//
// Most settings go through CNPG's own Database and DatabaseRole CRs; direct
// SQL (over the cluster's superuser Secret) is used only for what they cannot
// express: revoking PUBLIC's access, per-role timeouts, taking ownership of a
// template's objects, and force-dropping a database that has sessions.
package postgres

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/deps"
)

const (
	// DefaultConnectionLimit applies when the class sets none.
	DefaultConnectionLimit = 10
	// DefaultMaxConnections is PostgreSQL's own default, used when the Cluster
	// does not set max_connections.
	DefaultMaxConnections = 100
	// DefaultTimeout is how long the CNPG CRs get to become applied.
	DefaultTimeout = 5 * time.Minute
	// DefaultReserveConnections applies when the class sets none.
	DefaultReserveConnections = 10
	// DefaultSuperuserReserved is PostgreSQL's superuser_reserved_connections default.
	DefaultSuperuserReserved = 3

	port = 5432

	labelEnvUID   = "stackyard.dev/environment-uid"
	annConfigured = "stackyard.dev/configured"
	// annPasswordApplied marks a direct-mode password Secret whose password the role has.
	annPasswordApplied = "stackyard.dev/password-applied" //nolint:gosec // G101: an annotation name, not a credential
)

var (
	cnpg        = schema.GroupVersion{Group: "postgresql.cnpg.io", Version: "v1"}
	gvkCluster  = cnpg.WithKind("Cluster")
	gvkDatabase = cnpg.WithKind("Database")
	gvkRole     = cnpg.WithKind("DatabaseRole")
	crds        = []string{"clusters.postgresql.cnpg.io", "databases.postgresql.cnpg.io", "databaseroles.postgresql.cnpg.io"}
)

// Provider implements deps.Provider for class type postgres.
type Provider struct {
	// Client reads and writes CNPG objects (unstructured, so uncached) and
	// CRDs, and creates the role password Secret. Reader reads Secrets uncached.
	Client client.Client
	Reader client.Reader
	// Timeout bounds the wait for the CNPG CRs; DefaultTimeout when zero.
	Timeout time.Duration
	Now     func() time.Time // time.Now when nil
	// Dial opens an admin connection; pgx when nil. serverName, when set and
	// caPEM is given, replaces the DSN host in the certificate check; without
	// caPEM it is ignored.
	Dial func(ctx context.Context, dsn string, caPEM []byte, serverName string) (conn, error)

	locks   sync.Map // string -> *sync.Mutex
	notices sync.Map // noticeKey -> string: a direct-mode warning to show with the ready dependency
}

var _ deps.Provider = (*Provider)(nil)

func (p *Provider) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Provider) dial() func(context.Context, string, []byte, string) (conn, error) {
	if p.Dial != nil {
		return p.Dial
	}
	return dial
}

// lock serialises sections that must not interleave (admission, template copies).
func (p *Provider) lock(key string) func() {
	m, _ := p.locks.LoadOrStore(key, &sync.Mutex{})
	m.(*sync.Mutex).Lock()
	return m.(*sync.Mutex).Unlock
}

// Name is the legacy database and role name of an Environment UID: sy_ plus 12
// hex characters of its sha256.
//
// Deprecated: legacy scheme, kept only for dependencies recorded before scopedNames (LegacyNames); use ScopedName.
func Name(uid types.UID) string { return hashName(string(uid)) }

// hashName is sy_ plus the first 12 hex characters of sha256(s). The names it
// returns key live databases and roles: never change the hash, prefix, length
// or the NUL separator ScopedName puts in s.
func hashName(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sy_" + hex.EncodeToString(sum[:6])
}

// ScopedName is the database and role name of dependency dep of the Environment
// with the given UID: hashName of the UID, a NUL byte, and the dependency name.
// The dependency name is part of the System, not editable by the Environment's
// owner, and hashing keeps it out of identifiers whatever its length or characters.
func ScopedName(uid types.UID, dep string) string { return hashName(string(uid) + "\x00" + dep) }

// nameOf is ScopedName(uid, dep), or Name(uid) when req.LegacyNames.
func nameOf(req deps.Request) string {
	if req.LegacyNames {
		return Name(req.Env.UID)
	}
	return ScopedName(req.Env.UID, req.Dep.Name)
}

// objName is the Kubernetes name of the CRs and Secret derived from a name
// returned by Name or ScopedName.
func objName(name string) string { return "sy-" + name[3:] }

// PasswordSecretName is the Kubernetes name of the password Secret of the database name.
func PasswordSecretName(name string) string { return objName(name) + "-password" }

func connLimit(s *v1.PostgresClassSpec) int64 {
	if s.ConnectionLimit > 0 {
		return int64(s.ConnectionLimit)
	}
	return DefaultConnectionLimit
}

// intParam reads an integer cluster parameter, or def when it is unset. A
// value that is not an integer >= least is an error.
func intParam(cluster *unstructured.Unstructured, key string, def, least int64) (int64, error) {
	v, found, err := unstructured.NestedString(cluster.Object, "spec", "postgresql", "parameters", key)
	if err != nil || !found {
		return def, err
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < least {
		return 0, fmt.Errorf("cluster %s %q is not an integer >= %d", key, v, least)
	}
	return n, nil
}

// MaxConnections is the cluster's max_connections parameter, or the default.
func MaxConnections(cluster *unstructured.Unstructured) (int64, error) {
	return intParam(cluster, "max_connections", DefaultMaxConnections, 1)
}

// SuperuserReserved is the cluster's superuser_reserved_connections parameter, or the default.
func SuperuserReserved(cluster *unstructured.Unstructured) (int64, error) {
	return intParam(cluster, "superuser_reserved_connections", DefaultSuperuserReserved, 0)
}

func classReserve(s *v1.PostgresClassSpec) int64 {
	if s.ReserveConnections != nil {
		return int64(*s.ReserveConnections)
	}
	return DefaultReserveConnections
}

// Admit reports whether want more connections fit: the connection limits
// already handed out plus want must not exceed max_connections minus reserve
// (the superuser reserve and the class's reserveConnections together).
func Admit(maxConns, reserve, used, want int64) error {
	if budget := maxConns - reserve; used+want > budget {
		return deps.Errorf(v1.ReasonCapacityExceeded,
			"connection budget exhausted: %d of %d used (max_connections %d - reserve %d), need %d more", used, budget, maxConns, reserve, want)
	}
	return nil
}

// Endpoint names. The CNPG read-write Service is <cluster>-rw.
func host(cluster, ns string) string { return fmt.Sprintf("%s-rw.%s.svc", cluster, ns) }

func uri(user, pw, host, port, db, sslmode string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(user, pw), Host: net.JoinHostPort(host, port), Path: "/" + db, RawQuery: "sslmode=" + sslmode}
	return u.String()
}

// BindingData is the data of the binding Secret. ca is the cluster's CA
// certificate: the URIs use sslmode=verify-full, so the client must be given it
// (libpq: PGSSLROOTCERT or sslrootcert pointing at a mounted ca.crt).
func BindingData(s *v1.PostgresClassSpec, name, password string, ca []byte) map[string][]byte {
	h := host(s.ClusterName, s.ClusterNamespace)
	d := map[string][]byte{
		"host":     []byte(h),
		"port":     []byte(strconv.Itoa(port)),
		"dbname":   []byte(name),
		"username": []byte(name),
		"password": []byte(password),
		"uri":      []byte(uri(name, password, h, strconv.Itoa(port), name, sslVerifyFull)),
		"ca.crt":   ca,
	}
	if s.PoolerServiceName != "" {
		d["pooler-uri"] = []byte(uri(name, password, s.PoolerServiceName+"."+s.ClusterNamespace+".svc", strconv.Itoa(port), name, sslVerifyFull))
	}
	return d
}

// Egress allows the environment's pods to reach the cluster (and pooler) pods.
func (p *Provider) Egress(class v1.DependencyClass) []networkingv1.NetworkPolicyEgressRule {
	s := class.Spec.Postgres
	if s.Connection != nil {
		return deps.EgressRules(s.Egress)
	}
	ns := &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": s.ClusterNamespace}}
	peers := []networkingv1.NetworkPolicyPeer{{
		NamespaceSelector: ns,
		PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"cnpg.io/cluster": s.ClusterName}},
	}}
	if s.PoolerServiceName != "" {
		peers = append(peers, networkingv1.NetworkPolicyPeer{
			NamespaceSelector: ns,
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"cnpg.io/poolerName": s.PoolerServiceName}},
		})
	}
	return []networkingv1.NetworkPolicyEgressRule{{
		To:    peers,
		Ports: []networkingv1.NetworkPolicyPort{{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(port))}},
	}}
}

func get(ctx context.Context, c client.Reader, gvk schema.GroupVersionKind, key types.NamespacedName) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	return u, c.Get(ctx, key, u)
}

// Preflight checks the CNPG CRDs are installed and established, and the
// Cluster exists, is ready and allows superuser access (the SQL steps need it).
func (p *Provider) Preflight(ctx context.Context, class v1.DependencyClass) error {
	if c := class.Spec.Postgres.Connection; c != nil {
		_, err := p.readAdmin(ctx, c)
		return err
	}
	for _, name := range crds {
		crd, err := get(ctx, p.Client, schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}, types.NamespacedName{Name: name})
		switch {
		case apierrors.IsNotFound(err):
			return deps.Errorf(v1.ReasonOperatorMissing, "CustomResourceDefinition %s is not installed: is the CloudNativePG operator installed?", name)
		case err != nil:
			return deps.Errorf(v1.ReasonDependencyFailed, "reading CustomResourceDefinition %s: %v", name, err)
		}
		if !condTrue(crd, "Established") {
			return deps.Errorf(v1.ReasonOperatorMissing, "CustomResourceDefinition %s is not Established", name)
		}
	}
	_, err := p.cluster(ctx, class.Spec.Postgres)
	return err
}

// condTrue reports whether u has status condition typ with status True.
func condTrue(u *unstructured.Unstructured, typ string) bool {
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		if m, ok := c.(map[string]any); ok && m["type"] == typ && m["status"] == "True" {
			return true
		}
	}
	return false
}

func (p *Provider) cluster(ctx context.Context, s *v1.PostgresClassSpec) (*unstructured.Unstructured, error) {
	key := types.NamespacedName{Namespace: s.ClusterNamespace, Name: s.ClusterName}
	c, err := get(ctx, p.Client, gvkCluster, key)
	switch {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return nil, deps.Errorf(v1.ReasonOperatorMissing, "CNPG Cluster %s not found", key)
	case err != nil:
		return nil, deps.Errorf(v1.ReasonDependencyFailed, "reading CNPG Cluster %s: %v", key, err)
	}
	if on, found, _ := unstructured.NestedBool(c.Object, "spec", "enableSuperuserAccess"); !found || !on {
		return nil, deps.Errorf(v1.ReasonDependencyFailed,
			"CNPG Cluster %s has enableSuperuserAccess disabled; stackyard needs it to harden and drop databases", key)
	}
	if condTrue(c, "Ready") {
		return c, nil
	}
	return nil, deps.Errorf(v1.ReasonOperatorMissing, "CNPG Cluster %s is not ready", key)
}

// applied reports whether the CNPG controller has applied the current spec of
// a Database or DatabaseRole, and the message it gave when it has not.
func applied(u *unstructured.Unstructured) (bool, string) {
	ok, _, _ := unstructured.NestedBool(u.Object, "status", "applied")
	gen, _, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration")
	msg, _, _ := unstructured.NestedString(u.Object, "status", "message")
	return ok && gen == u.GetGeneration(), msg
}

func owned(u *unstructured.Unstructured, env *v1.Environment) bool {
	return u.GetLabels()[labelEnvUID] == string(env.UID)
}

func labels(env *v1.Environment) map[string]string {
	return map[string]string{labelEnvUID: string(env.UID), "app.kubernetes.io/managed-by": "stackyard"}
}

// Provision creates the role, then the database, then hardens it, and returns
// the binding once everything is applied.
func (p *Provider) Provision(ctx context.Context, req deps.Request) (map[string][]byte, error) {
	s := req.Class.Spec.Postgres
	if s.Connection != nil {
		return p.provisionDirect(ctx, req)
	}
	name := nameOf(req)

	pw, _, err := p.password(ctx, s.ClusterNamespace, name, req.Env)
	if err != nil {
		return nil, err
	}
	role, wait, err := p.ensureRole(ctx, s, name, req.Env)
	if err != nil {
		return nil, err
	}
	if role == nil {
		return nil, &deps.PendingError{Message: wait}
	}
	if ok, msg := applied(role); !ok {
		return nil, p.waiting(role, "DatabaseRole "+name, msg)
	}
	db, wait, err := p.ensureDatabase(ctx, s, name, req.Env)
	if err != nil {
		return nil, err
	}
	if db == nil {
		return nil, &deps.PendingError{Message: wait}
	}
	if ok, msg := applied(db); !ok {
		return nil, p.waiting(db, "Database "+name, msg)
	}
	want, err := configHash(name, name, s, false)
	if err != nil {
		return nil, deps.Errorf(v1.ReasonDependencyFailed, "class settings: %v", err)
	}
	if db.GetAnnotations()[annConfigured] != want {
		sess, err := p.session(ctx, s)
		if err == nil {
			err = sess.harden(ctx, name, name, s)
		}
		if err != nil {
			return nil, deps.Errorf(v1.ReasonDependencyFailed, "configuring database %s: %v", name, err)
		}
		orig := db.DeepCopy()
		ann := db.GetAnnotations()
		if ann == nil {
			ann = map[string]string{}
		}
		ann[annConfigured] = want
		db.SetAnnotations(ann)
		if err := p.Client.Patch(ctx, db, client.MergeFrom(orig)); err != nil {
			return nil, deps.Errorf(v1.ReasonDependencyFailed, "recording configuration of %s: %v", name, err)
		}
	}
	ca, err := p.caCert(ctx, s)
	if err != nil {
		return nil, deps.Errorf(v1.ReasonDependencyFailed, "%v", err)
	}
	return BindingData(s, name, pw, ca), nil
}

func (p *Provider) timeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return DefaultTimeout
}

// old reports whether u has existed for longer than the timeout. A CR with no
// creation time (not yet stamped) is never old.
func (p *Provider) old(u *unstructured.Unstructured) bool {
	created := u.GetCreationTimestamp().Time
	return !created.IsZero() && p.now().Sub(created) > p.timeout()
}

// waiting reports an unapplied CR as provisioning, or as failed once it has
// been unapplied for longer than the timeout.
func (p *Provider) waiting(u *unstructured.Unstructured, what, msg string) error {
	timeout := p.timeout()
	if msg == "" {
		msg = "not applied yet"
	}
	if p.old(u) {
		return deps.Errorf(v1.ReasonDependencyFailed, "%s was not applied within %s: %s", what, timeout, msg)
	}
	return &deps.PendingError{Message: what + ": " + msg}
}

// password returns the role's password, generating the Secret on first use.
// applied reports that the Secret carries the direct-mode mark: the role has
// this password (a Secret made now is never marked).
func (p *Provider) password(ctx context.Context, ns, name string, env *v1.Environment) (pw string, applied bool, err error) {
	key := types.NamespacedName{Namespace: ns, Name: PasswordSecretName(name)}
	var s corev1.Secret
	err = p.Reader.Get(ctx, key, &s)
	if apierrors.IsNotFound(err) {
		b := make([]byte, 24)
		if _, err := rand.Read(b); err != nil {
			return "", false, deps.Errorf(v1.ReasonDependencyFailed, "generating password: %v", err)
		}
		s = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns, Labels: labels(env)},
			Type:       corev1.SecretTypeBasicAuth,
			Data:       map[string][]byte{"username": []byte(name), "password": []byte(hex.EncodeToString(b))},
		}
		err = p.Client.Create(ctx, &s)
		if apierrors.IsAlreadyExists(err) { // another reconcile won the race: use its password
			err = p.Reader.Get(ctx, key, &s)
		}
	}
	if err != nil {
		return "", false, deps.Errorf(v1.ReasonDependencyFailed, "password Secret %s: %v", key, err)
	}
	if s.Labels[labelEnvUID] != string(env.UID) || len(s.Data["password"]) == 0 {
		return "", false, deps.Errorf(v1.ReasonDependencyFailed, "Secret %s exists but is not this environment's role password", key)
	}
	return string(s.Data["password"]), s.Annotations[annPasswordApplied] == "true", nil
}

func newObj(gvk schema.GroupVersionKind, ns, name string, env *v1.Environment, spec map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(ns)
	u.SetName(name)
	u.SetLabels(labels(env))
	return u
}
