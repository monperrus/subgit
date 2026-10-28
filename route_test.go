package main

import (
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

func TestEnsureRefusesWhenUpstreamUnreachable(t *testing.T) {
	s := testServer(t, "1m")
	r := Repository{Name: "paper", Upstream: filepath.Join(t.TempDir(), "missing"), Ref: "main", Path: "paper"}
	if err := s.ensure(context.Background(), r, "id"); !errors.Is(err, errUnverifiable) {
		t.Fatalf("err = %v, want errUnverifiable", err)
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
	if got := git(t, virtual, "for-each-ref", "--format=%(refname)"); got != "refs/heads/main" {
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
	if got, want := git(t, virtual, "rev-parse", "main"), git(t, full, "rev-parse", "main"); got != want {
		t.Fatalf("virtual head %s differs from full-clone filter-repo %s", got, want)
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
	git(t, clone, "config", "commit.gpgsign", "false") // signed pushes cannot be reproduced
	before := git(t, virtual, "rev-parse", "refs/heads/main")
	for _, content := range []string{"pushed 1\n", "pushed 2\n", "pushed 3\n"} {
		commitFile(t, clone, "paper.tex", content)
	}
	git(t, clone, "push", "origin", "main")
	pushed := git(t, clone, "rev-parse", "HEAD")

	if err := s.writeThrough(context.Background(), r, "", before); err != nil {
		t.Fatal(err)
	}
	if err := s.ensure(context.Background(), r, "id"); err != nil {
		t.Fatal(err)
	}
	if got := git(t, virtual, "rev-parse", "refs/heads/main"); got != pushed {
		t.Fatalf("rebuild rewrote the pushed commit: %s != %s\n%s\n---\n%s", got, pushed, git(t, virtual, "cat-file", "commit", got), git(t, clone, "cat-file", "commit", pushed))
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
