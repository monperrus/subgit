package main

// Traceability between virtual and upstream commits. Every virtual commit
// names the upstream commit it comes from, in an Upstream-Commit trailer and
// in a note under refs/notes/upstream. A commit pushed through subgit is the
// exception: its upstream projection carries Subgit-* trailers instead, from
// which the rebuild restores the pushed commit byte for byte, signature
// included, so the pusher's history is never rewritten.
//
// Metadata version 1 of a projection: the upstream commit has the virtual
// tree under the mount path, the virtual author and committer lines verbatim,
// and the virtual message followed by these trailers, in one trailer block:
//
//	Subgit-Metadata-Version: 1
//	Subgit-Mount-Path: <path of the virtual root in upstream>
//	Subgit-Repository: <clone URL of the virtual repository>   informative, when known
//	Subgit-Commit: <virtual commit id>
//	Subgit-Server: <URL of the subgit source at the commit the server runs>   informative, not used to rebuild
//	Subgit-Header: <name> <base64 of value>   one per other virtual header (gpgsig, encoding, ...), in order
//	Subgit-Message: <base64 of the virtual message>   only when removing the trailers does not give it back
//
// The virtual commit is then: the upstream subtree at the mount path, the
// rebuilt parents, the upstream author and committer lines followed by the
// Subgit-Header headers, and the upstream message without its Subgit-*
// trailers (blank line before them included, one final newline), or the
// Subgit-Message value. The rebuild keeps it only if its id is the
// Subgit-Commit value; a merge, whose side parents are not projected, is
// therefore rewritten.

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
)

const (
	upstreamTrailer = "Upstream-Commit"
	subgitTrailer   = "Subgit-Commit"
	versionTrailer  = "Subgit-Metadata-Version"
	pathTrailer     = "Subgit-Mount-Path"
	serverTrailer   = "Subgit-Server"
	repoTrailer     = "Subgit-Repository"
	headerTrailer   = "Subgit-Header"
	messageTrailer  = "Subgit-Message"
	metadataVersion = "1"
	notesRef        = "refs/notes/upstream"
	emptyTree       = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
)

var projectionTrailers = []string{versionTrailer, pathTrailer, repoTrailer, subgitTrailer, serverTrailer, headerTrailer, messageTrailer}

// sourceURL is where the subgit source lives.
const sourceURL = "https://github.com/monperrus/subgit"

// serverSource returns the URL of the subgit source this process runs: the
// commit Dokku deploys (GIT_REV) or the one go build recorded, else the
// repository alone.
func serverSource() string {
	rev := os.Getenv("GIT_REV")
	if info, ok := debug.ReadBuildInfo(); ok && rev == "" {
		modified := false
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				modified = s.Value == "true"
			}
		}
		if modified {
			rev = "" // uncommitted changes: no commit describes this binary
		}
	}
	if len(rev) != 40 || strings.Trim(rev, "0123456789abcdef") != "" {
		return sourceURL
	}
	return sourceURL + "/commit/" + rev
}

var trailerLine = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*: `)

// addTrailer appends "key: value" to message: to its trailer block when its
// last paragraph (other than the subject) consists of trailers only, otherwise
// as a new paragraph.
func addTrailer(message []byte, key, value string) []byte {
	return addTrailers(message, []string{key + ": " + value})
}

// addTrailers appends the "key: value" lines to message as addTrailer does.
func addTrailers(message []byte, lines []string) []byte {
	m := strings.TrimRight(string(message), "\n")
	line := strings.Join(lines, "\n") + "\n"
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

// projectionValues returns the values of the key trailers of an upstream
// projection message, in order.
func projectionValues(message []byte, key string) []string {
	m := strings.TrimRight(string(message), "\n")
	lines := strings.Split(m[strings.LastIndex(m, "\n\n")+1:], "\n")
	// The projection trailers start at the last version trailer; earlier
	// ones belong to the virtual message.
	for i := len(lines) - 1; i > 0; i-- {
		if strings.HasPrefix(lines[i], versionTrailer+": ") {
			lines = lines[i:]
			break
		}
	}
	var values []string
	for _, l := range lines {
		if v, ok := strings.CutPrefix(l, key+": "); ok {
			values = append(values, v)
		}
	}
	return values
}

// headerGroups splits header lines into headers, each with its
// continuation lines.
func headerGroups(lines []string) []string {
	var groups []string
	for _, l := range lines {
		if strings.HasPrefix(l, " ") && len(groups) > 0 {
			groups[len(groups)-1] += "\n" + l
		} else {
			groups = append(groups, l)
		}
	}
	return groups
}

func isIdentity(header string) bool {
	return strings.HasPrefix(header, "author ") || strings.HasPrefix(header, "committer ")
}

// projectionMessage returns the message of the upstream projection of raw,
// the virtual commit mounted at path and served at repoURL, if not ""
// (see the file comment).
func projectionMessage(raw []byte, path, repoURL string) []byte {
	v := parseCommit(raw)
	lines := []string{versionTrailer + ": " + metadataVersion, pathTrailer + ": " + strings.Trim(path, "/")}
	if repoURL != "" {
		lines = append(lines, repoTrailer+": "+repoURL)
	}
	lines = append(lines, subgitTrailer+": "+objectID("commit", raw), serverTrailer+": "+serverSource())
	for _, h := range headerGroups(v.other) {
		if !isIdentity(h) {
			name, value, _ := strings.Cut(h, " ")
			lines = append(lines, headerTrailer+": "+name+" "+base64.StdEncoding.EncodeToString([]byte(value)))
		}
	}
	message := addTrailers(v.message, lines)
	if !bytes.Equal(stripProjection(message), v.message) {
		message = addTrailers(v.message, append(lines, messageTrailer+": "+base64.StdEncoding.EncodeToString(v.message)))
	}
	return message
}

// stripProjection removes the projection trailers from message.
func stripProjection(message []byte) []byte {
	m := strings.TrimRight(string(message), "\n")
	i := strings.LastIndex(m, "\n\n")
	var kept []string
	for _, l := range strings.Split(m[i+1:], "\n") {
		projection := false
		for _, key := range projectionTrailers {
			projection = projection || strings.HasPrefix(l, key+": ")
		}
		if l != "" && !projection {
			kept = append(kept, l)
		}
	}
	switch {
	case i < 0 && len(kept) == 0:
		return nil
	case i < 0:
		return []byte(strings.Join(kept, "\n") + "\n")
	case len(kept) == 0:
		return []byte(m[:i] + "\n")
	default:
		return []byte(m[:i+2] + strings.Join(kept, "\n") + "\n")
	}
}

// unprojectCommit returns the virtual commit that c, the filtered upstream
// commit of a projection, encodes for the mount path, or false when c is not
// a projection of metadata version 1 under path.
func unprojectCommit(c commitObject, path string) ([]byte, bool) {
	// The last value counts: the virtual message may end with trailers too.
	if v := projectionValues(c.message, versionTrailer); len(v) == 0 || v[len(v)-1] != metadataVersion {
		return nil, false
	}
	if v := projectionValues(c.message, pathTrailer); len(v) == 0 || v[len(v)-1] != strings.Trim(path, "/") {
		return nil, false
	}
	v := commitObject{tree: c.tree, parents: c.parents, other: append([]string(nil), c.other...)}
	for _, h := range projectionValues(c.message, headerTrailer) {
		name, encoded, _ := strings.Cut(h, " ")
		value, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, false
		}
		v.other = append(v.other, strings.Split(name+" "+string(value), "\n")...)
	}
	if m := projectionValues(c.message, messageTrailer); len(m) > 0 {
		message, err := base64.StdEncoding.DecodeString(m[len(m)-1])
		if err != nil {
			return nil, false
		}
		v.message = message
	} else {
		v.message = stripProjection(c.message)
	}
	return v.bytes(), true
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
// that it records upstream commits and restores projected commits (see the
// file comment) of the mount path. pushed holds the raw commits pushed
// through subgit before metadata version 1, named by id. The result depends
// only on the upstream history and pushed, so rebuilds reproduce the same
// hashes.
func annotateHistory(ctx context.Context, repo, ref, path, pushed string) error {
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
			if len(projectionValues(c.message, versionTrailer)) == 0 {
				next = restorePushed(repo, pushed, x, c)
			} else if raw, ok := unprojectCommit(c, path); ok && objectID("commit", raw) == x {
				if next, err = writeObject(repo, "commit", raw); err != nil {
					return err
				}
			}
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

// restorePushed returns x, written to repo, when x is a commit stored when it
// was pushed, before metadata version 1, with the tree and parents of c, the
// filtered projection of its upstream commit; otherwise "".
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
