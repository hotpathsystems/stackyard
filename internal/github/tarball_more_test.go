package github

import (
	"bytes"
	"compress/gzip"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// serve returns a client whose tarball endpoint answers body.
func serve(t *testing.T, body []byte) *TarballClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	t.Cleanup(srv.Close)
	return &TarballClient{BaseURL: srv.URL}
}

// gzipped compresses raw tar bytes. No end-of-archive blocks are needed: the
// extractor fails at the entry under test before it reads that far.
func gzipped(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// octal formats n zero-padded to width-1 digits plus a NUL, as tar fields are.
func octal(n, width int) string {
	s := strconv.FormatInt(int64(n), 8)
	return strings.Repeat("0", width-1-len(s)) + s + "\x00"
}

// ustarHeader hand-builds a 512-byte ustar header, so that entries tar.Writer
// refuses to produce (GNU sparse) can still be fed to the extractor.
func ustarHeader(name string, typ byte, size int) []byte {
	h := make([]byte, 512)
	copy(h[0:], name)
	copy(h[100:], "0000644\x00")
	copy(h[108:], "0000000\x00")
	copy(h[116:], "0000000\x00")
	copy(h[124:], octal(size, 12))
	copy(h[136:], "00000000000\x00")
	h[156] = typ
	copy(h[257:], "ustar  \x00") // GNU magic: Go only parses 'S' entries in GNU headers
	for i := 148; i < 156; i++ {
		h[i] = ' '
	}
	sum := 0
	for _, b := range h {
		sum += int(b)
	}
	copy(h[148:], octal(sum, 7)+" ")
	return h
}

func TestFetchChartRejectsSparseEntries(t *testing.T) {
	// A GNU sparse entry (typeflag 'S').
	raw := append(ustarHeader("o-r-abc/deploy/chart/sparse", 'S', 0), make([]byte, 1024)...)
	_, err := serve(t, gzipped(t, raw)).FetchChart(t.Context(), "o/r", sha, "deploy/chart")
	if !errors.Is(err, ErrBadArchive) {
		t.Errorf("GNU sparse entry: err = %v, want ErrBadArchive", err)
	}

	// A regular entry carrying a PAX GNU.sparse.* record. tar.Writer drops
	// such records, so the PAX header is built by hand. An unknown sparse
	// version keeps Go's reader from interpreting the file, leaving the
	// record visible in Header.PAXRecords.
	pax := paxRecord("GNU.sparse.major", "9")
	raw = ustarHeader("PaxHeaders/pax", 'x', len(pax))
	raw = append(raw, pad512(pax)...)
	raw = append(raw, ustarHeader("o-r-abc/deploy/chart/pax", '0', 1)...)
	raw = append(raw, pad512("x")...)
	raw = append(raw, make([]byte, 1024)...)
	_, err = serve(t, gzipped(t, raw)).FetchChart(t.Context(), "o/r", sha, "deploy/chart")
	if !errors.Is(err, ErrBadArchive) || !strings.Contains(err.Error(), "sparse") {
		t.Errorf("PAX sparse record: err = %v, want a sparse ErrBadArchive", err)
	}
}

// paxRecord is one PAX extended header record: "<length> key=value\n", where
// the length counts its own digits.
func paxRecord(k, v string) string {
	body := " " + k + "=" + v + "\n"
	n := len(body) + 1
	if len(strconv.Itoa(n))+len(body) != n {
		n = len(body) + len(strconv.Itoa(n))
	}
	return strconv.Itoa(n) + body
}

func pad512(s string) []byte {
	return append([]byte(s), make([]byte, (512-len(s)%512)%512)...)
}

func TestFetchChartFileCountCap(t *testing.T) {
	var entries []entry
	for i := range maxFiles + 1 {
		entries = append(entries, entry{name: "o-r-abc/deploy/chart/f" + strconv.Itoa(i), body: "x"})
	}
	_, err := serve(t, tarball(t, entries...)).FetchChart(t.Context(), "o/r", sha, "deploy/chart")
	if !errors.Is(err, ErrBadArchive) || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("err = %v, want the file-count ErrBadArchive", err)
	}
	// Exactly maxFiles is fine.
	if _, err := serve(t, tarball(t, entries[:maxFiles]...)).FetchChart(t.Context(), "o/r", sha, "deploy/chart"); err != nil {
		t.Fatalf("exactly %d files: %v", maxFiles, err)
	}
}

func TestFetchChartSingleFileCap(t *testing.T) {
	big := entry{name: "o-r-abc/deploy/chart/big", body: strings.Repeat("a", maxFileBytes+1)}
	c := serve(t, tarball(t, big))
	c.MaxBytes = 1 << 30 // the per-file cap, not the total, must reject it
	_, err := c.FetchChart(t.Context(), "o/r", sha, "deploy/chart")
	if !errors.Is(err, ErrBadArchive) || !strings.Contains(err.Error(), "size cap") {
		t.Fatalf("err = %v, want the size cap", err)
	}
	ok := entry{name: "o-r-abc/deploy/chart/ok", body: strings.Repeat("a", maxFileBytes)}
	c = serve(t, tarball(t, ok))
	c.MaxBytes = 1 << 30
	if _, err := c.FetchChart(t.Context(), "o/r", sha, "deploy/chart"); err != nil {
		t.Fatalf("a file of exactly maxFileBytes: %v", err)
	}
}

func TestExtractStreamCap(t *testing.T) {
	// Skipped bytes still count against the stream cap, which bounds a gzip bomb.
	bomb := entry{name: "o-r-abc/other/zeros", body: strings.Repeat("\x00", 128<<10)}
	chart := entry{name: "o-r-abc/deploy/chart/Chart.yaml", body: "name: x"}
	body := tarball(t, bomb, chart)
	_, err := extract(bytes.NewReader(body), "deploy/chart", DefaultMaxBytes, 64<<10)
	if !errors.Is(err, ErrBadArchive) || !strings.Contains(err.Error(), "stream size cap") {
		t.Fatalf("err = %v, want the stream size cap", err)
	}
	if _, err := extract(bytes.NewReader(body), "deploy/chart", DefaultMaxBytes, 1<<20); err != nil {
		t.Fatalf("under the stream cap: %v", err)
	}
}

func TestStatusErrorNamesTheRequestNotTheQuery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer srv.Close()
	c := &TarballClient{BaseURL: srv.URL, Token: StaticToken("s3cret-token")}
	_, err := c.FetchChart(t.Context(), "o/r", sha, "x")
	var se *StatusError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v", err)
	}
	msg := err.Error()
	for _, want := range []string{"GET", "/repos/o/r/tarball/" + sha, "502"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "s3cret-token") || strings.Contains(msg, "?") {
		t.Errorf("message %q leaks the token or a query", msg)
	}
}

func TestUnparsableRateLimitHeaderIsSkipped(t *testing.T) {
	for _, tc := range []struct {
		header string
		want   int // -1: not called
	}{{"", -1}, {"abc", -1}, {"-", -1}, {"42", 42}, {"0", 0}} {
		got := -1
		h := http.Header{}
		h.Set("X-RateLimit-Remaining", tc.header)
		observeRateLimit(h, func(n int) { got = n })
		if got != tc.want {
			t.Errorf("header %q: observed %d, want %d", tc.header, got, tc.want)
		}
	}
	observeRateLimit(http.Header{}, nil) // no observer: must not panic
}
