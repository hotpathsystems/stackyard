package postgres

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/deps"
)

// ensure returns the CR at key. When it is absent, create runs (it may ask to
// wait, with a non-empty message, instead of creating) and the CR is read
// back. A CR that exists but belongs to another environment is a failure.
func (p *Provider) ensure(ctx context.Context, gvk schema.GroupVersionKind, key types.NamespacedName, env *v1.Environment,
	create func() (wait string, err error)) (*unstructured.Unstructured, string, error) {
	got, err := get(ctx, p.Client, gvk, key)
	switch {
	case err == nil:
		if !owned(got, env) {
			return nil, "", deps.Errorf(v1.ReasonDependencyFailed, "%s %s exists and belongs to another environment", gvk.Kind, key)
		}
		return got, "", nil
	case !apierrors.IsNotFound(err):
		return nil, "", deps.Errorf(v1.ReasonDependencyFailed, "reading %s %s: %v", gvk.Kind, key, err)
	}
	if wait, err := create(); err != nil || wait != "" {
		return nil, wait, err
	}
	if got, err = get(ctx, p.Client, gvk, key); err != nil {
		return nil, "", deps.Errorf(v1.ReasonDependencyFailed, "reading %s %s: %v", gvk.Kind, key, err)
	}
	return got, "", nil
}

func (p *Provider) create(ctx context.Context, u *unstructured.Unstructured) error {
	if err := p.Client.Create(ctx, u); err != nil && !apierrors.IsAlreadyExists(err) {
		return deps.Errorf(v1.ReasonDependencyFailed, "creating %s %s: %v", u.GetKind(), client.ObjectKeyFromObject(u), err)
	}
	return nil
}

func admitKey(s *v1.PostgresClassSpec) string {
	return "admit/" + s.ClusterNamespace + "/" + s.ClusterName
}

func (p *Provider) ensureRole(ctx context.Context, s *v1.PostgresClassSpec, name string, env *v1.Environment) (*unstructured.Unstructured, string, error) {
	key := types.NamespacedName{Namespace: s.ClusterNamespace, Name: objName(name)}
	role, wait, err := p.ensure(ctx, gvkRole, key, env, func() (string, error) {
		// Creating a role claims connections, so check and claim under one lock.
		// ponytail: the lock is per process; run one manager (leader election) per cluster.
		defer p.lock(admitKey(s))()
		if err := p.admit(ctx, s, key.Name); err != nil {
			return "", err
		}
		return "", p.create(ctx, newObj(gvkRole, key.Namespace, key.Name, env, map[string]any{
			"cluster":                   map[string]any{"name": s.ClusterName},
			"name":                      name,
			"ensure":                    "present",
			"login":                     true,
			"superuser":                 false,
			"createdb":                  false,
			"createrole":                false,
			"replication":               false,
			"bypassrls":                 false,
			"connectionLimit":           connLimit(s),
			"passwordSecret":            map[string]any{"name": passwordSecretName(name)},
			"databaseRoleReclaimPolicy": "delete",
		}))
	})
	if err != nil || role == nil {
		return role, wait, err
	}
	// Drift: the class's connectionLimit changed since the role was created.
	if cur, _, _ := unstructured.NestedInt64(role.Object, "spec", "connectionLimit"); cur != connLimit(s) {
		defer p.lock(admitKey(s))()
		if err := p.admit(ctx, s, key.Name); err != nil {
			return nil, "", err
		}
		orig := role.DeepCopy()
		if err := unstructured.SetNestedField(role.Object, connLimit(s), "spec", "connectionLimit"); err != nil {
			return nil, "", deps.Errorf(v1.ReasonDependencyFailed, "%v", err)
		}
		if err := p.Client.Patch(ctx, role, client.MergeFrom(orig)); err != nil {
			return nil, "", deps.Errorf(v1.ReasonDependencyFailed, "updating DatabaseRole %s: %v", key, err)
		}
	}
	return role, "", nil
}

// admit sums the connection limits of the stackyard roles already on the
// cluster (not counting self, or roles being deleted) and checks that this
// one fits next to them and the reserves.
func (p *Provider) admit(ctx context.Context, s *v1.PostgresClassSpec, self string) error {
	cluster, err := p.cluster(ctx, s)
	if err != nil {
		return err
	}
	maxConns, err := MaxConnections(cluster)
	if err != nil {
		return deps.Errorf(v1.ReasonDependencyFailed, "%v", err)
	}
	super, err := SuperuserReserved(cluster)
	if err != nil {
		return deps.Errorf(v1.ReasonDependencyFailed, "%v", err)
	}
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(cnpg.WithKind("DatabaseRoleList"))
	if err := p.Client.List(ctx, &list, client.InNamespace(s.ClusterNamespace), client.MatchingLabels{"app.kubernetes.io/managed-by": "stackyard"}); err != nil {
		return deps.Errorf(v1.ReasonDependencyFailed, "listing DatabaseRoles: %v", err)
	}
	var used int64
	for _, r := range list.Items {
		if c, _, _ := unstructured.NestedString(r.Object, "spec", "cluster", "name"); c != s.ClusterName || r.GetName() == self || !r.GetDeletionTimestamp().IsZero() {
			continue
		}
		n, _, _ := unstructured.NestedInt64(r.Object, "spec", "connectionLimit")
		used += n
	}
	return Admit(maxConns, super+classReserve(s), used, connLimit(s))
}

func (p *Provider) ensureDatabase(ctx context.Context, s *v1.PostgresClassSpec, name string, env *v1.Environment) (*unstructured.Unstructured, string, error) {
	key := types.NamespacedName{Namespace: s.ClusterNamespace, Name: objName(name)}
	return p.ensure(ctx, gvkDatabase, key, env, func() (string, error) {
		spec := map[string]any{
			"cluster":               map[string]any{"name": s.ClusterName},
			"name":                  name,
			"owner":                 name,
			"ensure":                "present",
			"databaseReclaimPolicy": "delete",
		}
		if s.Template != "" {
			// CREATE DATABASE ... TEMPLATE needs the template idle, so copies of
			// one template go one at a time: wait while another is still unapplied.
			defer p.lock("template/" + s.ClusterNamespace + "/" + s.ClusterName + "/" + s.Template)()
			var list unstructured.UnstructuredList
			list.SetGroupVersionKind(cnpg.WithKind("DatabaseList"))
			if err := p.Client.List(ctx, &list, client.InNamespace(s.ClusterNamespace)); err != nil {
				return "", deps.Errorf(v1.ReasonDependencyFailed, "listing Databases: %v", err)
			}
			for _, d := range list.Items {
				t, _, _ := unstructured.NestedString(d.Object, "spec", "template")
				if ok, _ := applied(&d); t != s.Template || ok || !d.GetDeletionTimestamp().IsZero() || d.GetName() == key.Name {
					continue
				}
				// A copy stuck for longer than the timeout is its own environment's
				// problem (it reports DependencyFailed): it must not block everyone else.
				if p.old(&d) {
					continue
				}
				return fmt.Sprintf("template %s is being copied for another environment (Database %s)", s.Template, d.GetName()), nil
			}
			spec["template"] = s.Template
		}
		return "", p.create(ctx, newObj(gvkDatabase, key.Namespace, key.Name, env, spec))
	})
}

// caCert reads ca.crt from the cluster's <cluster>-ca Secret.
func (p *Provider) caCert(ctx context.Context, s *v1.PostgresClassSpec) ([]byte, error) {
	key := types.NamespacedName{Namespace: s.ClusterNamespace, Name: s.ClusterName + "-ca"}
	var sec corev1.Secret
	if err := p.Reader.Get(ctx, key, &sec); err != nil {
		return nil, fmt.Errorf("reading Secret %s: %w", key, err)
	}
	if len(sec.Data["ca.crt"]) == 0 {
		return nil, fmt.Errorf("secret %s has no ca.crt", key)
	}
	return sec.Data["ca.crt"], nil
}

// session reads the cluster's superuser and CA Secrets. Connections verify
// the server certificate against the CA and the read-write Service name.
func (p *Provider) session(ctx context.Context, s *v1.PostgresClassSpec) (*session, error) {
	key := types.NamespacedName{Namespace: s.ClusterNamespace, Name: s.ClusterName + "-superuser"}
	var sec corev1.Secret
	if err := p.Reader.Get(ctx, key, &sec); err != nil {
		return nil, fmt.Errorf("reading Secret %s: %w", key, err)
	}
	user, pw := string(sec.Data["username"]), string(sec.Data["password"])
	if user == "" || pw == "" {
		return nil, fmt.Errorf("secret %s has no username or password", key)
	}
	ca, err := p.caCert(ctx, s)
	if err != nil {
		return nil, err
	}
	h := host(s.ClusterName, s.ClusterNamespace)
	return &session{dial: p.dial(), ca: ca, maint: "postgres", shared: []string{"postgres", "template1"}, dsn: func(db string) string {
		q := url.Values{"sslmode": {"verify-full"}, "connect_timeout": {"10"}, "application_name": {"stackyard"},
			"statement_timeout": {"60s"}, "lock_timeout": {"10s"}, "search_path": {adminSearchPath}}
		return (&url.URL{Scheme: "postgres", User: url.UserPassword(user, pw), Host: net.JoinHostPort(h, strconv.Itoa(port)), Path: "/" + db, RawQuery: q.Encode()}).String()
	}}, nil
}

// reclaimField is the spec field that decides whether deleting a CR drops what it manages.
func reclaimField(gvk schema.GroupVersionKind) string {
	if gvk == gvkRole {
		return "databaseRoleReclaimPolicy"
	}
	return "databaseReclaimPolicy"
}

func pending(gvk schema.GroupVersionKind, name, doing string, u *unstructured.Unstructured) error {
	msg, _, _ := unstructured.NestedString(u.Object, "status", "message")
	if msg != "" {
		msg = ": " + msg
	}
	return fmt.Errorf("%w: %s %s %s%s", deps.ErrPending, gvk.Kind, name, doing, msg)
}

// retain makes sure a CR will not drop what it manages when it is deleted (the
// SQL side does that, with FORCE and in the right order): it switches the
// reclaim policy to retain and waits for CNPG to have seen that. It returns
// the CR once that holds, or nil when there is no CR of ours.
func (p *Provider) retain(ctx context.Context, gvk schema.GroupVersionKind, key types.NamespacedName, env *v1.Environment) (*unstructured.Unstructured, error) {
	u, err := get(ctx, p.Client, gvk, key)
	switch {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return nil, nil
	case err != nil:
		return nil, deps.Errorf(v1.ReasonDependencyFailed, "reading %s: %v", gvk.Kind, err)
	case !owned(u, env):
		return nil, nil // not ours: never touch another environment's object
	case !u.GetDeletionTimestamp().IsZero():
		return u, nil // already finalizing: CNPG has its policy
	}
	if got, _, _ := unstructured.NestedString(u.Object, "spec", reclaimField(gvk)); got != "retain" {
		orig := u.DeepCopy()
		if err := unstructured.SetNestedField(u.Object, "retain", "spec", reclaimField(gvk)); err != nil {
			return nil, deps.Errorf(v1.ReasonDependencyFailed, "%v", err)
		}
		if err := p.Client.Patch(ctx, u, client.MergeFrom(orig)); err != nil {
			return nil, deps.Errorf(v1.ReasonDependencyFailed, "patching %s: %v", gvk.Kind, err)
		}
		return nil, pending(gvk, key.Name, "is being switched to reclaim policy retain", u)
	}
	if ok, _ := applied(u); !ok {
		return nil, pending(gvk, key.Name, "has not applied reclaim policy retain yet", u)
	}
	return u, nil
}

// remove deletes u and reports pending until it is gone.
func (p *Provider) remove(ctx context.Context, u *unstructured.Unstructured) error {
	if err := p.Client.Delete(ctx, u, client.Preconditions{UID: ptr.To(u.GetUID())}); client.IgnoreNotFound(err) != nil {
		return deps.Errorf(v1.ReasonDependencyFailed, "deleting %s: %v", u.GetKind(), err)
	}
	return pending(u.GroupVersionKind(), u.GetName(), "is being deleted", u)
}

// Deprovision tears down in this order, every step idempotent (each call
// starts from the top, so a crash anywhere resumes):
//  1. Database CR to reclaim policy retain, so CNPG will not run its own, weaker DROP;
//  2. SQL: stop connections, terminate sessions, DROP DATABASE ... WITH (FORCE);
//  3. delete the Database CR;
//  4. SQL: DROP OWNED BY the role in the shared databases;
//  5. DatabaseRole CR to retain, then deleted;
//  6. SQL: DROP ROLE IF EXISTS;
//  7. the password Secret.
//
// A CR that is still finalizing returns deps.ErrPending (with CNPG's own
// status message). The target comes from req.Class, which the controller
// restores from what was provisioned, not from the current class.
func (p *Provider) Deprovision(ctx context.Context, req deps.Request) error {
	s := req.Class.Spec.Postgres
	if s.Connection != nil {
		return p.deprovisionDirect(ctx, req)
	}
	name := Name(req.Env.UID)
	key := types.NamespacedName{Namespace: s.ClusterNamespace, Name: objName(name)}

	// With the Cluster gone there is no database or role left to drop.
	var sess *session
	switch _, err := get(ctx, p.Client, gvkCluster, types.NamespacedName{Namespace: s.ClusterNamespace, Name: s.ClusterName}); {
	case err == nil:
		var serr error
		if sess, serr = p.session(ctx, s); serr != nil {
			return deps.Errorf(v1.ReasonDependencyFailed, "%v", serr)
		}
	case !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err):
		return deps.Errorf(v1.ReasonDependencyFailed, "reading CNPG Cluster: %v", err)
	}
	sql := func(what string, f func(*session) error) error {
		if sess == nil {
			return nil
		}
		if err := f(sess); err != nil {
			return deps.Errorf(v1.ReasonDependencyFailed, "%s %s: %v", what, name, err)
		}
		return nil
	}

	db, err := p.retain(ctx, gvkDatabase, key, req.Env)
	if err != nil {
		return err
	}
	if err := sql("dropping database", func(s *session) error { return s.dropDatabase(ctx, name) }); err != nil {
		return err
	}
	if db != nil {
		return p.remove(ctx, db)
	}

	if err := sql("dropping privileges of role", func(s *session) error { return s.dropOwned(ctx, name) }); err != nil {
		return err
	}
	role, err := p.retain(ctx, gvkRole, key, req.Env)
	if err != nil {
		return err
	}
	if role != nil {
		return p.remove(ctx, role)
	}
	if err := sql("dropping role", func(s *session) error { return s.dropRole(ctx, name) }); err != nil {
		return err
	}

	return p.deletePassword(ctx, s.ClusterNamespace, name, req.Env)
}

// ownedPassword returns the environment's role password Secret, or nil when
// there is none or it is not this environment's.
func (p *Provider) ownedPassword(ctx context.Context, ns, name string, env *v1.Environment) (*corev1.Secret, error) {
	var sec corev1.Secret
	switch err := p.Reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: passwordSecretName(name)}, &sec); {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, deps.Errorf(v1.ReasonDependencyFailed, "reading password Secret: %v", err)
	case sec.Labels[labelEnvUID] != string(env.UID):
		return nil, nil
	}
	return &sec, nil
}

func (p *Provider) deletePassword(ctx context.Context, ns, name string, env *v1.Environment) error {
	sec, err := p.ownedPassword(ctx, ns, name, env)
	if err != nil || sec == nil {
		return err
	}
	if err := p.Client.Delete(ctx, sec); client.IgnoreNotFound(err) != nil {
		return deps.Errorf(v1.ReasonDependencyFailed, "deleting password Secret: %v", err)
	}
	return nil
}

// markPasswordApplied records on the password Secret that the role has its password.
func (p *Provider) markPasswordApplied(ctx context.Context, ns, name string, env *v1.Environment) error {
	sec, err := p.ownedPassword(ctx, ns, name, env)
	if err == nil && sec == nil {
		err = deps.Errorf(v1.ReasonDependencyFailed, "password Secret %s/%s disappeared", ns, passwordSecretName(name))
	}
	if err != nil {
		return err
	}
	orig := sec.DeepCopy()
	if sec.Annotations == nil {
		sec.Annotations = map[string]string{}
	}
	sec.Annotations[annPasswordApplied] = "true"
	if err := p.Client.Patch(ctx, sec, client.MergeFrom(orig)); err != nil {
		return deps.Errorf(v1.ReasonDependencyFailed, "marking password Secret %s/%s: %v", ns, sec.Name, err)
	}
	return nil
}

// Existing lists the CRs and Secret that exist for the environment.
func (p *Provider) Existing(ctx context.Context, req deps.Request) ([]string, error) {
	s := req.Class.Spec.Postgres
	if s.Connection != nil {
		return p.existingDirect(ctx, req)
	}
	name := Name(req.Env.UID)
	var out []string
	for _, gvk := range []schema.GroupVersionKind{gvkDatabase, gvkRole} {
		u, err := get(ctx, p.Client, gvk, types.NamespacedName{Namespace: s.ClusterNamespace, Name: objName(name)})
		switch {
		case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		case err != nil:
			return out, err
		case owned(u, req.Env):
			out = append(out, fmt.Sprintf("%s %s/%s (database %s)", gvk.Kind, s.ClusterNamespace, u.GetName(), name))
		}
	}
	var sec corev1.Secret
	switch err := p.Reader.Get(ctx, types.NamespacedName{Namespace: s.ClusterNamespace, Name: passwordSecretName(name)}, &sec); {
	case apierrors.IsNotFound(err):
	case err != nil:
		return out, err
	case sec.Labels[labelEnvUID] == string(req.Env.UID):
		out = append(out, "Secret "+s.ClusterNamespace+"/"+sec.Name)
	}
	return out, nil
}
