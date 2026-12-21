package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRepositoryForURL(t *testing.T) {
	r, id, suffix, err := repositoryForURL("/monperrus/test-repo-public/.github.git")
	if err != nil {
		t.Fatal(err)
	}
	if r.Path != ".github" || id != "monperrus/test-repo-public/.github" || suffix != "" {
		t.Fatalf("got %#v %q %q", r, id, suffix)
	}
}

func TestStreamCGI(t *testing.T) {
	cmd := exec.Command("sh", "-c", "printf 'Status: 201 Created\\r\\nContent-Type: application/x-test\\r\\n\\r\\npack-data'")
	w := httptest.NewRecorder()
	if err := streamCGI(w, cmd); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusCreated)
	}
	if got := w.Header().Get("Content-Type"); got != "application/x-test" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := w.Body.String(); got != "pack-data" {
		t.Fatalf("body = %q", got)
	}
}

func TestWriteCGIHeaders(t *testing.T) {
	w := httptest.NewRecorder()
	writeCGIHeaders(w, textproto.MIMEHeader{
		"Content-Type": {"application/x-git-upload-pack-advertisement"},
		"Status":       {"200 OK"},
	})
	if got := w.Header().Get("Content-Type"); got != "application/x-git-upload-pack-advertisement" {
		t.Fatalf("Content-Type = %q", got)
	}
}

// upstream creates a local repository with a paper/ directory on main.
func upstream(t *testing.T) string {
	t.Helper()
	if exec.Command("git", "filter-repo", "--version").Run() != nil {
		t.Skip("git filter-repo not installed")
	}
	dir := t.TempDir()
	git(t, dir, "init", "-b", "main")
	git(t, dir, "config", "user.name", "Test")
	git(t, dir, "config", "user.email", "test@example.com")
	git(t, dir, "config", "commit.gpgsign", "false")
	commitFile(t, dir, "paper/paper.tex", "v1\n")
	return dir
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runOutput(context.Background(), "git", append([]string{"-C", dir}, args...)...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func commitFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", name)
	git(t, dir, "commit", "-m", "update "+name)
}

func testServer(t *testing.T, wait string) *Server {
	return &Server{config: Config{DataDir: t.TempDir(), RefreshInterval: "1m", RefreshWait: wait, SyncTimeout: "1m"}}
}

func virtualFile(t *testing.T, s *Server, r Repository, name string) string {
	t.Helper()
	return git(t, filepath.Join(s.config.DataDir, "repositories", r.Name+".git"), "show", "refs/heads/main:"+name)
}

func TestEnsureFollowsUpstreamWithoutWaitingForInterval(t *testing.T) {
	up := upstream(t)
	s := testServer(t, "1m")
	r := Repository{Name: "paper", Upstream: up, Ref: "main", Path: "paper"}
	if err := s.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	if got := virtualFile(t, s, r, "paper.tex"); got != "v1" {
		t.Fatalf("paper.tex = %q", got)
	}
	commitFile(t, up, "paper/paper.tex", "v2\n")
	// Well within refresh_interval: the very next fetch must see v2.
	if err := s.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	if got := virtualFile(t, s, r, "paper.tex"); got != "v2" {
		t.Fatalf("stale virtual repository: paper.tex = %q", got)
	}
	if s.served(r) != git(t, up, "rev-parse", "main") {
		t.Fatal("served head does not match upstream")
	}
}

func TestEnsureRebuildsCacheAfterRestart(t *testing.T) {
	up := upstream(t)
	r := Repository{Name: "paper", Upstream: up, Ref: "main", Path: "paper"}
	s := testServer(t, "1m")
	if err := s.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	commitFile(t, up, "paper/paper.tex", "v2\n")
	restarted := &Server{config: s.config}
	if err := restarted.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	if got := virtualFile(t, restarted, r, "paper.tex"); got != "v2" {
		t.Fatalf("restart served stale cache: paper.tex = %q", got)
	}
}

func TestEnsureRebuildsLegacyCacheWithoutRecordedUpstream(t *testing.T) {
	up := upstream(t)
	r := Repository{Name: "paper", Upstream: up, Ref: "main", Path: "paper"}
	s := testServer(t, "1m")
	if err := s.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.config.DataDir, "repositories", r.Name+".git", upstreamFile)); err != nil {
		t.Fatal(err)
	}
	if err := s.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	if s.served(r) == "" {
		t.Fatal("legacy cache was served without being rebuilt")
	}
}

// A cache built by an older subgit, e.g. without Upstream-Commit trailers,
// is rebuilt although upstream did not move.
func TestEnsureRebuildsCacheOfOlderBuildFormat(t *testing.T) {
	up := upstream(t)
	r := Repository{Name: "paper", Upstream: up, Ref: "main", Path: "paper"}
	s := testServer(t, "1m")
	if err := s.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	virtual := filepath.Join(s.config.DataDir, "repositories", r.Name+".git")
	head := git(t, up, "rev-parse", "main")
	if err := os.WriteFile(filepath.Join(virtual, upstreamFile), []byte(head+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if s.served(r) != "" {
		t.Fatal("cache of an older build format counts as fresh")
	}
	if err := s.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	if s.served(r) != head {
		t.Fatalf("served = %q, want %s", s.served(r), head)
	}
}

func TestEnsureRefusesWhenUpstreamUnreachable(t *testing.T) {
	s := testServer(t, "1m")
	r := Repository{Name: "paper", Upstream: filepath.Join(t.TempDir(), "missing"), Ref: "main", Path: "paper"}
	err := s.ensure(context.Background(), r, "id")
	if !errors.Is(err, errUnverifiable) {
		t.Fatalf("err = %v, want errUnverifiable", err)
	}
	// The log must say why Git failed, not only "exit status 128".
	if !strings.Contains(err.Error(), "does not appear to be a git repository") {
		t.Fatalf("err = %v, want Git's stderr", err)
	}
}

func TestEnsureReturnsRetryableErrorWhileRebuilding(t *testing.T) {
	up := upstream(t)
	s := testServer(t, "1ns")
	r := Repository{Name: "paper", Upstream: up, Ref: "main", Path: "paper"}
	if err := s.ensure(context.Background(), r, "id"); !errors.Is(err, errRefreshing) {
		t.Fatalf("err = %v, want errRefreshing", err)
	}
	if v, ok := s.builds.Load("id"); ok {
		<-v.(*build).done
	}
	if err := s.ensure(context.Background(), r, "id"); err != nil {
		t.Fatalf("after rebuild: %v", err)
	}
}

// TestSyncFetchesOnlySelectedDirectory builds through a blobless mirror and
// checks that the result is the history a full-clone filter-repo produces.
func TestSyncFetchesOnlySelectedDirectory(t *testing.T) {
	work := upstream(t)
	commitFile(t, work, "data/big.csv", "outside\n")
	commitFile(t, work, "paper/paper.tex", "v2\n")
	git(t, work, "branch", "other")
	git(t, work, "update-ref", "refs/tags/v1", "HEAD")
	up := filepath.Join(t.TempDir(), "upstream.git")
	if err := run(context.Background(), "git", "clone", "--bare", work, up); err != nil {
		t.Fatal(err)
	}
	git(t, up, "config", "uploadpack.allowFilter", "true")
	git(t, up, "config", "uploadpack.allowAnySHA1InWant", "true")

	s := testServer(t, "1m")
	r := Repository{Name: "paper", Upstream: "file://" + up, Ref: "main", Path: "paper"}
	if err := s.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	virtual := filepath.Join(s.config.DataDir, "repositories", r.Name+".git")
	if got := git(t, virtual, "for-each-ref", "--format=%(refname)"); got != "refs/heads/main\nrefs/notes/upstream" {
		t.Fatalf("refs = %q", got)
	}
	git(t, virtual, "fsck", "--strict")

	outside := git(t, up, "rev-parse", "main:data/big.csv")
	mirrors, _ := filepath.Glob(filepath.Join(s.config.DataDir, "sources", "*.git"))
	if len(mirrors) != 1 {
		t.Fatalf("mirrors = %v", mirrors)
	}
	if !strings.Contains(git(t, mirrors[0], "rev-list", "--objects", "--missing=print", "main"), "?"+outside) {
		t.Fatal("mirror holds file contents outside the selected directory")
	}

	full := filepath.Join(t.TempDir(), "full.git")
	if err := run(context.Background(), "git", "clone", "--mirror", up, full); err != nil {
		t.Fatal(err)
	}
	git(t, full, "filter-repo", "--force", "--refs", "refs/heads/main", "--path", "paper/", "--path-rename", "paper/:")
	// Same history except for the Upstream-Commit trailers.
	format := "--format=%T %an %ae %ad %cn %ce %cd %s"
	if got, want := git(t, virtual, "log", format, "main"), git(t, full, "log", format, "main"); got != want {
		t.Fatalf("virtual history differs from full-clone filter-repo:\n%s\n---\n%s", got, want)
	}
}

// Every virtual commit names its upstream commit, in a trailer and in a note,
// and rebuilding the same upstream yields the same virtual hashes.
func TestSyncRecordsUpstreamCommit(t *testing.T) {
	up := upstream(t)
	commitFile(t, up, "data/big.csv", "outside\n")
	commitFile(t, up, "paper/paper.tex", "v2\n")
	s := testServer(t, "1m")
	r := Repository{Name: "paper", Upstream: up, Ref: "main", Path: "paper"}
	if err := s.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	virtual := filepath.Join(s.config.DataDir, "repositories", r.Name+".git")
	// The upstream commits that touch paper/, newest first.
	want := strings.Fields(git(t, up, "log", "--format=%H", "main", "--", "paper"))
	got := strings.Fields(git(t, virtual, "log", "--format=%(trailers:key=Upstream-Commit,valueonly)", "main"))
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("Upstream-Commit trailers = %v, want %v", got, want)
	}
	if msg := git(t, virtual, "log", "-1", "--format=%B", "main"); msg != "update paper/paper.tex\n\nUpstream-Commit: "+want[0] {
		t.Fatalf("message = %q", msg)
	}
	if note := git(t, virtual, "notes", "--ref=upstream", "show", "main"); note != "Upstream-Commit: "+want[0] {
		t.Fatalf("note = %q", note)
	}
	git(t, virtual, "fsck", "--strict")
	head := git(t, virtual, "rev-parse", "main")
	if err := os.Remove(filepath.Join(virtual, upstreamFile)); err != nil {
		t.Fatal(err)
	}
	if err := s.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	if again := git(t, virtual, "rev-parse", "main"); again != head {
		t.Fatalf("rebuild changed the virtual head: %s != %s", again, head)
	}
}

func TestAddTrailer(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"subject\n", "subject\n\nK: v\n"},
		{"subject", "subject\n\nK: v\n"},
		{"Fix: subject\n", "Fix: subject\n\nK: v\n"},
		{"subject\n\nbody\n", "subject\n\nbody\n\nK: v\n"},
		{"subject\n\nCo-Authored-By: A <a@b>\n", "subject\n\nCo-Authored-By: A <a@b>\nK: v\n"},
		{"subject\n\nbody\nCo-Authored-By: A <a@b>\n\n", "subject\n\nbody\nCo-Authored-By: A <a@b>\n\nK: v\n"},
		{"", "K: v\n"},
	} {
		if got := addTrailer([]byte(c.in), "K", "v"); string(got) != c.want {
			t.Errorf("addTrailer(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// rewriteHead replaces the head commit of dir by f of its raw bytes.
func rewriteHead(t *testing.T, dir string, f func(headers, message string) string) {
	t.Helper()
	raw, err := runOutput(context.Background(), "git", "-C", dir, "cat-file", "commit", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	headers, message, _ := strings.Cut(string(raw), "\n\n")
	hashObject := exec.Command("git", "-C", dir, "hash-object", "-w", "-t", "commit", "--stdin")
	hashObject.Stdin = strings.NewReader(f(headers, message))
	out, err := hashObject.Output()
	if err != nil {
		t.Fatal(err)
	}
	git(t, dir, "update-ref", "refs/heads/main", strings.TrimSpace(string(out)))
}

// A push of several commits must survive a rebuild commit by commit, from
// the upstream commits alone: a fresh subgit instance, which never saw the
// push, rebuilds the same hashes.
func TestWriteThroughKeepsPushedCommitHashAfterRebuild(t *testing.T) {
	work := upstream(t)
	up := filepath.Join(t.TempDir(), "upstream.git")
	if err := run(context.Background(), "git", "clone", "--bare", work, up); err != nil {
		t.Fatal(err)
	}
	s := testServer(t, "1m")
	r := Repository{Name: "paper", Upstream: "file://" + up, Ref: "main", Path: "paper"}
	if err := s.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	virtual := filepath.Join(s.config.DataDir, "repositories", r.Name+".git")
	clone := filepath.Join(t.TempDir(), "clone")
	if err := run(context.Background(), "git", "clone", virtual, clone); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "config", "user.name", "Pusher")
	git(t, clone, "config", "user.email", "pusher@example.com")
	git(t, clone, "config", "commit.gpgsign", "false")
	before := git(t, virtual, "rev-parse", "refs/heads/main")
	commitFile(t, clone, "paper.tex", "pushed 1\n")
	// git archive would drop an export-ignore file; upstream must not.
	commitFile(t, clone, ".gitattributes", "notes.txt export-ignore\n")
	commitFile(t, clone, "notes.txt", "kept\n")
	// A message without final newline, ending with a trailer-like line.
	commitFile(t, clone, "paper.tex", "pushed 2\n")
	rewriteHead(t, clone, func(headers, message string) string {
		return headers + "\n\nsubject\n\nSubgit-Commit: 0000000000000000000000000000000000000000"
	})
	// A signed commit: upstream cannot carry the signature as a signature,
	// the rebuild must still restore it. Only its bytes matter.
	commitFile(t, clone, "paper.tex", "pushed 3\n")
	rewriteHead(t, clone, func(headers, message string) string {
		return headers + "\ngpgsig -----BEGIN PGP SIGNATURE-----\n \n iQEz\n -----END PGP SIGNATURE-----\n\n" + message
	})
	git(t, clone, "push", "origin", "main")
	pushed := git(t, clone, "rev-parse", "HEAD")
	pushedAll := strings.Fields(git(t, clone, "rev-list", "--reverse", before+"..HEAD"))

	t.Setenv("GIT_REV", "f1418d3d0000000000000000000000000000beef")
	if err := s.writeThrough(context.Background(), r, "", before); err != nil {
		t.Fatal(err)
	}
	fresh := testServer(t, "1m")
	if err := fresh.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	rebuilt := filepath.Join(fresh.config.DataDir, "repositories", r.Name+".git")
	if got := git(t, rebuilt, "rev-parse", "refs/heads/main"); got != pushed {
		t.Fatalf("rebuild rewrote the pushed commit: %s != %s\n%s\n---\n%s", got, pushed, git(t, rebuilt, "cat-file", "commit", got), git(t, clone, "cat-file", "commit", pushed))
	}
	// Upstream names each pushed virtual commit and how to rebuild it; the
	// notes name upstream back.
	upstreamCommits := strings.Fields(git(t, up, "rev-list", "--reverse", "-n", strconv.Itoa(len(pushedAll)), "main"))
	for i, c := range pushedAll {
		for key, want := range map[string]string{subgitTrailer: c, versionTrailer: metadataVersion, pathTrailer: "paper", serverTrailer: sourceURL + "/commit/f1418d3d0000000000000000000000000000beef"} {
			values := strings.Fields(git(t, up, "log", "-1", "--format=%(trailers:key="+key+",valueonly)", upstreamCommits[i]))
			if got := strings.Join(values[len(values)-1:], ""); got != want {
				t.Errorf("upstream %s: %s = %q, want %q", upstreamCommits[i], key, got, want)
			}
		}
		if note := git(t, rebuilt, "notes", "--ref=upstream", "show", c); note != "Upstream-Commit: "+upstreamCommits[i] {
			t.Errorf("note on %s = %q", c, note)
		}
	}
	if _, err := os.Stat(s.pushedDir(r)); !os.IsNotExist(err) {
		t.Errorf("push still stores commits in %s", s.pushedDir(r))
	}
}

// Commits pushed before Subgit-Metadata-Version existed carry only
// Subgit-Commit; the rebuild restores them from the stored pushed commits.
func TestRebuildRestoresLegacyPushedCommit(t *testing.T) {
	work := upstream(t)
	s := testServer(t, "1m")
	r := Repository{Name: "paper", Upstream: "file://" + work, Ref: "main", Path: "paper"}
	if err := s.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	virtual := filepath.Join(t.TempDir(), "virtual")
	if err := run(context.Background(), "git", "clone", "-q", filepath.Join(s.config.DataDir, "repositories", "paper.git"), virtual); err != nil {
		t.Fatal(err)
	}
	git(t, virtual, "config", "user.name", "Pusher")
	git(t, virtual, "config", "user.email", "pusher@example.com")
	git(t, virtual, "config", "commit.gpgsign", "false")
	commitFile(t, virtual, "paper.tex", "legacy\n")
	rewriteHead(t, virtual, func(headers, message string) string {
		return headers + "\ngpgsig -----BEGIN PGP SIGNATURE-----\n iQEz\n -----END PGP SIGNATURE-----\n\n" + message
	})
	legacy := git(t, virtual, "rev-parse", "HEAD")
	if err := os.MkdirAll(s.pushedDir(r), 0755); err != nil {
		t.Fatal(err)
	}
	raw, _ := runOutput(context.Background(), "git", "-C", virtual, "cat-file", "commit", legacy)
	if err := os.WriteFile(filepath.Join(s.pushedDir(r), legacy), raw, 0644); err != nil {
		t.Fatal(err)
	}
	// The upstream projection as the legacy write-through made it: the
	// virtual tree under paper/, its identities, message and trailer.
	tree := git(t, work, "rev-parse", "HEAD^{tree}")
	git(t, work, "fetch", "-q", virtual, "main")
	git(t, work, "read-tree", tree)
	git(t, work, "rm", "-q", "-r", "--cached", "paper")
	git(t, work, "read-tree", "--prefix=paper/", legacy+"^{tree}")
	newTree := git(t, work, "write-tree")
	env := strings.Split(git(t, virtual, "log", "-1", "--format=GIT_AUTHOR_NAME=%an%nGIT_AUTHOR_EMAIL=%ae%nGIT_AUTHOR_DATE=%ad%nGIT_COMMITTER_NAME=%cn%nGIT_COMMITTER_EMAIL=%ce%nGIT_COMMITTER_DATE=%cd", "--date=raw", legacy), "\n")
	commitTree := exec.Command("git", "-C", work, "commit-tree", newTree, "-p", "HEAD", "-F", "-")
	commitTree.Env = append(os.Environ(), env...)
	commitTree.Stdin = strings.NewReader("update paper.tex\n\nSubgit-Commit: " + legacy + "\n")
	out, err := commitTree.Output()
	if err != nil {
		t.Fatal(err)
	}
	git(t, work, "update-ref", "refs/heads/main", strings.TrimSpace(string(out)))
	git(t, work, "reset", "-q", "--hard")
	if err := s.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	if got := git(t, filepath.Join(s.config.DataDir, "repositories", "paper.git"), "rev-parse", "main"); got != legacy {
		t.Fatalf("legacy pushed commit rebuilt as %s, want %s", got, legacy)
	}
}

// The clone URL is the URL the repository is requested with.
func TestCloneURL(t *testing.T) {
	s := &Server{oauth: &OAuth{publicURL: "https://subgit.example"}}
	u := "https://subgit.example/labri-progress/what-are-they-doing/paper/figures.git"
	r, _, _, err := repositoryForURL(strings.TrimPrefix(u, "https://subgit.example"))
	if err != nil {
		t.Fatal(err)
	}
	if got := s.cloneURL(r); got != u {
		t.Errorf("cloneURL = %q, want %q", got, u)
	}
	r.Upstream = "file:///tmp/upstream.git"
	if got := s.cloneURL(r); got != "" {
		t.Errorf("cloneURL of a configured repository = %q", got)
	}
	if got := (&Server{oauth: &OAuth{}}).cloneURL(r); got != "" {
		t.Errorf("cloneURL without public URL = %q", got)
	}
}

func TestProjectionMessageRoundTrips(t *testing.T) {
	for _, m := range []string{
		"subject\n",
		"subject",
		"",
		"subject\n\n",
		"subject\n\nbody\n",
		"subject\n\nCo-Authored-By: A <a@b>\n",
		"subject\n\nCo-Authored-By: A <a@b>",
		"Subgit-Commit: abc\n",
		"subject\n\nSubgit-Mount-Path: elsewhere\n",
		"subject\n\nSubgit-Server: elsewhere\n",
		"subject\n\nSubgit-Repository: elsewhere\n",
		"subject\n\nSubgit-Metadata-Version: 1\nSubgit-Header: x eA==\n",
		"subject\r\n\r\nbody\r\n",
	} {
		raw := "tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\nauthor A <a@b> 1 +0000\ncommitter A <a@b> 1 +0000\n\n" + m
		c := parseCommit([]byte(raw))
		c.message = projectionMessage([]byte(raw), "paper", "https://subgit.example/o/r/paper.git")
		if got := projectionValues(c.message, repoTrailer); len(got) != 1 || got[0] != "https://subgit.example/o/r/paper.git" {
			t.Errorf("message %q: %s = %q", m, repoTrailer, got)
		}
		got, ok := unprojectCommit(c, "paper")
		if !ok || string(got) != raw {
			t.Errorf("message %q: unproject = %q, %v", m, got, ok)
		}
		if _, ok := unprojectCommit(c, "other"); ok {
			t.Errorf("message %q: unprojected under another mount path", m)
		}
	}
}

// Git gzips large fetch negotiations; the backend must decompress them.
func TestBackendAcceptsGzipRequest(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "r.git")
	work := upstream(t)
	if err := run(context.Background(), "git", "clone", "-q", "--bare", work, repo); err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	z := gzip.NewWriter(&body)
	z.Write([]byte("0014command=ls-refs\n0001000bunborn\n0000"))
	z.Close()
	r := httptest.NewRequest(http.MethodPost, "/r.git/git-upload-pack", &body)
	r.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	r.Header.Set("Content-Encoding", "gzip")
	r.Header.Set("Git-Protocol", "version=2")
	w := httptest.NewRecorder()
	var stderr bytes.Buffer
	cmd := backendCommand(r, root, "/r.git/git-upload-pack")
	cmd.Stderr = &stderr
	if err := streamCGI(w, cmd); err != nil {
		t.Fatalf("%v: %s", err, stderr.String())
	}
	if !strings.Contains(w.Body.String(), "refs/heads/main") {
		t.Fatalf("response = %q", w.Body.String())
	}
}

func TestPushTokenAcceptsGitHubTokenAndSession(t *testing.T) {
	o := newOAuth()
	o.sessions["abc123"] = pushSession{token: "gho_fromsession", expires: time.Now().Add(time.Hour)}
	for password, want := range map[string]string{
		"ghp_direct":        "ghp_direct",
		"github_pat_direct": "github_pat_direct",
		"abc123":            "gho_fromsession",
		"unknown":           "",
		"":                  "",
	} {
		r := httptest.NewRequest(http.MethodPost, "/o/r/p.git/git-receive-pack", nil)
		r.SetBasicAuth("x-access-token", password)
		got, ok := o.token(r)
		if got != want || ok != (want != "") {
			t.Errorf("password %q: got %q %v, want %q", password, got, ok, want)
		}
	}
}
