package postgres

import (
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/Jacobbrewer1/stackyard/api/v1alpha1"
)

func TestHardenStatements(t *testing.T) {
	got, err := hardenStatements("sy_ab", "sy_ab", spec())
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
	if got, _ := hardenStatements("sy_ab", "sy_ab", s); got[4] != `ALTER ROLE "sy_ab" RESET lock_timeout` {
		t.Errorf("unset timeout must RESET, got %q", got[4])
	}

	// The template database is closed to PUBLIC too.
	s = spec()
	s.Template = "seed_shop"
	got, _ = hardenStatements("sy_ab", "sy_ab", s)
	if !slices.Contains(got, `REVOKE CONNECT, TEMPORARY ON DATABASE "seed_shop" FROM PUBLIC`) {
		t.Errorf("template not revoked: %v", got)
	}

	hash := func(s *v1.PostgresClassSpec) string {
		x, err := configHash("d", "r", s)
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
	if _, err := hardenStatements("d", "r", s); err == nil {
		t.Error("a zero timeout must be refused, not rendered as 0 (off)")
	}
}
