package main

// Traceability between virtual and upstream commits. Every virtual commit
// names the upstream commit it comes from, in an Upstream-Commit trailer and
// in a note under refs/notes/upstream. A commit pushed through subgit is the
// exception: its upstream projection carries a Subgit-Commit trailer instead,
// and the rebuild restores the pushed commit byte for byte, signature
// included, so the pusher's history is never rewritten.

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	upstreamTrailer = "Upstream-Commit"
	subgitTrailer   = "Subgit-Commit"
	notesRef        = "refs/notes/upstream"
)

var trailerLine = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*: `)

// addTrailer appends "key: value" to message: to its trailer block when its
// last paragraph (other than the subject) consists of trailers only, otherwise
// as a new paragraph.
func addTrailer(message []byte, key, value string) []byte {
	m := strings.TrimRight(string(message), "\n")
	line := key + ": " + value + "\n"
	if m == "" {
		return []byte(line)
	}
	if i := strings.LastIndex(m, "\n\n"); i >= 0 {
		trailers := true
		for _, l := range strings.Split(m[i+2:], "\n") {
			trailers = trailers && trailerLine.MatchString(l)
		}
		if trailers {
			return []byte(m + "\n" + line)
		}
	}
	return []byte(m + "\n\n" + line)
}

// trailerValue returns the value of the last key trailer in the last
// paragraph of message, or "".
func trailerValue(message []byte, key string) string {
	m := strings.TrimRight(string(message), "\n")
	i := strings.LastIndex(m, "\n\n")
	if i < 0 {
		return ""
	}
	value := ""
	for _, l := range strings.Split(m[i+2:], "\n") {
		if v, ok := strings.CutPrefix(l, key+": "); ok {
			value = strings.TrimSpace(v)
		}
	}
	return value
}

func objectID(kind string, body []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "%s %d\x00", kind, len(body))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// writeObject stores body as a loose object of repo and returns its id.
func writeObject(repo, kind string, body []byte) (string, error) {
	id := objectID(kind, body)
	dir := filepath.Join(repo, "objects", id[:2])
	path := filepath.Join(dir, id[2:])
	if _, err := os.Stat(path); err == nil {
		return id, nil
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "tmp-")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	z := zlib.NewWriter(f)
	fmt.Fprintf(z, "%s %d\x00", kind, len(body))
	_, err = z.Write(body)
	if err == nil {
		err = z.Close()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	return id, os.Rename(f.Name(), path)
}

// catFile reads objects through one git cat-file --batch process.
type catFile struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

func newCatFile(ctx context.Context, repo string) (*catFile, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "cat-file", "--batch")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &catFile{cmd: cmd, in: in, out: bufio.NewReader(out)}, nil
}

func (c *catFile) commit(id string) ([]byte, error) {
	if _, err := fmt.Fprintln(c.in, id); err != nil {
		return nil, err
	}
	header, err := c.out.ReadString('\n')
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(header)
	if len(fields) != 3 || fields[1] != "commit" {
		return nil, fmt.Errorf("cat-file %s: %q", id, strings.TrimSpace(header))
	}
	size, err := strconv.Atoi(fields[2])
	if err != nil {
		return nil, err
	}
	body := make([]byte, size+1) // trailing newline
	if _, err := io.ReadFull(c.out, body); err != nil {
		return nil, err
	}
	return body[:size], nil
}

func (c *catFile) close() {
	c.in.Close()
	_ = c.cmd.Wait()
}

type commitObject struct {
	tree    string
	parents []string
	other   []string // remaining header lines, continuation lines included
	message []byte
}

func parseCommit(raw []byte) commitObject {
	head, message, _ := bytes.Cut(raw, []byte("\n\n"))
	var c commitObject
	c.message = message
	for _, l := range strings.Split(string(head), "\n") {
		switch {
		case strings.HasPrefix(l, "tree "):
			c.tree = l[5:]
		case strings.HasPrefix(l, "parent "):
			c.parents = append(c.parents, l[7:])
		default:
			c.other = append(c.other, l)
		}
	}
	return c
}

func (c commitObject) bytes() []byte {
	var b bytes.Buffer
	b.WriteString("tree " + c.tree + "\n")
	for _, p := range c.parents {
		b.WriteString("parent " + p + "\n")
	}
	for _, l := range c.other {
		b.WriteString(l + "\n")
	}
	b.WriteString("\n")
	b.Write(c.message)
	return b.Bytes()
}

// annotateHistory rewrites ref of repo, the output of git filter-repo, so
// that it records upstream commits (see the file comment). pushed holds the
// raw commits pushed through subgit, named by id. The result depends only on
// the upstream history and pushed, so rebuilds reproduce the same hashes.
func annotateHistory(ctx context.Context, repo, ref, pushed string) error {
	commitMap, err := os.ReadFile(filepath.Join(repo, "filter-repo", "commit-map"))
	if err != nil {
		return fmt.Errorf("read filter-repo commit map: %w", err)
	}
	upstreamOf := map[string]string{}
	for _, line := range strings.Split(string(commitMap), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] != "old" && strings.Trim(f[1], "0") != "" {
			upstreamOf[f[1]] = f[0]
		}
	}
	out, err := runOutput(ctx, "git", "-C", repo, "rev-list", "--reverse", "--topo-order", ref)
	if err != nil {
		return fmt.Errorf("list filtered history: %w", err)
	}
	batch, err := newCatFile(ctx, repo)
	if err != nil {
		return err
	}
	defer batch.close()
	rewritten := map[string]string{}
	var notes strings.Builder
	var tip commitObject
	for _, id := range strings.Fields(string(out)) {
		raw, err := batch.commit(id)
		if err != nil {
			return err
		}
		c := parseCommit(raw)
		for i, p := range c.parents {
			if c.parents[i] = rewritten[p]; c.parents[i] == "" {
				return fmt.Errorf("commit %s: parent %s not rewritten", id, p)
			}
		}
		up := upstreamOf[id]
		if up == "" {
			return fmt.Errorf("commit %s missing from filter-repo commit map", id)
		}
		next := ""
		if x := trailerValue(c.message, subgitTrailer); x != "" {
			next = restorePushed(repo, pushed, x, c)
		}
		if next == "" {
			c.message = addTrailer(c.message, upstreamTrailer, up)
			if next, err = writeObject(repo, "commit", c.bytes()); err != nil {
				return err
			}
		}
		rewritten[id] = next
		tip = c
		blob, err := writeObject(repo, "blob", []byte(upstreamTrailer+": "+up+"\n"))
		if err != nil {
			return err
		}
		fmt.Fprintf(&notes, "100644 blob %s\t%s\n", blob, next)
	}
	head, err := runOutput(ctx, "git", "-C", repo, "rev-parse", ref)
	if err != nil {
		return err
	}
	if err := run(ctx, "git", "-C", repo, "update-ref", ref, rewritten[strings.TrimSpace(string(head))]); err != nil {
		return err
	}

	mktree := exec.CommandContext(ctx, "git", "-C", repo, "mktree")
	mktree.Stdin = strings.NewReader(notes.String())
	tree, err := mktree.Output()
	if err != nil {
		return fmt.Errorf("build notes tree: %w", err)
	}
	// The notes commit takes its date from the tip, so it is reproducible too.
	date := "0 +0000"
	for _, l := range tip.other {
		if s, ok := strings.CutPrefix(l, "committer "); ok {
			if i := strings.LastIndex(s, "> "); i >= 0 {
				date = s[i+2:]
			}
		}
	}
	identity := "subgit <subgit@localhost> " + date
	note := commitObject{tree: strings.TrimSpace(string(tree)), other: []string{"author " + identity, "committer " + identity}, message: []byte("Upstream commit of each virtual commit\n")}
	noteID, err := writeObject(repo, "commit", note.bytes())
	if err != nil {
		return err
	}
	return run(ctx, "git", "-C", repo, "update-ref", notesRef, noteID)
}

// restorePushed returns x, written to repo, when x is a stored pushed commit
// with the tree and parents of c, the filtered projection of its upstream
// commit; otherwise "".
func restorePushed(repo, pushed, x string, c commitObject) string {
	if len(x) != 40 || strings.Trim(x, "0123456789abcdef") != "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(pushed, x))
	if err != nil || objectID("commit", raw) != x {
		return ""
	}
	p := parseCommit(raw)
	if p.tree != c.tree || strings.Join(p.parents, " ") != strings.Join(c.parents, " ") {
		return ""
	}
	if _, err := writeObject(repo, "commit", raw); err != nil {
		return ""
	}
	return x
}
