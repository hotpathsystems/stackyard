// Command fakegithub serves GET /repos/{owner}/{repo}/tarball/{commit} for
// e2e tests. Repo stackyard-examples/<name> at any commit is a tarball of the
// directory <dir>/<name> (dir is the repo's examples/ tree, baked into the
// image by the Dockerfile next to this file), under GitHub's
// <owner>-<repo>-<sha>/ top-level directory.
package main

import (
	"archive/tar"
	"compress/gzip"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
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
	log.Fatal(http.ListenAndServe(*addr, nil))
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
