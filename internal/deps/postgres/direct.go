package postgres

// Direct mode: the class names an admin connection Secret instead of a
// CloudNativePG cluster, so any PostgreSQL the manager can reach works (Cloud
// SQL, AlloyDB, RDS, a plain server). Everything is plain SQL over that
// connection, as a role that is a superuser or has CREATEROLE and CREATEDB:
// no operator, no SUPERUSER-only statements.
//
// Ownership of what exists on the instance is recorded in PostgreSQL itself:
// the environment's role carries the comment "stackyard:<environment uid>"
// and its database the comment "stackyard:cfg:<hash>" (the hardening already
// applied). The role is dropped only if its comment carries the mark; the
// database only if the environment's role owns it.

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/deps"
)

const (
	roleMark = "stackyard:"     // role comment prefix; the rest is the environment UID
	cfgMark  = "stackyard:cfg:" // database comment prefix; the rest is configHash

	// sqlstateObjectInUse is "source database is being accessed by other users".
	sqlstateObjectInUse = "55006"
	// scramIterations is PostgreSQL's own default for scram_iterations.
	scramIterations = 4096
)

const (
	// Everything is schema-qualified: see adminSearchPath.
	qWho = `SELECT current_user::text, r.rolsuper, r.rolcreaterole, r.rolcreatedb, pg_catalog.current_setting('server_version_num')::int
FROM pg_catalog.pg_roles r WHERE r.rolname = current_user`
	qRoleInfo = `SELECT coalesce(pg_catalog.shobj_description(r.oid, 'pg_authid'), ''), r.rolconnlimit::bigint FROM pg_catalog.pg_roles r WHERE r.rolname = $1`
	qDBInfo   = `SELECT o.rolname::text, coalesce(pg_catalog.shobj_description(d.oid, 'pg_database'), '')
FROM pg_catalog.pg_database d JOIN pg_catalog.pg_roles o ON o.oid = d.datdba WHERE d.datname = $1`
	// qAdmission reads max_connections, superuser_reserved_connections,
	// reserved_connections (PostgreSQL 16+, 0 below) and the connection limits
	// already handed out to other stackyard roles.
	qAdmission = `SELECT pg_catalog.current_setting('max_connections')::bigint, pg_catalog.current_setting('superuser_reserved_connections')::bigint,
coalesce(pg_catalog.current_setting('reserved_connections', true), '0')::bigint,
coalesce((SELECT pg_catalog.sum(r.rolconnlimit) FROM pg_catalog.pg_roles r
  WHERE r.rolname <> $1 AND r.rolconnlimit > 0 AND pg_catalog.shobj_description(r.oid, 'pg_authid') LIKE 'stackyard:%'), 0)::bigint`
	// qPublicConnect lists the other databases the role can still CONNECT to.
	qPublicConnect = `SELECT coalesce(pg_catalog.array_agg(datname::text ORDER BY datname), '{}') FROM pg_catalog.pg_database
WHERE (pg_catalog.has_database_privilege($1, oid, 'CONNECT') OR pg_catalog.has_database_privilege($1, oid, 'TEMPORARY')) AND datname <> $1`

	// minDirectVersion: before PostgreSQL 15 PUBLIC may create in the public
	// schema of every existing database, which a non-owner admin cannot revoke.
	minDirectVersion = 150000
)

// unverifiedNotice is shown when the PUBLIC check itself failed.
const unverifiedNotice = "could not verify PUBLIC access to the other databases on the instance"

// noticeKey identifies one dependency of one environment.
type noticeKey struct {
	uid types.UID
	dep string
}

func keyOf(req deps.Request) noticeKey { return noticeKey{req.Env.UID, req.Dep.Name} }

// publicConnectNotice names the databases PUBLIC still lets the role CONNECT to
// or create temp objects in.
func publicConnectNotice(dbs []string) string {
	more := ""
	if len(dbs) > 10 {
		dbs, more = dbs[:10], " and more"
	}
	return "PUBLIC can still CONNECT to (or create temp objects in) databases on the instance besides the environment's own (" + strings.Join(dbs, ", ") + more + "); " +
		"if no other application needs that, revoke it as the instance owner (REVOKE CONNECT, TEMPORARY ON DATABASE <name> FROM PUBLIC)"
}

// admin is the parsed admin connection Secret.
type admin struct {
	host, port, user, password, db, serverName, sslmode string
	ca                                                  []byte
}

// readAdmin reads and validates the admin Secret. The Secret is read on every
// call (never cached), so a rotated password is picked up.
func (p *Provider) readAdmin(ctx context.Context, c *v1.PostgresConnection) (*admin, error) {
	key := types.NamespacedName{Namespace: c.SecretNamespace, Name: c.SecretName}
	var sec corev1.Secret
	if err := p.Reader.Get(ctx, key, &sec); err != nil {
		return nil, deps.Errorf(v1.ReasonDependencyFailed, "reading admin Secret %s: %v", key, err)
	}
	val := func(k string) string { return strings.TrimSpace(string(sec.Data[k])) }
	a := &admin{host: val("host"), port: val("port"), user: val("username"), db: val("database"), serverName: val("tlsServerName"), sslmode: val("sslmode"),
		password: strings.TrimRight(string(sec.Data["password"]), "\r\n"), ca: sec.Data["ca.crt"]}
	for k, v := range map[string]string{"host": a.host, "username": a.user, "password": a.password, "ca.crt": string(a.ca)} {
		if v == "" {
			return nil, deps.Errorf(v1.ReasonDependencyFailed, "admin Secret %s has no %q", key, k)
		}
	}
	if a.port == "" {
		a.port = "5432"
	}
	if n, err := strconv.Atoi(a.port); err != nil || n < 1 || n > 65535 {
		return nil, deps.Errorf(v1.ReasonDependencyFailed, "admin Secret %s: port %q is not a port number", key, a.port)
	}
	if a.db == "" {
		a.db = "postgres"
	}
	switch a.sslmode {
	case "":
		a.sslmode = sslVerifyFull
	case sslVerifyFull, sslVerifyCA:
	default:
		return nil, deps.Errorf(v1.ReasonDependencyFailed, "admin Secret %s: sslmode %q is not supported (use %s or %s)", key, a.sslmode, sslVerifyFull, sslVerifyCA)
	}
	return a, nil
}

func (a *admin) session(p *Provider) *session {
	return &session{dial: p.dial(), ca: a.ca, serverName: a.serverName, maint: a.db, shared: []string{a.db}, direct: true,
		dsn: func(db string) string {
			// CREATE DATABASE copies a template: give it more room than the other statements.
			q := url.Values{"sslmode": {a.sslmode}, "connect_timeout": {"10"}, "application_name": {"stackyard"},
				"statement_timeout": {"300s"}, "lock_timeout": {"10s"}, "search_path": {adminSearchPath}}
			return (&url.URL{Scheme: "postgres", User: url.UserPassword(a.user, a.password), Host: net.JoinHostPort(a.host, a.port), Path: "/" + db, RawQuery: q.Encode()}).String()
		}}
}

func targetKey(c *v1.PostgresConnection) string {
	return "direct/" + c.SecretNamespace + "/" + c.SecretName
}

// bindingData is the binding Secret: the instance's address and CA come from
// the admin Secret, the credentials are the environment's own.
func (a *admin) bindingData(name, password string) map[string][]byte {
	return map[string][]byte{
		"host": []byte(a.host), "port": []byte(a.port), "dbname": []byte(name), "username": []byte(name), "password": []byte(password),
		"uri": []byte(uri(name, password, a.host, a.port, name, a.sslmode)), "ca.crt": a.ca,
	}
}

type who struct {
	user                        string
	super, createRole, createDB bool
	version                     int
}

func queryWho(ctx context.Context, c conn) (w who, err error) {
	err = c.QueryRow(ctx, qWho).Scan(&w.user, &w.super, &w.createRole, &w.createDB, &w.version)
	return w, err
}

type roleInfo struct {
	exists  bool
	comment string
	limit   int64
}

func queryRole(ctx context.Context, c conn, name string) (ri roleInfo, err error) {
	ri.exists, err = lookup(ctx, c, qRoleInfo, name, &ri.comment, &ri.limit)
	return ri, err
}

type dbInfo struct {
	exists         bool
	owner, comment string
}

func queryDB(ctx context.Context, c conn, name string) (di dbInfo, err error) {
	di.exists, err = lookup(ctx, c, qDBInfo, name, &di.owner, &di.comment)
	return di, err
}

// grantStatement makes the admin role a full member of role. From PostgreSQL
// 16 the implicit grant to the creator carries only ADMIN, which is not enough
// for CREATE DATABASE ... OWNER, REVOKE, pg_terminate_backend or DROP OWNED.
func grantStatement(role, to string, version int) string {
	q := "GRANT " + ident(role) + " TO " + ident(to)
	if version >= 160000 {
		q += " WITH INHERIT TRUE, SET TRUE"
	}
	return q
}

// scramVerifier is the SCRAM-SHA-256 verifier PostgreSQL stores for password,
// so the statements carry (and the server's logs can show) the verifier and
// never the password.
func scramVerifier(password string, salt []byte) (string, error) {
	salted, err := pbkdf2.Key(sha256.New, password, salt, scramIterations, sha256.Size)
	if err != nil {
		return "", err
	}
	mac := func(key []byte, msg string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(msg))
		return h.Sum(nil)
	}
	stored := sha256.Sum256(mac(salted, "Client Key"))
	b64 := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", scramIterations, b64(salt), b64(stored[:]), b64(mac(salted, "Server Key"))), nil
}

func newVerifier(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	return scramVerifier(password, salt)
}

// createRoleStatement creates the role and records ownership in one
// multi-statement query, which PostgreSQL runs as a single transaction: there
// is no moment where the role exists without its comment.
func createRoleStatement(name, uid, verifier string, limit int64) string {
	return fmt.Sprintf("CREATE ROLE %s LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS CONNECTION LIMIT %d PASSWORD %s; COMMENT ON ROLE %s IS %s",
		ident(name), limit, literal(verifier), ident(name), literal(roleMark+uid))
}

func alterRoleStatement(name, verifier string, limit int64) string {
	return fmt.Sprintf("ALTER ROLE %s CONNECTION LIMIT %d PASSWORD %s", ident(name), limit, literal(verifier))
}

func failSQL(what string, err error) error {
	return deps.Errorf(v1.ReasonDependencyFailed, "%s: %v", what, err)
}

// Notice returns a warning to show next to a ready dependency: PUBLIC can
// still connect to other databases of the instance, which direct mode leaves
// alone by design. It does no I/O.
func (p *Provider) Notice(req deps.Request) string {
	n, _ := p.notices.Load(keyOf(req))
	s, _ := n.(string)
	return s
}

// admit checks that a role with the class's connection limit fits next to the
// stackyard roles already on the instance and the reserves.
func admitDirect(ctx context.Context, c conn, s *v1.PostgresClassSpec, self string) error {
	var maxConns, super, reserved, used int64
	if err := c.QueryRow(ctx, qAdmission, self).Scan(&maxConns, &super, &reserved, &used); err != nil {
		return deps.Errorf(v1.ReasonDependencyFailed, "reading connection budget: %v", err)
	}
	return Admit(maxConns, super+reserved+classReserve(s), used, connLimit(s))
}

func (p *Provider) provisionDirect(ctx context.Context, req deps.Request) (map[string][]byte, error) {
	s := req.Class.Spec.Postgres
	name, uid := Name(req.Env.UID), string(req.Env.UID)

	a, err := p.readAdmin(ctx, s.Connection)
	if err != nil {
		return nil, err
	}
	pw, applied, err := p.password(ctx, s.Connection.SecretNamespace, name, req.Env)
	if err != nil {
		return nil, err
	}
	// One provisioner at a time per instance: admission and template copies
	// must not interleave.
	// ponytail: the lock is per process; run one manager (leader election) per instance.
	defer p.lock(targetKey(s.Connection))()

	sess := a.session(p)
	c, err := sess.open(ctx, a.db)
	if err != nil {
		return nil, deps.Errorf(v1.ReasonDependencyFailed, "%v", err)
	}
	defer closeConn(c)

	w, err := queryWho(ctx, c)
	if err != nil {
		return nil, failSQL("reading the admin role's privileges", err)
	}
	if !w.super && !(w.createRole && w.createDB) {
		return nil, deps.Errorf(v1.ReasonDependencyFailed, "admin role %q needs SUPERUSER or both CREATEROLE and CREATEDB", w.user)
	}
	if w.version < minDirectVersion {
		return nil, deps.Errorf(v1.ReasonDependencyFailed, "PostgreSQL %d is not supported in direct mode: before 15 PUBLIC can create in the public schema of every existing database and the admin role cannot revoke it (use PostgreSQL 15 or later)", w.version/10000)
	}

	ri, err := queryRole(ctx, c, name)
	if err != nil {
		return nil, failSQL("reading role "+name, err)
	}
	if ri.exists && ri.comment != roleMark+uid {
		return nil, deps.Errorf(v1.ReasonDependencyFailed, "role %s already exists on the instance and is not managed by this environment (its comment is %q)", name, ri.comment)
	}
	di, err := queryDB(ctx, c, name)
	if err != nil {
		return nil, failSQL("reading database "+name, err)
	}
	if di.exists && di.owner != name {
		return nil, deps.Errorf(v1.ReasonDependencyFailed, "database %s already exists on the instance and is owned by %q, not by this environment's role", name, di.owner)
	}
	drift := ri.exists && ri.limit != connLimit(s)
	if !ri.exists || drift {
		if err := admitDirect(ctx, c, s, name); err != nil {
			return nil, err
		}
	}
	// The role is written only when it is new, its limit drifted or its
	// password was never applied (rotation, a Secret lost, a crash before the
	// mark): not on every reconcile.
	if !ri.exists || drift || !applied {
		verifier, err := newVerifier(pw)
		if err != nil {
			return nil, deps.Errorf(v1.ReasonDependencyFailed, "hashing password: %v", err)
		}
		stmt := alterRoleStatement(name, verifier, connLimit(s))
		if !ri.exists {
			stmt = createRoleStatement(name, uid, verifier, connLimit(s))
		}
		if _, err := c.Exec(ctx, stmt); err != nil {
			return nil, failSQL("configuring role "+name, err)
		}
	}
	if !applied {
		// Only now does the role have the Secret's password.
		if err := p.markPasswordApplied(ctx, s.Connection.SecretNamespace, name, req.Env); err != nil {
			return nil, err
		}
	}
	if !w.super {
		if _, err := c.Exec(ctx, grantStatement(name, w.user, w.version)); err != nil {
			return nil, failSQL("granting role "+name+" to the admin role", err)
		}
	}

	if !di.exists {
		q := "CREATE DATABASE " + ident(name) + " OWNER " + ident(name)
		if s.Template != "" {
			q += " TEMPLATE " + ident(s.Template)
		}
		if _, err := c.Exec(ctx, q); err != nil {
			var pe *pgconn.PgError
			if errors.As(err, &pe) && pe.Code == sqlstateObjectInUse {
				return nil, &deps.PendingError{Message: fmt.Sprintf("template %s is in use by another session; retrying", s.Template)}
			}
			return nil, failSQL("creating database "+name, err)
		}
	}

	want, err := configHash(name, name, s, true)
	if err != nil {
		return nil, deps.Errorf(v1.ReasonDependencyFailed, "class settings: %v", err)
	}
	if di.comment != cfgMark+want {
		if err := sess.harden(ctx, name, name, s); err != nil {
			return nil, failSQL("configuring database "+name, err)
		}
		if _, err := c.Exec(ctx, "COMMENT ON DATABASE "+ident(name)+" IS "+literal(cfgMark+want)); err != nil {
			return nil, failSQL("recording configuration of "+name, err)
		}
	}

	// PUBLIC's access to the instance's other databases is left alone (they
	// may belong to other applications): say so, but do not fail. Isolation
	// between environments does not depend on it. If the check itself fails
	// the previous notice stays, plus a note that it could not be verified.
	var open []string
	switch err := c.QueryRow(ctx, qPublicConnect, name).Scan(&open); {
	case err != nil:
		prev, _ := p.notices.Load(keyOf(req))
		n, _ := prev.(string)
		if !strings.Contains(n, unverifiedNotice) {
			n = strings.TrimPrefix(n+"; "+unverifiedNotice, "; ")
		}
		p.notices.Store(keyOf(req), n)
	case len(open) > 0:
		p.notices.Store(keyOf(req), publicConnectNotice(open))
	default:
		p.notices.Delete(keyOf(req))
	}
	return a.bindingData(name, pw), nil
}

// deprovisionDirect removes the database, then the role, then the password
// Secret. The role is dropped only if its comment carries the mark; the database only if the environment's role owns it.
func (p *Provider) deprovisionDirect(ctx context.Context, req deps.Request) error {
	s := req.Class.Spec.Postgres
	name, uid := Name(req.Env.UID), string(req.Env.UID)
	defer p.notices.Delete(keyOf(req))
	a, err := p.readAdmin(ctx, s.Connection)
	if err != nil {
		return err // without the admin connection the role and database cannot be dropped
	}
	if err := func() error {
		defer p.lock(targetKey(s.Connection))()
		sess := a.session(p)
		c, err := sess.open(ctx, a.db)
		if err != nil {
			return deps.Errorf(v1.ReasonDependencyFailed, "%v", err)
		}
		defer closeConn(c)
		ri, err := queryRole(ctx, c, name)
		if err != nil {
			return failSQL("reading role "+name, err)
		}
		di, err := queryDB(ctx, c, name)
		if err != nil {
			return failSQL("reading database "+name, err)
		}
		if !ri.exists || ri.comment != roleMark+uid {
			if di.exists {
				// Not ours to drop, and the password Secret is the record that
				// this environment once provisioned: keep it, and say what is left.
				return deps.Errorf(v1.ReasonDependencyFailed, "database %s exists on the instance but this environment's role does not own it (the role is missing or not managed by this environment); it is left in place: drop it by hand, or set the orphan-on-delete annotation on the Environment to release it", name)
			}
			return nil // nothing of ours
		}
		w, err := queryWho(ctx, c)
		if err != nil {
			return failSQL("reading the admin role's privileges", err)
		}
		if !w.super {
			if err := execAll(ctx, c, grantStatement(name, w.user, w.version)); err != nil {
				return failSQL("granting role "+name+" to the admin role", err)
			}
		}
		if di.exists && di.owner == name {
			if err := execAll(ctx, c, dropStatements(name)...); err != nil {
				return failSQL("dropping database "+name, err)
			}
		}
		if err := sess.dropOwned(ctx, name); err != nil {
			return failSQL("dropping privileges of role "+name, err)
		}
		if err := execAll(ctx, c, "DROP ROLE "+ident(name)); err != nil {
			return failSQL("dropping role "+name, err)
		}
		return nil
	}(); err != nil {
		return err
	}
	return p.deletePassword(ctx, s.Connection.SecretNamespace, name, req.Env)
}

func (p *Provider) existingDirect(ctx context.Context, req deps.Request) ([]string, error) {
	s := req.Class.Spec.Postgres
	name, uid := Name(req.Env.UID), string(req.Env.UID)
	p.notices.Delete(keyOf(req)) // Existing lists what an orphaned environment leaves behind
	var out []string
	sec, err := p.ownedPassword(ctx, s.Connection.SecretNamespace, name, req.Env)
	if err != nil {
		return out, err
	}
	if sec != nil {
		out = append(out, "Secret "+sec.Namespace+"/"+sec.Name)
	}
	a, err := p.readAdmin(ctx, s.Connection)
	if err != nil {
		return out, err
	}
	c, err := a.session(p).open(ctx, a.db)
	if err != nil {
		return out, err
	}
	defer closeConn(c)
	ri, err := queryRole(ctx, c, name)
	if err != nil || !ri.exists || ri.comment != roleMark+uid {
		return out, err
	}
	out = append(out, fmt.Sprintf("Role %s on %s", name, net.JoinHostPort(a.host, a.port)))
	if di, err := queryDB(ctx, c, name); err != nil {
		return out, err
	} else if di.exists && di.owner == name {
		out = append(out, "Database "+name)
	}
	return out, nil
}
