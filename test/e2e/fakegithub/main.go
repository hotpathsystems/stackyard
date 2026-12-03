// Command fakegithub serves GET /repos/{owner}/{repo}/tarball/{commit}, plus
// /commits/{ref} and /pulls/{n} (see fakeSHA), for e2e tests. Repo stackyard-examples/<name> at any commit is a tarball of the
// directory <dir>/<name> (dir is the repo's examples/ tree, baked into the
// image by the Dockerfile next to this file), under GitHub's
// <owner>-<repo>-<sha>/ top-level directory.
package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// hits counts requests per URL path, served by GET /_hits (test-only).
var (
	hitsMu sync.Mutex
	hits   = map[string]int{}
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	dir := flag.String("dir", "/examples", "directory served as the content of every repo")
	flag.Parse()
	http.HandleFunc("GET /repos/{owner}/{repo}/tarball/{commit}", func(w http.ResponseWriter, r *http.Request) {
		owner, repo, commit := r.PathValue("owner"), r.PathValue("repo"), r.PathValue("commit")
		root := filepath.Join(*dir, repo)
		if st, err := os.Stat(root); owner != "stackyard-examples" || repo == ".." || repo == "." || err != nil || !st.IsDir() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-gzip")
		if err := writeTarball(w, root, fmt.Sprintf("%s-%s-%s", owner, repo, commit)); err != nil {
			log.Printf("tarball %s/%s@%s: %v", owner, repo, commit, err)
		}
	})
	// Every ref of every repo resolves to fakeSHA(owner, repo, ref); the ETag
	// is that SHA, so conditional requests get a 304.
	http.HandleFunc("GET /repos/{owner}/{repo}/commits/{ref...}", func(w http.ResponseWriter, r *http.Request) {
		hitsMu.Lock()
		hits[r.URL.Path]++
		hitsMu.Unlock()
		// Like real GitHub, an unknown ref (here: any starting with "does-not-exist") is a 422.
		if ref := r.PathValue("ref"); strings.HasPrefix(ref, "does-not-exist") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "No commit found for SHA: " + ref})
			return
		}
		sha := fakeSHA(r.PathValue("owner"), r.PathValue("repo"), r.PathValue("ref"))
		w.Header().Set("ETag", `"`+sha+`"`)
		if r.Header.Get("If-None-Match") == `"`+sha+`"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(sha))
	})
	http.HandleFunc("GET /_hits", func(w http.ResponseWriter, _ *http.Request) {
		hitsMu.Lock()
		defer hitsMu.Unlock()
		_ = json.NewEncoder(w).Encode(hits)
	})
	// Pull request n of a repo has its head in the same repo, except n == 9999 (a fork).
	http.HandleFunc("GET /repos/{owner}/{repo}/pulls/{n}", func(w http.ResponseWriter, r *http.Request) {
		owner, repo, n := r.PathValue("owner"), r.PathValue("repo"), r.PathValue("n")
		headRepo := owner + "/" + repo
		if n == "9999" {
			headRepo = "forker/" + repo
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"head": map[string]any{"sha": fakeSHA(owner, repo, "pull/"+n), "repo": map[string]any{"full_name": headRepo}},
		})
	})
	log.Fatal(http.ListenAndServe(*addr, nil))
}

// fakeSHA is the deterministic 40-hex commit the fake serves for a ref:
// sha1("<owner>/<repo>@<ref>").
func fakeSHA(owner, repo, ref string) string {
	sum := sha1.Sum([]byte(owner + "/" + repo + "@" + ref))
	return hex.EncodeToString(sum[:])
}

func writeTarball(w http.ResponseWriter, dir, top string) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: top + "/" + filepath.ToSlash(rel), Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err = tw.Write(b)
		return err
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}
