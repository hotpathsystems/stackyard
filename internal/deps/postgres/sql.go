package postgres

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

// hardenVersion is part of configHash: bump it when the hardening SQL changes
// so databases hardened by an older stackyard are hardened again.
const hardenVersion = "2"

// adminSearchPath is the search_path startup parameter every admin connection
// carries, in both modes. An environment's role owns its database, so it can
// ALTER DATABASE ... SET search_path and plant objects in public; a startup
// parameter outranks that setting, so nothing but pg_catalog (and the
// session's own temp tables) resolves for the admin. The SQL is
// schema-qualified as well.
const adminSearchPath = "pg_catalog,pg_temp"

// sslmode values a direct connection may use.
const (
	sslVerifyFull = "verify-full"
	sslVerifyCA   = "verify-ca"
)

// conn is the part of *pgx.Conn the provider uses.
type conn interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Close(ctx context.Context) error
}

// dial connects with dsn. With caPEM the server certificate is verified
// against it: for the DSN's sslmode=verify-ca the chain only, otherwise the
// chain and the name serverName (the DSN host when empty), as verify-full.
func dial(ctx context.Context, dsn string, caPEM []byte, serverName string) (conn, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	if len(caPEM) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("the CA certificate is not valid PEM")
		}
		if serverName == "" {
			serverName = cfg.Host
		}
		cfg.TLSConfig = &tls.Config{RootCAs: pool, ServerName: serverName, MinVersion: tls.VersionTLS12}
		if u, err := url.Parse(dsn); err == nil && u.Query().Get("sslmode") == sslVerifyCA {
			// The chain is checked, the name is not (a Cloud SQL server
			// certificate carries no usable name or IP).
			cfg.TLSConfig.InsecureSkipVerify = true
			cfg.TLSConfig.VerifyPeerCertificate = verifyChain(pool)
		}
	}
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// verifyChain checks the server's certificate chain against roots and nothing else.
func verifyChain(roots *x509.CertPool) func([][]byte, [][]*x509.Certificate) error {
	return func(raw [][]byte, _ [][]*x509.Certificate) error {
		if len(raw) == 0 {
			return errors.New("the server sent no certificate")
		}
		opts := x509.VerifyOptions{Roots: roots, Intermediates: x509.NewCertPool(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		var leaf *x509.Certificate
		for i, r := range raw {
			c, err := x509.ParseCertificate(r)
			if err != nil {
				return err
			}
			if i == 0 {
				leaf = c
			} else {
				opts.Intermediates.AddCert(c)
			}
		}
		_, err := leaf.Verify(opts)
		return err
	}
}

// closeConn closes c on a fresh context, so a cancelled reconcile still
// closes the socket cleanly instead of leaving the server to time it out.
func closeConn(c conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.Close(ctx)
}

func ident(s string) string { return pgx.Identifier{s}.Sanitize() }

func literal(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// ms renders d as a PostgreSQL time setting, rounding up to whole
// milliseconds (so a positive duration never becomes 0, which means "off").
func ms(d time.Duration) (string, error) {
	if d <= 0 {
		return "", fmt.Errorf("duration %s must be positive", d)
	}
	return fmt.Sprintf("%dms", (d+time.Millisecond-1)/time.Millisecond), nil
}

// hardenStatements are run on the maintenance database. They restrict what
// the CNPG CRs cannot express: nobody but the owner may connect to the new
// database, the databases every role can reach by default (postgres,
// template1, and the template) are closed to PUBLIC, and the role gets the
// class's timeouts as defaults (a timeout the class does not set is reset, so
// editing the class converges). The role may override them with SET. In
// direct mode postgres and template1 are left alone: on a shared instance the
// admin may own them, and revoking would cut off every other app's users.
func hardenStatements(db, role string, s *v1.PostgresClassSpec, direct bool) ([]string, error) {
	out := []string{"REVOKE ALL ON DATABASE " + ident(db) + " FROM PUBLIC"}
	var shared []string
	if !direct {
		shared = []string{"postgres", "template1"}
	}
	if s.Template != "" {
		shared = append(shared, s.Template)
	}
	for _, d := range shared {
		out = append(out, "REVOKE CONNECT, TEMPORARY ON DATABASE "+ident(d)+" FROM PUBLIC")
	}
	for _, t := range []struct {
		name string
		d    *metav1.Duration
	}{
		{"statement_timeout", s.StatementTimeout},
		{"lock_timeout", s.LockTimeout},
		{"idle_in_transaction_session_timeout", s.IdleInTransactionSessionTimeout},
	} {
		if t.d == nil {
			out = append(out, fmt.Sprintf("ALTER ROLE %s RESET %s", ident(role), t.name))
			continue
		}
		v, err := ms(t.d.Duration)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", t.name, err)
		}
		out = append(out, fmt.Sprintf("ALTER ROLE %s SET %s = %s", ident(role), t.name, literal(v)))
	}
	return out, nil
}

// schemaStatements run in the new database: the public schema is the role's
// alone (PostgreSQL before 15 lets every role create in it).
func schemaStatements(role string) []string {
	return []string{
		"REVOKE ALL ON SCHEMA public FROM PUBLIC",
		"GRANT ALL ON SCHEMA public TO " + ident(role),
	}
}

// reassignStatement hands the template's objects (in the connected database,
// the new one) to role. REASSIGN OWNED also moves every database and
// tablespace the old owner owns, so those are recorded first and put back, all
// in one implicit transaction (a multi-statement simple query is atomic).
// ponytail: default privileges (pg_default_acl) FOR ROLE the old owner are
// left in the copy: they are inert for a role that creates nothing, and
// removing them means editing the catalog by hand.
func reassignStatement(db, role, oldOwner string) string {
	return fmt.Sprintf(`DO $stackyard$
DECLARE n text;
BEGIN
  CREATE TEMP TABLE sy_keep_db ON COMMIT DROP AS
    SELECT datname::text AS name FROM pg_catalog.pg_database WHERE datdba = %[1]s::pg_catalog.regrole AND datname <> %[3]s;
  CREATE TEMP TABLE sy_keep_ts ON COMMIT DROP AS
    SELECT spcname::text AS name FROM pg_catalog.pg_tablespace WHERE spcowner = %[1]s::pg_catalog.regrole;
  REASSIGN OWNED BY %[2]s TO %[4]s;
  FOR n IN SELECT name FROM pg_temp.sy_keep_db LOOP
    EXECUTE pg_catalog.format('ALTER DATABASE %%I OWNER TO %%I', n, %[5]s);
  END LOOP;
  FOR n IN SELECT name FROM pg_temp.sy_keep_ts LOOP
    EXECUTE pg_catalog.format('ALTER TABLESPACE %%I OWNER TO %%I', n, %[5]s);
  END LOOP;
END
$stackyard$`, literal(ident(oldOwner)), ident(oldOwner), literal(db), ident(role), literal(oldOwner))
}

// configHash identifies the post-create SQL for a class, so it runs again
// only when the class changes.
func configHash(db, role string, s *v1.PostgresClassSpec, direct bool) (string, error) {
	stmts, err := hardenStatements(db, role, s, direct)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(hardenVersion + "|" + strings.Join(stmts, ";") + "|" + s.Template))
	return hex.EncodeToString(sum[:8]), nil
}

// dropStatements remove the database, in order: stop new connections, kick
// the existing ones, drop. FORCE covers a session that slips in between.
func dropStatements(db string) []string {
	return []string{
		"ALTER DATABASE " + ident(db) + " WITH ALLOW_CONNECTIONS false",
		"REVOKE CONNECT ON DATABASE " + ident(db) + " FROM PUBLIC",
		"SELECT pg_catalog.pg_terminate_backend(pid) FROM pg_catalog.pg_stat_activity WHERE datname = " + literal(db) + " AND pid <> pg_catalog.pg_backend_pid()",
		"DROP DATABASE IF EXISTS " + ident(db) + " WITH (FORCE)",
	}
}

// lookup runs a query by name and scans its row into dest; found is false when
// there is no row.
func lookup(ctx context.Context, c conn, query, name string, dest ...any) (found bool, err error) {
	err = c.QueryRow(ctx, query, name).Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func exists(ctx context.Context, c conn, query, name string) (bool, error) {
	var one int
	return lookup(ctx, c, query, name, &one)
}

const (
	qDatabaseExists = "SELECT 1 FROM pg_catalog.pg_database WHERE datname = $1"
	qRoleExists     = "SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = $1"
	qTemplateOwner  = "SELECT r.rolname, r.rolsuper FROM pg_catalog.pg_database d JOIN pg_catalog.pg_roles r ON r.oid = d.datdba WHERE d.datname = $1"
)

func execAll(ctx context.Context, c conn, stmts ...string) error {
	for _, q := range stmts {
		if _, err := c.Exec(ctx, q); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}
	return nil
}

// dropDatabase removes the database if it exists.
func dropDatabase(ctx context.Context, c conn, db string) error {
	ok, err := exists(ctx, c, qDatabaseExists, db)
	if err != nil || !ok {
		return err
	}
	return execAll(ctx, c, dropStatements(db)...)
}

// session opens admin connections to one instance (superuser, or CREATEROLE and CREATEDB).
type session struct {
	dial       func(ctx context.Context, dsn string, ca []byte, serverName string) (conn, error)
	dsn        func(db string) string
	ca         []byte
	serverName string   // certificate name to verify; the DSN host when empty
	maint      string   // maintenance database
	shared     []string // databases the role may hold privileges in
	direct     bool     // direct mode: no REVOKE on postgres or template1 (see hardenStatements)
}

func (s *session) open(ctx context.Context, db string) (conn, error) {
	c, err := s.dial(ctx, s.dsn(db), s.ca, s.serverName)
	if err != nil {
		return nil, fmt.Errorf("connecting to database %s: %w", db, err)
	}
	return c, nil
}

// dropOwned removes the role's privileges in the shared databases, which
// DROP ROLE would otherwise refuse over. The role's own database is already gone.
func (s *session) dropOwned(ctx context.Context, role string) error {
	for _, db := range s.shared {
		if err := func() error {
			c, err := s.open(ctx, db)
			if err != nil {
				return err
			}
			defer closeConn(c)
			ok, err := exists(ctx, c, qRoleExists, role)
			if err != nil || !ok {
				return err
			}
			return execAll(ctx, c, "DROP OWNED BY "+ident(role))
		}(); err != nil {
			return err
		}
	}
	return nil
}

func (s *session) dropRole(ctx context.Context, role string) error {
	c, err := s.open(ctx, s.maint)
	if err != nil {
		return err
	}
	defer closeConn(c)
	return execAll(ctx, c, "DROP ROLE IF EXISTS "+ident(role))
}

func (s *session) dropDatabase(ctx context.Context, db string) error {
	c, err := s.open(ctx, s.maint)
	if err != nil {
		return err
	}
	defer closeConn(c)
	return dropDatabase(ctx, c, db)
}

// harden applies hardenStatements, then the schema statements and (when the
// database was copied from a template) the ownership hand-over in the new database.
func (s *session) harden(ctx context.Context, db, role string, spec *v1.PostgresClassSpec) error {
	stmts, err := hardenStatements(db, role, spec, s.direct)
	if err != nil {
		return err
	}
	c, err := s.open(ctx, s.maint)
	if err != nil {
		return err
	}
	defer closeConn(c)
	if err := execAll(ctx, c, stmts...); err != nil {
		return err
	}

	var (
		oldOwner string
		super    bool
	)
	if spec.Template != "" {
		err := c.QueryRow(ctx, qTemplateOwner, spec.Template).Scan(&oldOwner, &super)
		if err != nil {
			return fmt.Errorf("owner of template %q: %w", spec.Template, err)
		}
		if super {
			// REASSIGN OWNED refuses superuser-owned objects, and skipping it would
			// leave the environment's role unable to use the copied tables.
			return fmt.Errorf("template %q is owned by superuser %q: give it a non-superuser owner", spec.Template, oldOwner)
		}
	}

	nc, err := s.open(ctx, db)
	if err != nil {
		return err
	}
	defer closeConn(nc)
	if err := execAll(ctx, nc, schemaStatements(role)...); err != nil {
		return err
	}
	if spec.Template == "" || oldOwner == role {
		return nil
	}
	if _, err := nc.Exec(ctx, reassignStatement(db, role, oldOwner)); err != nil {
		return fmt.Errorf("reassign owned by %q: %w", oldOwner, err)
	}
	return nil
}
