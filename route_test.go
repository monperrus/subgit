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

// A push of several commits must survive a rebuild commit by commit.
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
	for _, content := range []string{"pushed 1\n", "pushed 2\n"} {
		commitFile(t, clone, "paper.tex", content)
	}
	// A signed commit: upstream cannot carry the signature, the rebuild must
	// still restore it. The signature is not checked, only its bytes matter.
	commitFile(t, clone, "paper.tex", "pushed 3\n")
	raw := git(t, clone, "cat-file", "commit", "HEAD")
	headers, message, _ := strings.Cut(raw, "\n\n")
	signed := headers + "\ngpgsig -----BEGIN PGP SIGNATURE-----\n \n iQEz\n -----END PGP SIGNATURE-----\n\n" + message + "\n"
	hashObject := exec.Command("git", "-C", clone, "hash-object", "-w", "-t", "commit", "--stdin")
	hashObject.Stdin = strings.NewReader(signed)
	out, err := hashObject.Output()
	if err != nil {
		t.Fatal(err)
	}
	git(t, clone, "update-ref", "refs/heads/main", strings.TrimSpace(string(out)))
	git(t, clone, "push", "origin", "main")
	pushed := git(t, clone, "rev-parse", "HEAD")
	pushedAll := strings.Fields(git(t, clone, "rev-list", "--reverse", before+"..HEAD"))

	if err := s.writeThrough(context.Background(), r, "", before); err != nil {
		t.Fatal(err)
	}
	if err := s.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	if got := git(t, virtual, "rev-parse", "refs/heads/main"); got != pushed {
		t.Fatalf("rebuild rewrote the pushed commit: %s != %s\n%s\n---\n%s", got, pushed, git(t, virtual, "cat-file", "commit", got), git(t, clone, "cat-file", "commit", pushed))
	}
	// Upstream names each pushed virtual commit; the notes name upstream back.
	upstreamCommits := strings.Fields(git(t, up, "rev-list", "--reverse", "-n", "3", "main"))
	for i, c := range pushedAll {
		if got := git(t, up, "log", "-1", "--format=%(trailers:key=Subgit-Commit,valueonly)", upstreamCommits[i]); got != c {
			t.Errorf("upstream %s: Subgit-Commit = %q, want %s", upstreamCommits[i], got, c)
		}
		if note := git(t, virtual, "notes", "--ref=upstream", "show", c); note != "Upstream-Commit: "+upstreamCommits[i] {
			t.Errorf("note on %s = %q", c, note)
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
