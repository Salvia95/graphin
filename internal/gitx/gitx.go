// Package gitx runs the read-only git and gh commands behind graphin's git
// tools (docs/git-tools-design.md). Nothing here changes a repository or a
// remote: every git subcommand passes an allowlist, nothing runs through a
// shell, and refs are verified before they reach a command line.
//
// gh is asked first for what only the remote knows — pull requests, their
// checks, the default branch. Everything local (the working tree, local
// commits, files at a ref) is git's, because gh sees only what was pushed.
// When gh is missing, unauthenticated, or the remote is not GitHub, the
// callers fall back to git and say what they could not get.
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Error kinds a caller can branch on.
const (
	KindNoGit   = "no-git"   // git is not installed
	KindNotRepo = "not-repo" // the workspace is not inside a git repository
	KindBadRef  = "bad-ref"  // a ref that does not name a commit, or an unsafe one
	KindTimeout = "timeout"
	KindFailed  = "failed"
)

// gh availability states.
const (
	GhOK               = "ok"
	GhNotInstalled     = "gh-not-installed"
	GhNotAuthenticated = "gh-not-authenticated"
	GhNotGitHub        = "not-github"
	GhFailed           = "gh-failed"
)

// Error is a failed command with a kind the tools can report.
type Error struct {
	Kind string
	Msg  string
}

func (e *Error) Error() string { return e.Kind + ": " + e.Msg }

// KindOf returns the kind of a gitx error, or KindFailed for any other error.
func KindOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return KindFailed
}

// maxOutput caps what one command may return before it is cut off; the tools
// fold far below this, so the cap only guards memory against a huge diff.
const maxOutput = 16 << 20

// ghCacheTTL is how long a gh availability verdict is reused.
const ghCacheTTL = 10 * time.Minute

// Runner runs git and gh in one workspace.
type Runner struct {
	Root       string
	GitBin     string // path to git; "" when not installed
	GhBin      string // path to gh; "" when not installed
	GitTimeout time.Duration
	GhTimeout  time.Duration

	mu      sync.Mutex
	ghState string
	ghHost  string
	ghAt    time.Time
}

// New finds git and gh on PATH.
func New(root string) *Runner {
	git, _ := exec.LookPath("git")
	gh, _ := exec.LookPath("gh")
	return &Runner{Root: root, GitBin: git, GhBin: gh, GitTimeout: 10 * time.Second, GhTimeout: 8 * time.Second}
}

// readOnly is every git subcommand the tools may run. A few take further
// checks in allowed: worktree only lists, remote only reads a URL,
// hash-object never writes.
var readOnly = map[string]bool{
	"rev-parse": true, "status": true, "worktree": true, "diff": true, "log": true,
	"merge-base": true, "ls-files": true, "ls-tree": true, "cat-file": true, "grep": true,
	"symbolic-ref": true, "remote": true, "hash-object": true, "ls-remote": true,
}

func allowed(args []string) error {
	if len(args) == 0 || !readOnly[args[0]] {
		return &Error{KindFailed, fmt.Sprintf("git %q is not a read-only command", strings.Join(args, " "))}
	}
	switch args[0] {
	case "worktree":
		if len(args) < 2 || args[1] != "list" {
			return &Error{KindFailed, "git worktree: only list is allowed"}
		}
	case "remote":
		if len(args) < 2 || args[1] != "get-url" {
			return &Error{KindFailed, "git remote: only get-url is allowed"}
		}
	case "hash-object":
		for _, a := range args[1:] {
			if a == "-w" || a == "--stdin-paths" {
				return &Error{KindFailed, "git hash-object: writing is not allowed"}
			}
		}
	case "symbolic-ref":
		// A second operand would set the ref.
		n := 0
		for _, a := range args[1:] {
			if !strings.HasPrefix(a, "-") {
				n++
			}
		}
		if n > 1 {
			return &Error{KindFailed, "git symbolic-ref: only reading is allowed"}
		}
	}
	return nil
}

// env is the environment every command runs with: no prompts, no pager, no
// colour, and no optional index lock — a status from here must never make
// the user's own git command fail on index.lock.
func env() []string {
	return append(os.Environ(),
		"GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_PAGER=cat", "PAGER=cat",
		"LC_ALL=C", "NO_COLOR=1", "CLICOLOR=0",
		"GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "GH_SPINNER_DISABLED=1")
}

// capWriter keeps the first max bytes and drops the rest.
type capWriter struct {
	buf bytes.Buffer
	max int
	cut bool
}

func (w *capWriter) Write(p []byte) (int, error) {
	if room := w.max - w.buf.Len(); room < len(p) {
		w.cut = true
		if room > 0 {
			w.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return w.buf.Write(p)
}

// Git runs a read-only git subcommand in dir ("" = the workspace root).
func (r *Runner) Git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if r.GitBin == "" {
		return nil, &Error{KindNoGit, "git is not installed"}
	}
	if err := allowed(args); err != nil {
		return nil, err
	}
	full := append([]string{"--no-pager", "-c", "core.quotepath=off", "-c", "color.ui=false"}, args...)
	out, err := r.run(ctx, r.GitBin, r.GitTimeout, dir, full)
	if err != nil && strings.Contains(err.Error(), "not a git repository") {
		return nil, &Error{KindNotRepo, "the workspace is not inside a git repository"}
	}
	return out, err
}

// GhRun runs gh in the workspace. Callers ask GhState first.
func (r *Runner) GhRun(ctx context.Context, args ...string) ([]byte, error) {
	if r.GhBin == "" {
		return nil, &Error{GhNotInstalled, "gh is not installed"}
	}
	return r.run(ctx, r.GhBin, r.GhTimeout, "", args)
}

func (r *Runner) run(ctx context.Context, bin string, timeout time.Duration, dir string, args []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	if dir == "" {
		dir = r.Root
	}
	cmd.Dir = dir
	cmd.Env = env()
	stdout := &capWriter{max: maxOutput}
	var stderr capWriter
	stderr.max = 64 << 10
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, &Error{KindTimeout, fmt.Sprintf("%s %s timed out after %s", baseName(bin), args0(args), timeout)}
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.buf.String())
		if msg == "" {
			msg = err.Error()
		}
		return stdout.buf.Bytes(), &Error{KindFailed, msg}
	}
	return stdout.buf.Bytes(), nil
}

func baseName(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

func args0(args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") && a != "core.quotepath=off" && a != "color.ui=false" {
			return a
		}
	}
	return ""
}

// unsafeRef rejects what could be read as an option or break a ref spec.
func unsafeRef(ref string) bool {
	return ref == "" || strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, " \t\r\n\x00")
}

// Commit resolves ref to a full commit sha.
func (r *Runner) Commit(ctx context.Context, ref string) (string, error) {
	if unsafeRef(ref) {
		return "", &Error{KindBadRef, fmt.Sprintf("%q is not a usable ref", ref)}
	}
	out, err := r.Git(ctx, "", "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
	if err != nil || len(bytes.TrimSpace(out)) == 0 {
		if k := KindOf(err); k == KindNoGit || k == KindNotRepo || k == KindTimeout {
			return "", err
		}
		return "", &Error{KindBadRef, fmt.Sprintf("%q does not name a commit here", ref)}
	}
	return strings.TrimSpace(string(out)), nil
}

// Toplevel is the repository's working-tree root, or a not-repo error.
func (r *Runner) Toplevel(ctx context.Context) (string, error) {
	out, err := r.Git(ctx, "", "rev-parse", "--show-toplevel")
	if err != nil {
		if KindOf(err) == KindFailed {
			return "", &Error{KindNotRepo, "the workspace is not inside a git repository"}
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// Prefix is the workspace's path inside the repository ("" at the top), with
// a trailing slash. Paths from git are repository-relative; graphin's are
// workspace-relative.
func (r *Runner) Prefix(ctx context.Context) string {
	out, err := r.Git(ctx, "", "rev-parse", "--show-prefix")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// OriginURL is the fetch URL of origin, "" when there is none.
func (r *Runner) OriginURL(ctx context.Context) string {
	out, err := r.Git(ctx, "", "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

var scpLike = regexp.MustCompile(`^(?:[^@/]+@)?([^:/]+):(.+)$`)

// ParseRemote splits a remote URL into host and owner/name.
func ParseRemote(raw string) (host, owner, name string) {
	raw = strings.TrimSpace(raw)
	var path string
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		host, path = u.Hostname(), u.Path
	} else if m := scpLike.FindStringSubmatch(raw); m != nil {
		host, path = m[1], m[2]
	} else {
		return "", "", ""
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		return host, "", ""
	}
	return strings.ToLower(host), parts[len(parts)-2], parts[len(parts)-1]
}

// githubHost is the host gh talks to: GH_HOST, else github.com.
func githubHost() string {
	if h := strings.TrimSpace(os.Getenv("GH_HOST")); h != "" {
		return strings.ToLower(h)
	}
	return "github.com"
}

// GhState says whether gh can answer for this repository, cached for
// ghCacheTTL: installed, origin on the GitHub host gh serves, authenticated.
func (r *Runner) GhState(ctx context.Context) string {
	r.mu.Lock()
	if r.ghState != "" && time.Since(r.ghAt) < ghCacheTTL {
		s := r.ghState
		r.mu.Unlock()
		return s
	}
	r.mu.Unlock()

	state, host := GhOK, githubHost()
	switch {
	case r.GhBin == "":
		state = GhNotInstalled
	default:
		h, owner, _ := ParseRemote(r.OriginURL(ctx))
		if h != host || owner == "" {
			state = GhNotGitHub
		} else if _, err := r.GhRun(ctx, "auth", "status", "--hostname", host); err != nil {
			state = GhNotAuthenticated
			if KindOf(err) == KindTimeout {
				state = GhFailed
			}
		}
	}
	at := time.Now()
	if state == GhFailed {
		// A timeout is about this moment, not this machine: retry soon.
		at = at.Add(-ghCacheTTL + 30*time.Second)
	}
	r.mu.Lock()
	r.ghState, r.ghHost, r.ghAt = state, host, at
	r.mu.Unlock()
	return state
}
