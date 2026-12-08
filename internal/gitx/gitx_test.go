package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, dir, rel, body string) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// repo builds: c1 adds a.go and docs/x.md; c2 "fix: widen (#12)" edits a.go.
func repo(t *testing.T) (string, *Runner) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	write(t, dir, "a.go", "package a\n\nfunc One() int {\n\treturn 1\n}\n")
	write(t, dir, "docs/x.md", "# X\n\nhello world\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "first")
	write(t, dir, "a.go", "package a\n\nfunc One() int {\n\treturn 2\n}\n")
	git(t, dir, "commit", "-q", "-am", "fix: widen (#12)")
	r := New(dir)
	r.GhBin = ""
	return dir, r
}

func TestOnlyReadOnlyCommandsRun(t *testing.T) {
	_, r := repo(t)
	ctx := context.Background()
	for _, args := range [][]string{
		{"commit", "-m", "x"}, {"push"}, {"fetch"}, {"checkout", "main"}, {"worktree", "add", "x"},
		{"remote", "add", "x", "y"}, {"hash-object", "-w", "a.go"}, {"symbolic-ref", "HEAD", "refs/heads/x"},
	} {
		if _, err := r.Git(ctx, "", args...); err == nil {
			t.Errorf("git %v ran; it must be refused", args)
		}
	}
}

func TestCommitRefusesOptionsAndUnknownRefs(t *testing.T) {
	_, r := repo(t)
	ctx := context.Background()
	for _, ref := range []string{"--output=/tmp/x", "-n", "nope", "main foo", ""} {
		if _, err := r.Commit(ctx, ref); KindOf(err) != KindBadRef {
			t.Errorf("Commit(%q) = %v, want bad-ref", ref, err)
		}
	}
	if sha, err := r.Commit(ctx, "HEAD~1"); err != nil || len(sha) != 40 {
		t.Errorf("Commit(HEAD~1) = %q, %v", sha, err)
	}
}

func TestStatusChangesAndHunks(t *testing.T) {
	dir, r := repo(t)
	ctx := context.Background()
	write(t, dir, "a.go", "package a\n\nfunc One() int {\n\treturn 3\n}\n\nfunc Two() int { return 2 }\n")
	write(t, dir, "new.go", "package a\n")
	write(t, dir, "docs/x.md", "# X\n\nhello there\n")
	git(t, dir, "add", "docs/x.md")

	st, err := r.Status(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if st.Branch != "main" || len(st.Head) != 40 {
		t.Errorf("branch/head = %q/%q", st.Branch, st.Head)
	}
	if strings.Join(st.Staged, ",") != "docs/x.md" || strings.Join(st.Unstaged, ",") != "a.go" || strings.Join(st.Untracked, ",") != "new.go" {
		t.Errorf("status = staged %v unstaged %v untracked %v", st.Staged, st.Unstaged, st.Untracked)
	}

	files, err := r.Changes(ctx, "HEAD~1", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]FileChange{}
	for _, f := range files {
		got[f.Path] = f
	}
	if f := got["a.go"]; f.Status != "M" || f.Added != 3 || f.Removed != 1 {
		t.Errorf("a.go = %+v", f)
	}
	if got["new.go"].Status != "??" || got["docs/x.md"].Status != "M" {
		t.Errorf("changes = %+v", files)
	}

	h, err := r.Hunks(ctx, "HEAD", "", []string{"a.go"})
	if err != nil {
		t.Fatal(err)
	}
	if len(h["a.go"]) != 2 || h["a.go"][0].NewStart != 4 || h["a.go"][1].NewStart != 6 {
		t.Errorf("hunks = %+v", h)
	}
}

func TestLogPathRangeTextAndLines(t *testing.T) {
	_, r := repo(t)
	ctx := context.Background()
	all, err := r.Log(ctx, LogQuery{Limit: 10})
	if err != nil || len(all) != 2 || all[0].Subject != "fix: widen (#12)" {
		t.Fatalf("log = %+v, %v", all, err)
	}
	if PRFromSubject(all[0].Subject) != 12 {
		t.Errorf("PR from subject = %d", PRFromSubject(all[0].Subject))
	}
	byPath, _ := r.Log(ctx, LogQuery{Path: "docs/x.md", Follow: true, Limit: 10})
	if len(byPath) != 1 || byPath[0].Subject != "first" {
		t.Errorf("path log = %+v", byPath)
	}
	text, _ := r.Log(ctx, LogQuery{Text: "return 2", Limit: 10})
	if len(text) != 1 {
		t.Errorf("pickaxe log = %+v", text)
	}
	lines, err := r.Log(ctx, LogQuery{LineL: "3,5:a.go", Limit: 10})
	if err != nil || len(lines) != 2 {
		t.Errorf("-L log = %+v, %v", lines, err)
	}
	full, _ := r.Log(ctx, LogQuery{Limit: 1, Full: true})
	if len(full) != 1 || len(full[0].Files) != 1 || full[0].Files[0].Path != "a.go" {
		t.Errorf("full log = %+v", full)
	}
	if _, err := r.Log(ctx, LogQuery{Range: "--all..HEAD", Limit: 1}); KindOf(err) != KindBadRef {
		t.Errorf("option-shaped range was accepted: %v", err)
	}
}

func TestReadListGrepAtRef(t *testing.T) {
	dir, r := repo(t)
	ctx := context.Background()
	first, _ := r.Commit(ctx, "HEAD~1")
	b, err := r.Blob(ctx, first, "a.go")
	if err != nil || !strings.Contains(string(b), "return 1") {
		t.Errorf("blob = %q, %v", b, err)
	}
	if r.ObjectType(ctx, first, "docs") != "tree" || r.ObjectType(ctx, first, "missing.go") != "" {
		t.Error("object types")
	}
	ls, _ := r.ListTree(ctx, first, "")
	if strings.Join(ls, ",") != "a.go,docs/" {
		t.Errorf("ls = %v", ls)
	}
	hits, err := r.Grep(ctx, first, "RETURN 1", false)
	if err != nil || len(hits) != 1 || hits[0].Path != "a.go" || hits[0].Line != 4 {
		t.Errorf("grep = %+v, %v", hits, err)
	}
	if none, err := r.Grep(ctx, first, "absent text", false); err != nil || len(none) != 0 {
		t.Errorf("empty grep = %+v, %v", none, err)
	}
	head, _ := r.Commit(ctx, "HEAD")
	write(t, dir, "docs/x.md", "changed\n")
	same := r.SameAsWorkingTree(ctx, head, []string{"a.go", "docs/x.md"})
	if !same["a.go"] || same["docs/x.md"] {
		t.Errorf("same = %v", same)
	}
}

func TestWorkspaceInASubdirectorySeesRelativePaths(t *testing.T) {
	dir, _ := repo(t)
	ctx := context.Background()
	r := New(filepath.Join(dir, "docs"))
	r.GhBin = ""
	write(t, dir, "docs/x.md", "# X\n\nbye\n")
	files, err := r.Changes(ctx, "HEAD", "", nil)
	if err != nil || len(files) != 1 || files[0].Path != "x.md" {
		t.Errorf("changes from docs/ = %+v, %v", files, err)
	}
	head, _ := r.Commit(ctx, "HEAD")
	if b, err := r.Blob(ctx, head, "x.md"); err != nil || !strings.Contains(string(b), "hello") {
		t.Errorf("blob from docs/ = %q, %v", b, err)
	}
}

func TestNotARepositoryAndNoGit(t *testing.T) {
	r := New(t.TempDir())
	if _, err := r.Toplevel(context.Background()); KindOf(err) != KindNotRepo {
		t.Errorf("toplevel outside a repo = %v", err)
	}
	r.GitBin = ""
	if _, err := r.Status(context.Background(), ""); KindOf(err) != KindNoGit {
		t.Errorf("status without git = %v", err)
	}
}

// fakeGh writes a gh that answers auth status with code, and everything
// else from replies (matched on the joined args).
func fakeGh(t *testing.T, authExit int, replies map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	var b strings.Builder
	b.WriteString("#!/bin/sh\ncase \"$*\" in\n")
	b.WriteString("  \"auth status\"*) exit " + strconv.Itoa(authExit) + ";;\n")
	for k, v := range replies {
		b.WriteString("  \"" + k + "\"*) cat <<'EOF'\n" + v + "\nEOF\n;;\n")
	}
	b.WriteString("  *) echo \"unexpected: $*\" >&2; exit 1;;\nesac\n")
	p := filepath.Join(dir, "gh")
	if err := os.WriteFile(p, []byte(b.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGhStateAndFallbacks(t *testing.T) {
	dir, r := repo(t)
	ctx := context.Background()
	t.Setenv("GH_HOST", "")

	if s := r.GhState(ctx); s != GhNotInstalled {
		t.Errorf("no gh = %s", s)
	}
	if name, ref, src := r.DefaultBranch(ctx); name != "main" || ref != "main" || src != "git" {
		t.Errorf("default branch without gh = %s %s %s", name, ref, src)
	}

	git(t, dir, "remote", "add", "origin", "https://gitlab.example.com/o/r.git")
	r = New(dir)
	r.GhBin = fakeGh(t, 0, nil)
	if s := r.GhState(ctx); s != GhNotGitHub {
		t.Errorf("non-GitHub origin = %s", s)
	}

	git(t, dir, "remote", "set-url", "origin", "git@github.com:o/r.git")
	r = New(dir)
	r.GhBin = fakeGh(t, 1, nil)
	if s := r.GhState(ctx); s != GhNotAuthenticated {
		t.Errorf("unauthenticated = %s", s)
	}

	r = New(dir)
	r.GhBin = fakeGh(t, 0, map[string]string{
		"repo view":      "trunk",
		"pr view --json": `{"number":7,"title":"T","state":"OPEN","baseRefName":"main","headRefOid":"abc","statusCheckRollup":[{"conclusion":"SUCCESS"},{"conclusion":"FAILURE"},{"status":"IN_PROGRESS"}]}`,
	})
	if s := r.GhState(ctx); s != GhOK {
		t.Fatalf("authenticated GitHub origin = %s", s)
	}
	if name, _, src := r.DefaultBranch(ctx); name != "trunk" || src != "gh" {
		t.Errorf("default branch via gh = %s %s", name, src)
	}
	pr, err := r.CurrentPR(ctx)
	if err != nil || pr.Number != 7 || pr.Checks["success"] != 1 || pr.Checks["failure"] != 1 || pr.Checks["pending"] != 1 {
		t.Errorf("current PR = %+v, %v", pr, err)
	}
}

func TestParseRemote(t *testing.T) {
	for raw, want := range map[string]string{
		"https://github.com/Salvia95/graphin.git": "github.com Salvia95 graphin",
		"git@github.com:Salvia95/graphin.git":     "github.com Salvia95 graphin",
		"ssh://git@github.com/o/r":                "github.com o r",
		"https://gitlab.example.com/g/sub/r.git":  "gitlab.example.com sub r",
	} {
		h, o, n := ParseRemote(raw)
		if got := h + " " + o + " " + n; got != want {
			t.Errorf("ParseRemote(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestParseStatusRename(t *testing.T) {
	out := "# branch.oid 1111111111111111111111111111111111111111\x00# branch.head feat\x00# branch.upstream origin/feat\x00# branch.ab +2 -1\x00" +
		"2 R. N... 100644 100644 100644 aaa bbb R100 new.go\x00old.go\x00? tmp.txt\x00"
	st := ParseStatus([]byte(out))
	if st.Branch != "feat" || st.Ahead != 2 || st.Behind != 1 || strings.Join(st.Staged, ",") != "new.go" || strings.Join(st.Untracked, ",") != "tmp.txt" {
		t.Errorf("status = %+v", st)
	}
}
