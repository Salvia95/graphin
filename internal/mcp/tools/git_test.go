package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Salvia95/graphin/internal/gitx"
	"github.com/Salvia95/graphin/internal/obs"
	"github.com/Salvia95/graphin/internal/workspace"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_GLOBAL=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func put(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

const aV1 = "package a\n\nfunc One() int {\n\treturn 1\n}\n\nfunc Two() int {\n\treturn 2\n}\n"

// gitTestWS: main has c1 (a.go, c.go); branch feat has c2 "fix: one (#5)"
// changing One; the working tree changes Two and adds b.go. gh is absent.
func gitTestWS(t *testing.T) (*workspace.Workspace, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	runGit(t, root, "init", "-q", "-b", "main")
	put(t, root, ".gitignore", ".graphin/\n")
	put(t, root, "a.go", aV1)
	put(t, root, "c.go", "package a\n\nfunc Cee() string {\n\treturn \"stable\"\n}\n")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-q", "-m", "first")
	runGit(t, root, "checkout", "-q", "-b", "feat")
	put(t, root, "a.go", strings.Replace(aV1, "return 1", "return 10", 1))
	runGit(t, root, "commit", "-q", "-am", "fix: one (#5)")
	put(t, root, "a.go", strings.Replace(strings.Replace(aV1, "return 1", "return 10", 1), "return 2", "return 20", 1))
	put(t, root, "b.go", "package a\n\nfunc Bee() int {\n\treturn 3\n}\n")

	r := gitx.New(root)
	r.GhBin = ""
	gitRunners.Store(root, r)
	t.Cleanup(func() { gitRunners.Delete(root) })

	ws := workspace.New(workspace.Config{Root: root, Log: obs.Nop(), OrtLib: "/nonexistent-ort"})
	t.Cleanup(ws.Close)
	if _, err := ws.Bootstrap(context.Background(), "", false); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if ws.FSM.Status().LexicalReady && len(ws.NodesInFiles([]string{"a.go", "b.go"})["b.go"]) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return ws, root
}

func call(t *testing.T, h func(context.Context, json.RawMessage) (string, bool), args string, wantErr bool) string {
	t.Helper()
	out, isErr := h(context.Background(), json.RawMessage(args))
	if isErr != wantErr {
		t.Fatalf("isError=%v, want %v:\n%s", isErr, wantErr, out)
	}
	return out
}

func TestGitChangesMapsLinesToUnits(t *testing.T) {
	ws, _ := gitTestWS(t)
	out := call(t, gitChangesHandler(ws), `{}`, false)
	for _, want := range []string{
		`base="merge-base of main"`, `head="worktree"`, `files="2"`,
		`<file path="a.go" status="M"`, `<file path="b.go" status="??" added="5"`,
		`change="added"`, `<cost bytes=`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// One changed in a commit on the branch, Two in the working tree: both
	// are units of this branch's change; Bee is new.
	for _, name := range []string{"One", "Two", "Bee"} {
		if !strings.Contains(out, name) {
			t.Errorf("unit %s not listed:\n%s", name, out)
		}
	}
	if strings.Contains(out, "Cee") {
		t.Errorf("unchanged unit listed:\n%s", out)
	}
}

func TestGitChangesCommitAndPatch(t *testing.T) {
	ws, _ := gitTestWS(t)
	out := call(t, gitChangesHandler(ws), `{"commit":"HEAD"}`, false)
	if !strings.Contains(out, `<file path="a.go" status="M" added="1" removed="1"`) || strings.Contains(out, "b.go") {
		t.Errorf("commit changes:\n%s", out)
	}
	// a.go differs from the working tree, so its units are not the head's.
	if strings.Contains(out, "<unit") {
		t.Errorf("units listed for a head that is not the working tree:\n%s", out)
	}
	p := call(t, gitChangesHandler(ws), `{"path":"a.go","detail":"patch"}`, false)
	if !strings.Contains(p, "<patch>") || !strings.Contains(p, "+\treturn 20") || strings.Contains(p, "b.go") {
		t.Errorf("patch:\n%s", p)
	}
	call(t, gitChangesHandler(ws), `{"commit":"HEAD","base":"main"}`, true)
	if e := call(t, gitChangesHandler(ws), `{"base":"--output=x"}`, true); !strings.Contains(e, "BAD_REF") {
		t.Errorf("option-shaped base: %s", e)
	}
}

func TestGitHistoryOfAUnitAndAPath(t *testing.T) {
	ws, _ := gitTestWS(t)
	out := call(t, gitHistoryHandler(ws), `{"symbol":"One"}`, false)
	for _, want := range []string{`commits="2"`, `pr="5"`, `pr_source="git"`, `fix: one (#5)`, `>first</commit>`,
		`<degraded what="pr" reason="gh-not-installed"`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// Two's line range only ever saw the first commit; the uncommitted edit
	// is not history.
	two := call(t, gitHistoryHandler(ws), `{"symbol":"Two"}`, false)
	if !strings.Contains(two, `commits="1"`) {
		t.Errorf("history of Two:\n%s", two)
	}
	file := call(t, gitHistoryHandler(ws), `{"path":"c.go","detail":"full"}`, false)
	if !strings.Contains(file, `commits="1"`) || !strings.Contains(file, `<file status="A" path="a.go"`) {
		t.Errorf("history of c.go:\n%s", file)
	}
	if e := call(t, gitHistoryHandler(ws), `{"symbol":"Bee"}`, true); !strings.Contains(e, "not committed") {
		t.Errorf("untracked unit: %s", e)
	}
}

func TestGitStatus(t *testing.T) {
	ws, _ := gitTestWS(t)
	out := call(t, gitStatusHandler(ws), `{}`, false)
	for _, want := range []string{`branch="feat"`, `default_branch="main"`, `<unstaged count="1">`, `<file path="a.go" />`,
		`<untracked count="1">`, `<file path="b.go" />`, `indexed="true"`, `<degraded what="pr" reason="gh-not-installed"`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	call(t, gitStatusHandler(ws), `{"worktree":"/nowhere"}`, true)
}

func TestReadAndSearchAtRef(t *testing.T) {
	ws, _ := gitTestWS(t)
	read := readCodeHandler(ws)
	whole := call(t, read, `{"symbol":"a.go","ref":"main"}`, false)
	if !strings.Contains(whole, `ref="main"`) || !strings.Contains(whole, "return 1\n") || strings.Contains(whole, "return 10") {
		t.Errorf("a.go at main:\n%s", whole)
	}
	line := call(t, read, `{"symbol":"a.go:4","ref":"main"}`, false)
	if !strings.Contains(line, `kind="range"`) {
		t.Errorf("a.go:4 at main:\n%s", line)
	}
	part := call(t, read, `{"symbol":"a.go","ref":"main","lines":"3-5"}`, false)
	if !strings.Contains(part, `lines="3-5"`) || strings.Contains(part, "Two") {
		t.Errorf("a.go lines 3-5 at main:\n%s", part)
	}
	tree := call(t, read, `{"symbol":".","ref":"main"}`, false)
	if !strings.Contains(tree, `<entry name="a.go" />`) || strings.Contains(tree, "b.go") {
		t.Errorf("tree at main:\n%s", tree)
	}
	call(t, read, `{"symbol":"One","ref":"main"}`, true)
	call(t, read, `{"symbol":"b.go","ref":"main"}`, true)

	kw := keywordHandler(ws)
	hits := call(t, kw, `{"pattern":"RETURN","ref":"main"}`, false)
	if !strings.Contains(hits, `ref="main"`) || !strings.Contains(hits, `<file path="a.go" matches="2" rank="1" differs_from_working_tree="true">`) {
		t.Errorf("keyword at main:\n%s", hits)
	}
	// c.go is the same at main and in the working tree, so its line keeps
	// the id of the unit that owns it.
	if !strings.Contains(hits, `path="c.go"`) || !strings.Contains(hits, `<node id="`) {
		t.Errorf("unchanged file lost its node id:\n%s", hits)
	}
	call(t, kw, `{"pattern":"x","ref":"main","context":2}`, true)
	if e := call(t, kw, `{"pattern":"x","ref":"nope"}`, true); !strings.Contains(e, "BAD_REF") {
		t.Errorf("unknown ref: %s", e)
	}
}

func TestGitToolsOutsideARepository(t *testing.T) {
	ws, _ := scopeTestWS(t)
	for _, h := range []func(context.Context, json.RawMessage) (string, bool){
		gitStatusHandler(ws), gitChangesHandler(ws), gitHistoryHandler(ws),
	} {
		if e := call(t, h, `{}`, true); !strings.Contains(e, "GIT_UNAVAILABLE") {
			t.Errorf("outside a repository: %s", e)
		}
	}
}

func TestGitDescriptionsStandAlone(t *testing.T) {
	names := []string{"search_hybrid", "search_keyword", "explore_graph", "read_code", "git_status", "git_changes", "git_history"}
	total := 0
	for tool, d := range map[string]string{"git_status": descGitStatus, "git_changes": descGitChanges, "git_history": descGitHistory} {
		total += len(d)
		for _, other := range names {
			if other != tool && strings.Contains(d, other) {
				t.Errorf("%s description names %s", tool, other)
			}
		}
		if !strings.Contains(d, "instead of git") || !strings.Contains(d, "Returns") {
			t.Errorf("%s description must say what it replaces and what comes back", tool)
		}
	}
	if total > 2400 {
		t.Errorf("git descriptions total %d bytes; keep them under 2400 — they are paid on every turn", total)
	}
}

func TestGitChangesUnitsForAnOlderCommit(t *testing.T) {
	ws, root := gitTestWS(t)
	// A commit on the branch that touches only c.go, which stays as committed:
	// its units map onto today's index even though HEAD later moves on.
	put(t, root, "c.go", "package a\n\nfunc Cee() string {\n\treturn \"changed\"\n}\n")
	runGit(t, root, "commit", "-q", "-m", "cee", "--", "c.go")
	runGit(t, root, "commit", "-q", "--allow-empty", "-m", "later")
	waitFor(t, ws, func() bool { return len(ws.NodesInFiles([]string{"c.go"})["c.go"]) > 0 })
	out := call(t, gitChangesHandler(ws), `{"commit":"HEAD~1"}`, false)
	if !strings.Contains(out, `<file path="c.go" status="M"`) || !strings.Contains(out, "Cee") {
		t.Errorf("an older commit's unchanged file lost its units:\n%s", out)
	}
	if strings.Contains(out, "changed again") {
		t.Errorf("hint for a file that did not change again:\n%s", out)
	}
	// One file of the branch commit (a.go) was edited again in the working
	// tree: no units for it, and the hint says why.
	old := call(t, gitChangesHandler(ws), `{"commit":"HEAD~2"}`, false)
	if strings.Contains(old, "<unit") || !strings.Contains(old, "1 file(s) changed again") {
		t.Errorf("stale file:\n%s", old)
	}
}

func TestGitStatusSummarisesWorktrees(t *testing.T) {
	ws, root := gitTestWS(t)
	for _, name := range []string{"wt1", "wt2"} {
		runGit(t, root, "worktree", "add", "-q", filepath.Join(t.TempDir(), name), "main", "--detach")
	}
	out := call(t, gitStatusHandler(ws), `{}`, false)
	if !strings.Contains(out, `<worktrees count="3">`) || strings.Count(out, "<worktree ") != 1 ||
		!strings.Contains(out, `indexed="true"`) || !strings.Contains(out, `<omitted count="2"`) {
		t.Errorf("default worktree summary:\n%s", out)
	}
	all := call(t, gitStatusHandler(ws), `{"all_worktrees":true}`, false)
	if strings.Count(all, "<worktree ") != 3 || strings.Contains(all, "<omitted") {
		t.Errorf("all_worktrees:\n%s", all)
	}
}

func waitFor(t *testing.T, ws *workspace.Workspace, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}
