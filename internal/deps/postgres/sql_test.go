package postgres

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

func TestHardenStatements(t *testing.T) {
	got, err := hardenStatements("sy_ab", "sy_ab", spec(), false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`REVOKE ALL ON DATABASE "sy_ab" FROM PUBLIC`,
		`REVOKE CONNECT, TEMPORARY ON DATABASE "postgres" FROM PUBLIC`,
		`REVOKE CONNECT, TEMPORARY ON DATABASE "template1" FROM PUBLIC`,
		`ALTER ROLE "sy_ab" SET statement_timeout = '30000ms'`,
		`ALTER ROLE "sy_ab" SET lock_timeout = '10000ms'`,
		`ALTER ROLE "sy_ab" SET idle_in_transaction_session_timeout = '60000ms'`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// An unset timeout is reset, so editing the class converges.
	s := spec()
	s.LockTimeout = nil
	if got, _ := hardenStatements("sy_ab", "sy_ab", s, false); got[4] != `ALTER ROLE "sy_ab" RESET lock_timeout` {
		t.Errorf("unset timeout must RESET, got %q", got[4])
	}

	// The template database is closed to PUBLIC too.
	s = spec()
	s.Template = "seed_shop"
	got, _ = hardenStatements("sy_ab", "sy_ab", s, false)
	if !slices.Contains(got, `REVOKE CONNECT, TEMPORARY ON DATABASE "seed_shop" FROM PUBLIC`) {
		t.Errorf("template not revoked: %v", got)
	}

	// Direct mode leaves postgres and template1 alone (the admin may own them
	// on a shared instance) and revokes only on the environment's database and the template.
	got, _ = hardenStatements("sy_ab", "sy_ab", s, true)
	for _, d := range []string{"postgres", "template1"} {
		if slices.Contains(got, `REVOKE CONNECT, TEMPORARY ON DATABASE "`+d+`" FROM PUBLIC`) {
			t.Errorf("direct mode revokes on %s: %v", d, got)
		}
	}
	if !slices.Contains(got, `REVOKE ALL ON DATABASE "sy_ab" FROM PUBLIC`) || !slices.Contains(got, `REVOKE CONNECT, TEMPORARY ON DATABASE "seed_shop" FROM PUBLIC`) {
		t.Errorf("direct mode must still revoke on the environment's database and the template: %v", got)
	}
	cnpgHash, _ := configHash("d", "r", s, false)
	if directHash, _ := configHash("d", "r", s, true); directHash == cnpgHash {
		t.Error("configHash must differ between the modes")
	}

	hash := func(s *v1.PostgresClassSpec) string {
		x, err := configHash("d", "r", s, false)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	base := hash(spec())
	for name, mut := range map[string]func(*v1.PostgresClassSpec){
		"timeout":  func(s *v1.PostgresClassSpec) { s.StatementTimeout.Duration = time.Minute },
		"template": func(s *v1.PostgresClassSpec) { s.Template = "seed" },
	} {
		s := spec()
		mut(s)
		if hash(s) == base {
			t.Errorf("configHash must change with the %s", name)
		}
	}
}

func TestSchemaStatements(t *testing.T) {
	got := schemaStatements("sy_ab")
	if len(got) != 2 || got[0] != "REVOKE ALL ON SCHEMA public FROM PUBLIC" || got[1] != `GRANT ALL ON SCHEMA public TO "sy_ab"` {
		t.Errorf("schemaStatements = %v", got)
	}
}

func TestMsRoundsUpAndRejectsNonPositive(t *testing.T) {
	for _, tc := range []struct {
		d       time.Duration
		want    string
		wantErr bool
	}{
		{30 * time.Second, "30000ms", false},
		{time.Millisecond, "1ms", false},
		{time.Microsecond, "1ms", false}, // 0ms would mean "off"
		{1500 * time.Microsecond, "2ms", false},
		{0, "", true},
		{-time.Second, "", true},
	} {
		got, err := ms(tc.d)
		if got != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("ms(%s) = %q, %v; want %q, err=%t", tc.d, got, err, tc.want, tc.wantErr)
		}
	}
	s := spec()
	s.StatementTimeout = &metav1.Duration{}
	if _, err := hardenStatements("d", "r", s, false); err == nil {
		t.Error("a zero timeout must be refused, not rendered as 0 (off)")
	}
}

// RFC 7677 section 3 (SCRAM-SHA-256): password "pencil", salt W22Z..., 4096
// iterations. The verifier's StoredKey and ServerKey must validate the
// ClientProof and ServerSignature of the RFC's exchange.
func TestScramVerifierMatchesRFC7677(t *testing.T) {
	const (
		saltB64    = "W22ZaJ0SNY7soEsUEjb6gQ=="
		clientBare = "n=user,r=rOprNGfwEbeRWgbNEkqO"
		serverRes  = "r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,s=" + saltB64 + ",i=4096"
		finalNoPrf = "c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0"
		clientProf = "dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ="
		serverSig  = "6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4="
	)
	salt, _ := base64.StdEncoding.DecodeString(saltB64)
	v, err := scramVerifier("pencil", salt)
	if err != nil {
		t.Fatal(err)
	}
	iter, vs, stored, server := parseVerifier(t, v)
	if iter != 4096 || vs != saltB64 {
		t.Fatalf("verifier %q: iterations %d salt %s", v, iter, vs)
	}
	msg := clientBare + "," + serverRes + "," + finalNoPrf
	mac := func(key []byte) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(msg))
		return h.Sum(nil)
	}
	// ClientKey = ClientProof XOR HMAC(StoredKey, AuthMessage); H(ClientKey) must be StoredKey.
	proof, _ := base64.StdEncoding.DecodeString(clientProf)
	sig := mac(stored)
	key := make([]byte, len(proof))
	for i := range proof {
		key[i] = proof[i] ^ sig[i]
	}
	if h := sha256.Sum256(key); string(h[:]) != string(stored) {
		t.Error("StoredKey does not validate the RFC 7677 ClientProof")
	}
	if got := base64.StdEncoding.EncodeToString(mac(server)); got != serverSig {
		t.Errorf("ServerSignature = %s, want %s", got, serverSig)
	}
}

// The admin's SQL runs in databases whose owner controls search_path and may
// create objects in public: nothing may resolve through it.
func TestAdminSQLIsSchemaQualified(t *testing.T) {
	all := []string{reassignStatement("d", "r", "o"), qWho, qRoleInfo, qDBInfo, qAdmission, qPublicConnect, qDatabaseExists, qRoleExists, qTemplateOwner}
	all = append(all, dropStatements("d")...)
	for _, q := range all {
		for _, bad := range []string{"format(", "pg_database", "pg_roles", "pg_tablespace", "pg_stat_activity", "pg_terminate_backend(", "pg_backend_pid(",
			"current_setting(", "shobj_description(", "has_database_privilege(", "sum(", "array_agg("} {
			for i := 0; i+len(bad) <= len(q); i++ {
				if strings.HasPrefix(q[i:], bad) && (i == 0 || q[i-1] != '\'') && (i < 11 || q[i-11:i] != "pg_catalog.") {
					t.Errorf("unqualified %q in:\n%s", bad, q)
				}
			}
		}
	}
}

// parseVerifier splits SCRAM-SHA-256$<iterations>:<salt>$<StoredKey>:<ServerKey>.
func parseVerifier(t *testing.T, v string) (iter int, salt string, stored, server []byte) {
	t.Helper()
	var st, sv string
	if _, err := fmt.Sscanf(strings.NewReplacer("$", " ", ":", " ").Replace(v), "SCRAM-SHA-256 %d %s %s %s", &iter, &salt, &st, &sv); err != nil {
		t.Fatalf("verifier %q: %v", v, err)
	}
	stored, _ = base64.StdEncoding.DecodeString(st)
	server, _ = base64.StdEncoding.DecodeString(sv)
	return iter, salt, stored, server
}

var verifierRE = regexp.MustCompile(`PASSWORD '(SCRAM-SHA-256\$[^']+)'`)

// verifierIn returns the SCRAM verifier a CREATE ROLE or ALTER ROLE statement carries.
func verifierIn(t *testing.T, stmt string) string {
	t.Helper()
	m := verifierRE.FindStringSubmatch(stmt)
	if m == nil {
		t.Fatalf("no SCRAM verifier in: %s", stmt)
	}
	return m[1]
}

// verifierMatches reports whether a server holding verifier accepts password:
// StoredKey = H(ClientKey) and ServerKey, both derived from the salted password
// (the derivation TestScramVerifierMatchesRFC7677 pins to RFC 7677).
func verifierMatches(t *testing.T, verifier, password string) bool {
	t.Helper()
	iter, salt, stored, server := parseVerifier(t, verifier)
	raw, _ := base64.StdEncoding.DecodeString(salt)
	salted, err := pbkdf2.Key(sha256.New, password, raw, iter, sha256.Size)
	if err != nil {
		t.Fatal(err)
	}
	mac := func(msg string) []byte {
		h := hmac.New(sha256.New, salted)
		h.Write([]byte(msg))
		return h.Sum(nil)
	}
	clientKey := sha256.Sum256(mac("Client Key"))
	return string(clientKey[:]) == string(stored) && hmac.Equal(mac("Server Key"), server)
}
