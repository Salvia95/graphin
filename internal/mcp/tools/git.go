package tools

// The git tools (docs/git-tools-design.md): git_status, git_changes,
// git_history, and the ref parameter of read_code and search_keyword. They
// replace the read-only git and gh an exploring agent used to run through a
// shell, and add what only graphin can: changed lines mapped to the units
// that own them, and a unit's history by name.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Salvia95/graphin/internal/gitx"
	"github.com/Salvia95/graphin/internal/mcp"
	"github.com/Salvia95/graphin/internal/workspace"
)

const (
	gitBudget        = mcp.MaxResponseBytes - 512
	gitMaxListed     = 50   // files per status list
	gitMaxUnits      = 15   // units per changed file
	gitMaxMapLines   = 5000 // lines mapped to units per file
	gitMaxHistory    = 50
	gitMaxTreeList   = 300
	gitRefWindow     = 20 // lines each side of path:line at a ref
	gitMaxPRBodies   = 3
	gitMaxBodyRunes  = 1500
	emptyTreeSHA1    = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	worktreeHeadName = "worktree"
)

// gitRunners keeps one runner per workspace root, so the gh verdict is
// cached across calls.
var gitRunners sync.Map

func runnerFor(ws *workspace.Workspace) *gitx.Runner {
	if r, ok := gitRunners.Load(ws.Root); ok {
		return r.(*gitx.Runner)
	}
	r, _ := gitRunners.LoadOrStore(ws.Root, gitx.New(ws.Root))
	return r.(*gitx.Runner)
}

// gitErr renders a gitx failure.
func gitErr(ws *workspace.Workspace, err error) string {
	st := ws.FSM.Status()
	switch gitx.KindOf(err) {
	case gitx.KindNoGit:
		return mcp.ErrorXML(mcp.ErrGitUnavailable, "git is not installed, so history and other refs cannot be read; the working tree can still be searched and read", &st)
	case gitx.KindNotRepo:
		return mcp.ErrorXML(mcp.ErrGitUnavailable, "the workspace is not inside a git repository", &st)
	case gitx.KindBadRef:
		return mcp.ErrorXML(mcp.ErrBadRef, err.(*gitx.Error).Msg, &st)
	default:
		return mcp.ErrorXML(mcp.ErrInternal, err.Error(), &st)
	}
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func degraded(sb *strings.Builder, what, reason string) {
	fmt.Fprintf(sb, "\n  <degraded what=\"%s\" reason=\"%s\" />", what, mcp.EscapeAttr(reason))
}

// ---------------------------------------------------------------- git_status

func gitStatusHandler(ws *workspace.Workspace) mcp.ToolHandler {
	type args struct {
		Worktree     string `json:"worktree"`
		AllWorktrees bool   `json:"all_worktrees"`
	}
	return func(ctx context.Context, raw json.RawMessage) (string, bool) {
		var a args
		_ = json.Unmarshal(raw, &a)
		r := runnerFor(ws)
		top, err := r.Toplevel(ctx)
		if err != nil {
			return gitErr(ws, err), true
		}
		wts, _ := r.Worktrees(ctx)

		dir := ""
		target := ""
		if w := strings.TrimSpace(a.Worktree); w != "" {
			abs, _ := filepath.Abs(w)
			for _, wt := range wts {
				if filepath.Clean(wt.Path) == filepath.Clean(abs) {
					target = wt.Path
				}
			}
			if target == "" {
				st := ws.FSM.Status()
				return mcp.ErrorXML(mcp.ErrInternal, fmt.Sprintf("%q is not a worktree of this repository; pass one of the listed worktree paths", w), &st), true
			}
			if filepath.Clean(target) != filepath.Clean(top) {
				dir = target
			}
		}

		own, err := r.Status(ctx, "")
		if err != nil {
			return gitErr(ws, err), true
		}
		st := own
		if dir != "" {
			if st, err = r.Status(ctx, dir); err != nil {
				return gitErr(ws, err), true
			}
		}
		defName, defRef, defSrc := r.DefaultBranch(ctx)
		mergeBase := ""
		if defRef != "" && st.Head != "" {
			mergeBase, _ = r.MergeBase(ctx, defRef, st.Head)
		}

		var sb strings.Builder
		writeStatusPrefix(&sb, ws)
		sb.WriteString("<git_status")
		if dir != "" {
			fmt.Fprintf(&sb, ` worktree="%s"`, mcp.EscapeAttr(dir))
		}
		if st.Branch != "" {
			fmt.Fprintf(&sb, ` branch="%s"`, mcp.EscapeAttr(st.Branch))
		} else {
			sb.WriteString(` detached="true"`)
		}
		fmt.Fprintf(&sb, ` head="%s"`, short(st.Head))
		if st.Upstream != "" {
			fmt.Fprintf(&sb, ` upstream="%s"`, mcp.EscapeAttr(st.Upstream))
			if st.HasAB {
				fmt.Fprintf(&sb, ` ahead="%d" behind="%d"`, st.Ahead, st.Behind)
			}
		}
		if defName != "" {
			fmt.Fprintf(&sb, ` default_branch="%s" default_source="%s"`, mcp.EscapeAttr(defName), defSrc)
		}
		if mergeBase != "" {
			fmt.Fprintf(&sb, ` merge_base="%s"`, short(mergeBase))
		}
		sb.WriteString(">")
		writePathList(&sb, "staged", st.Staged)
		writePathList(&sb, "unstaged", st.Unstaged)
		writePathList(&sb, "untracked", st.Untracked)
		writePathList(&sb, "conflicts", st.Conflicts)

		if len(wts) > 0 {
			// A repository with dozens of worktrees would spend kilobytes on
			// them every call: by default list only the indexed worktree and
			// the one asked about, and say how many were left out.
			shown := wts
			if !a.AllWorktrees && len(wts) > 1 {
				shown = nil
				for _, wt := range wts {
					c := filepath.Clean(wt.Path)
					if c == filepath.Clean(top) || (target != "" && c == filepath.Clean(target)) {
						shown = append(shown, wt)
					}
				}
			}
			fmt.Fprintf(&sb, "\n  <worktrees count=\"%d\">", len(wts))
			for i, wt := range shown {
				if i == gitMaxListed {
					fmt.Fprintf(&sb, "\n    <more count=\"%d\" />", len(shown)-gitMaxListed)
					break
				}
				fmt.Fprintf(&sb, "\n    <worktree path=\"%s\" head=\"%s\"", mcp.EscapeAttr(wt.Path), short(wt.Head))
				if wt.Branch != "" {
					fmt.Fprintf(&sb, ` branch="%s"`, mcp.EscapeAttr(wt.Branch))
				}
				if filepath.Clean(wt.Path) == filepath.Clean(top) {
					sb.WriteString(` indexed="true"`)
				}
				sb.WriteString(" />")
			}
			if n := len(wts) - len(shown); n > 0 {
				fmt.Fprintf(&sb, "\n    <omitted count=\"%d\" reason=\"pass all_worktrees=true to list them\" />", n)
			}
			sb.WriteString("\n  </worktrees>")
		}

		// Another worktree: which of its files graphin's answers may not
		// match — those that differ from the indexed checkout's HEAD, its
		// untracked files, and the indexed checkout's own uncommitted ones.
		if dir != "" && own.Head != "" {
			set := map[string]bool{}
			if out, err := r.Git(ctx, dir, "diff", "--name-only", "-z", own.Head); err == nil {
				for _, p := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
					if p != "" {
						set[p] = true
					}
				}
			}
			for _, list := range [][]string{st.Untracked, own.Staged, own.Unstaged, own.Untracked} {
				for _, p := range list {
					set[p] = true
				}
			}
			paths := make([]string, 0, len(set))
			for p := range set {
				paths = append(paths, p)
			}
			sort.Strings(paths)
			writePathList(&sb, "differs_from_index", paths)
		}

		switch state := r.GhState(ctx); state {
		case gitx.GhOK:
			if dir == "" {
				pr, err := r.CurrentPR(ctx)
				switch {
				case err != nil:
					degraded(&sb, "pr", gitx.GhFailed)
				case pr != nil:
					writePR(&sb, pr)
				default:
					// Said outright, so "no pull request" never reads as
					// "did not look".
					sb.WriteString("\n  <pr none=\"true\" source=\"gh\" />")
				}
			}
		default:
			degraded(&sb, "pr", state)
		}
		sb.WriteString("\n</git_status>")
		body := sb.String()
		return body + costLine(len(body)), false
	}
}

func writePathList(sb *strings.Builder, tag string, paths []string) {
	if len(paths) == 0 {
		return
	}
	fmt.Fprintf(sb, "\n  <%s count=\"%d\">", tag, len(paths))
	for i, p := range paths {
		if i == gitMaxListed {
			fmt.Fprintf(sb, "\n    <more count=\"%d\" />", len(paths)-gitMaxListed)
			break
		}
		fmt.Fprintf(sb, "\n    <file path=\"%s\" />", mcp.EscapeAttr(p))
	}
	fmt.Fprintf(sb, "\n  </%s>", tag)
}

func writePR(sb *strings.Builder, pr *gitx.PR) {
	fmt.Fprintf(sb, "\n  <pr number=\"%d\" title=\"%s\" source=\"%s\"", pr.Number, mcp.EscapeAttr(pr.Title), pr.Source)
	if pr.State != "" {
		fmt.Fprintf(sb, ` state="%s"`, mcp.EscapeAttr(pr.State))
	}
	if pr.Draft {
		sb.WriteString(` draft="true"`)
	}
	if pr.Base != "" {
		fmt.Fprintf(sb, ` base="%s"`, mcp.EscapeAttr(pr.Base))
	}
	if pr.HeadSHA != "" {
		fmt.Fprintf(sb, ` head="%s"`, short(pr.HeadSHA))
	}
	if pr.Checks != nil {
		fmt.Fprintf(sb, ` checks_success="%d" checks_failure="%d" checks_pending="%d"`,
			pr.Checks["success"], pr.Checks["failure"], pr.Checks["pending"])
	}
	sb.WriteString(" />")
}

// --------------------------------------------------------------- git_changes

type unitChange struct {
	id, name, kind string
	from, to       int
	change         string
}

// lineOffsets returns the byte offset each line starts at (1-based index).
func lineOffsets(src []byte) []int {
	offs := []int{0, 0}
	for i, b := range src {
		if b == '\n' {
			offs = append(offs, i+1)
		}
	}
	return offs
}

func lineSpan(offs []int, size, line int) (uint32, uint32, bool) {
	if line < 1 || line >= len(offs) {
		return 0, 0, false
	}
	start := offs[line]
	end := size
	if line+1 < len(offs) {
		end = offs[line+1] - 1
	}
	if end < start {
		end = start
	}
	return uint32(start), uint32(end), true
}

func lineOf(offs []int, b uint32) int {
	i := sort.Search(len(offs), func(i int) bool { return offs[i] > int(b) })
	if i <= 1 {
		return 1
	}
	return i - 1
}

// changedUnits maps the new-side lines of hunks in the working-tree file rel
// to the smallest units that own them. File-level nodes are left out: a
// change outside every unit is the file's, which the file entry already says.
func changedUnits(ws *workspace.Workspace, rel string, hunks []gitx.Hunk) []unitChange {
	if !ws.Bootstrapped() {
		return nil
	}
	nodes := ws.NodesInFiles([]string{rel})[rel]
	if len(nodes) == 0 {
		return nil
	}
	src, err := os.ReadFile(filepath.Join(ws.Root, rel))
	if err != nil {
		return nil
	}
	offs := lineOffsets(src)
	inserted := map[int]bool{} // lines that came from pure insertions
	touched := map[string]bool{}
	mapped := 0
	for _, h := range hunks {
		lines := []int{h.NewStart}
		if h.NewLines > 0 {
			lines = lines[:0]
			for l := h.NewStart; l < h.NewStart+h.NewLines; l++ {
				lines = append(lines, l)
				if h.OldLines == 0 {
					inserted[l] = true
				}
			}
		} else if h.NewStart < 1 {
			lines = []int{1}
		}
		for _, l := range lines {
			if mapped++; mapped > gitMaxMapLines {
				break
			}
			s, e, ok := lineSpan(offs, len(src), l)
			if !ok {
				continue
			}
			if id, ok := workspace.NodeAtLine(nodes, s, e); ok && id != rel {
				touched[id] = true
			}
		}
	}
	span := map[string]workspace.FileNode{}
	for _, n := range nodes {
		span[n.ID] = n
	}
	var res []unitChange
	for id := range touched {
		n := span[id]
		from, to := lineOf(offs, n.StartByte), lineOf(offs, n.EndByte)
		change := "added"
		for l := from; l <= to; l++ {
			if !inserted[l] {
				change = "modified"
				break
			}
		}
		res = append(res, unitChange{id: id, name: ws.DisplayName(id), kind: ws.NodeKind(id), from: from, to: to, change: change})
	}
	sort.Slice(res, func(i, j int) bool {
		return res[i].from < res[j].from || (res[i].from == res[j].from && res[i].id < res[j].id)
	})
	return res
}

func countLines(path string) int {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return 0
	}
	n := strings.Count(string(b), "\n")
	if b[len(b)-1] != '\n' {
		n++
	}
	return n
}

func gitChangesHandler(ws *workspace.Workspace) mcp.ToolHandler {
	type args struct {
		Base   string `json:"base"`
		Head   string `json:"head"`
		Commit string `json:"commit"`
		PR     int    `json:"pr"`
		Path   string `json:"path"`
		Detail string `json:"detail"`
	}
	return func(ctx context.Context, raw json.RawMessage) (string, bool) {
		var a args
		_ = json.Unmarshal(raw, &a)
		st := ws.FSM.Status()
		detail, msg := parseDetail(a.Detail, "files", "patch")
		if msg != "" {
			return mcp.ErrorXML(mcp.ErrInternal, msg, &st), true
		}
		modes := 0
		for _, set := range []bool{a.Base != "" || a.Head != "", a.Commit != "", a.PR != 0} {
			if set {
				modes++
			}
		}
		if modes > 1 {
			return mcp.ErrorXML(mcp.ErrInternal, "pass base/head, commit, or pr — one of them", &st), true
		}
		r := runnerFor(ws)
		if _, err := r.Toplevel(ctx); err != nil {
			return gitErr(ws, err), true
		}
		var paths []string
		if p := strings.Trim(strings.TrimSpace(a.Path), "/"); p != "" {
			paths = []string{p}
		}

		var head strings.Builder // attributes of <changes>
		var notes strings.Builder
		var baseSHA, headSHA string // headSHA "" = working tree
		source := "git"
		var pr *gitx.PR

		switch {
		case a.PR != 0:
			if state := r.GhState(ctx); state == gitx.GhOK {
				p, err := r.PRByNumber(ctx, a.PR, false)
				if err != nil {
					degraded(&notes, "pr", gitx.GhFailed)
				} else {
					pr = p
				}
			} else {
				degraded(&notes, "pr", state)
			}
			if pr != nil && pr.HeadSHA != "" && r.HasObject(ctx, pr.HeadSHA) {
				headSHA = pr.HeadSHA
				for _, cand := range []string{"origin/" + pr.Base, pr.Base} {
					if sha, err := r.Commit(ctx, cand); err == nil {
						baseSHA, _ = r.MergeBase(ctx, sha, headSHA)
						break
					}
				}
			}
			if pr != nil && baseSHA == "" {
				// The head is not here: report what the remote says.
				return prFromRemote(ctx, ws, r, pr, a.Path, detail == "patch"), false
			}
			if pr == nil {
				sha, err := r.PRHeadViaRemote(ctx, a.PR)
				if err != nil || !r.HasObject(ctx, sha) {
					return mcp.ErrorXML(mcp.ErrBadRef, fmt.Sprintf(
						"pull request %d is not available locally and GitHub could not be asked; pass its base and head refs instead", a.PR), &st), true
				}
				headSHA = sha
				_, defRef, _ := r.DefaultBranch(ctx)
				if defRef == "" {
					return mcp.ErrorXML(mcp.ErrBadRef, "no default branch to diff the pull request against; pass base and head", &st), true
				}
				defSHA, _ := r.Commit(ctx, defRef)
				baseSHA, _ = r.MergeBase(ctx, defSHA, headSHA)
				source = "git"
			} else {
				source = "gh"
			}
			fmt.Fprintf(&head, ` pr="%d"`, a.PR)
		case a.Commit != "":
			sha, err := r.Commit(ctx, a.Commit)
			if err != nil {
				return gitErr(ws, err), true
			}
			headSHA = sha
			if parent, err := r.Commit(ctx, sha+"^"); err == nil {
				baseSHA = parent
			} else {
				baseSHA = emptyTreeSHA1
			}
			fmt.Fprintf(&head, ` commit="%s"`, short(sha))
		default:
			if a.Head != "" {
				sha, err := r.Commit(ctx, a.Head)
				if err != nil {
					return gitErr(ws, err), true
				}
				headSHA = sha
			}
			if a.Base != "" {
				sha, err := r.Commit(ctx, a.Base)
				if err != nil {
					return gitErr(ws, err), true
				}
				baseSHA = sha
				fmt.Fprintf(&head, ` base="%s"`, mcp.EscapeAttr(a.Base))
			} else {
				name, ref, _ := r.DefaultBranch(ctx)
				if ref == "" {
					return mcp.ErrorXML(mcp.ErrBadRef, "no default branch found; pass base", &st), true
				}
				defSHA, _ := r.Commit(ctx, ref)
				tip := headSHA
				if tip == "" {
					tip, _ = r.Commit(ctx, "HEAD")
				}
				baseSHA, _ = r.MergeBase(ctx, defSHA, tip)
				fmt.Fprintf(&head, ` base="merge-base of %s"`, mcp.EscapeAttr(name))
			}
		}
		fmt.Fprintf(&head, ` base_sha="%s"`, short(baseSHA))
		if headSHA == "" {
			fmt.Fprintf(&head, ` head="%s"`, worktreeHeadName)
		} else {
			fmt.Fprintf(&head, ` head_sha="%s"`, short(headSHA))
		}

		files, err := r.Changes(ctx, baseSHA, headSHA, paths)
		if err != nil {
			return gitErr(ws, err), true
		}
		gitx.SortChanges(files)

		// Units only where the head side is the file graphin indexed: the
		// working tree itself, or a commit whose copy of the file is
		// byte-identical to it — a merged change whose files were not
		// edited since still maps onto today's units.
		live := map[string]bool{}
		if headSHA == "" {
			for _, f := range files {
				live[f.Path] = f.Status != "D"
			}
		} else {
			var ps []string
			for _, f := range files {
				if f.Status != "D" {
					ps = append(ps, f.Path)
				}
			}
			live = r.SameAsWorkingTree(ctx, headSHA, ps)
		}
		var hunks map[string][]gitx.Hunk
		var livePaths []string
		for _, f := range files {
			if live[f.Path] && f.Status != "??" {
				livePaths = append(livePaths, f.Path)
			}
		}
		if len(livePaths) > 0 && ws.Bootstrapped() {
			hunks, _ = r.Hunks(ctx, baseSHA, headSHA, livePaths)
		}
		var patches map[string]string
		if detail == "patch" {
			p, err := r.Patch(ctx, baseSHA, headSHA, paths)
			if err != nil {
				return gitErr(ws, err), true
			}
			patches = gitx.SplitPatch(p)
		}

		var sb strings.Builder
		writeStatusPrefix(&sb, ws)
		fmt.Fprintf(&sb, "<changes%s files=\"%d\" source=\"%s\"", head.String(), len(files), source)
		if detail == "patch" {
			sb.WriteString(` detail="patch"`)
		}
		sb.WriteString(">")
		if pr != nil {
			writePR(&sb, pr)
		}
		sb.WriteString(notes.String())
		if headSHA != "" {
			stale := 0
			for _, f := range files {
				if f.Status != "D" && !live[f.Path] {
					stale++
				}
			}
			if stale > 0 {
				fmt.Fprintf(&sb, "\n  <hint>%d file(s) changed again after this head, so their units are not listed; read them at the ref with lines from the patch</hint>", stale)
			}
		}
		const footer = "\n</changes>"
		omitted := 0
		for _, f := range files {
			var fb strings.Builder
			fmt.Fprintf(&fb, "\n  <file path=\"%s\" status=\"%s\"", mcp.EscapeAttr(f.Path), f.Status)
			if f.OldPath != "" {
				fmt.Fprintf(&fb, ` from="%s"`, mcp.EscapeAttr(f.OldPath))
			}
			var units []unitChange
			switch {
			case f.Binary:
				fb.WriteString(` binary="true"`)
			case f.Status == "??":
				n := countLines(filepath.Join(ws.Root, f.Path))
				fmt.Fprintf(&fb, ` added="%d"`, n)
				if n > 0 {
					units = changedUnits(ws, f.Path, []gitx.Hunk{{NewStart: 1, NewLines: n}})
				}
			default:
				fmt.Fprintf(&fb, ` added="%d" removed="%d"`, f.Added, f.Removed)
				if hs, ok := hunks[f.Path]; ok && live[f.Path] {
					units = changedUnits(ws, f.Path, hs)
				}
			}
			patch := patches[f.Path]
			if len(units) == 0 && patch == "" {
				fb.WriteString(" />")
			} else {
				fb.WriteString(">")
				for i, u := range units {
					if i == gitMaxUnits {
						fmt.Fprintf(&fb, "\n    <more units=\"%d\" />", len(units)-gitMaxUnits)
						break
					}
					fmt.Fprintf(&fb, "\n    <unit id=\"%s\" name=\"%s\"", mcp.EscapeAttr(u.id), mcp.EscapeAttr(u.name))
					if u.kind != "" {
						fmt.Fprintf(&fb, ` kind="%s"`, mcp.EscapeAttr(u.kind))
					}
					fmt.Fprintf(&fb, ` lines="%d-%d" change="%s" />`, u.from, u.to, u.change)
				}
				if patch != "" {
					fb.WriteString("\n    <patch>\n")
					mcp.WriteCDATA(&fb, patch)
					fb.WriteString("\n    </patch>")
				}
				fb.WriteString("\n  </file>")
			}
			if sb.Len()+fb.Len()+len(footer)+80 > gitBudget {
				omitted++
				continue
			}
			sb.WriteString(fb.String())
		}
		if omitted > 0 {
			fmt.Fprintf(&sb, "\n  <folded what=\"files\" count=\"%d\" />", omitted)
			sb.WriteString("\n  <hint>narrow with path to see the folded files</hint>")
		}
		body := sb.String() + footer
		return body + costLine(len(body)), false
	}
}

// prFromRemote answers for a pull request whose head is not available
// locally: the file list gh reports, and its patch when asked.
func prFromRemote(ctx context.Context, ws *workspace.Workspace, r *gitx.Runner, pr *gitx.PR, path string, patch bool) string {
	var patches map[string]string
	if patch {
		if p, err := r.PRDiff(ctx, pr.Number); err == nil {
			patches = gitx.SplitPatch(p)
		}
	}
	path = strings.Trim(strings.TrimSpace(path), "/")
	var sb strings.Builder
	writeStatusPrefix(&sb, ws)
	files := pr.Files
	if path != "" {
		var keep []gitx.FileChange
		for _, f := range files {
			if f.Path == path || strings.HasPrefix(f.Path, path+"/") {
				keep = append(keep, f)
			}
		}
		files = keep
	}
	gitx.SortChanges(files)
	fmt.Fprintf(&sb, "<changes pr=\"%d\" files=\"%d\" source=\"gh\">", pr.Number, len(files))
	writePR(&sb, pr)
	sb.WriteString("\n  <hint>the pull request's head commit is not in this clone, so changed units are not listed</hint>")
	const footer = "\n</changes>"
	omitted := 0
	for _, f := range files {
		var fb strings.Builder
		fmt.Fprintf(&fb, "\n  <file path=\"%s\" added=\"%d\" removed=\"%d\"", mcp.EscapeAttr(f.Path), f.Added, f.Removed)
		if p := patches[f.Path]; p != "" {
			fb.WriteString(">\n    <patch>\n")
			mcp.WriteCDATA(&fb, p)
			fb.WriteString("\n    </patch>\n  </file>")
		} else {
			fb.WriteString(" />")
		}
		if sb.Len()+fb.Len()+len(footer)+80 > gitBudget {
			omitted++
			continue
		}
		sb.WriteString(fb.String())
	}
	if omitted > 0 {
		fmt.Fprintf(&sb, "\n  <folded what=\"files\" count=\"%d\" />", omitted)
	}
	body := sb.String() + footer
	return body + costLine(len(body))
}

// --------------------------------------------------------------- git_history

func gitHistoryHandler(ws *workspace.Workspace) mcp.ToolHandler {
	type args struct {
		Symbol string `json:"symbol"`
		Path   string `json:"path"`
		Range  string `json:"range"`
		Since  string `json:"since"`
		Text   string `json:"text"`
		Limit  int    `json:"limit"`
		Detail string `json:"detail"`
	}
	return func(ctx context.Context, raw json.RawMessage) (string, bool) {
		var a args
		_ = json.Unmarshal(raw, &a)
		st := ws.FSM.Status()
		detail, msg := parseDetail(a.Detail, detailIDs, detailFull)
		if msg != "" {
			return mcp.ErrorXML(mcp.ErrInternal, msg, &st), true
		}
		if a.Symbol != "" && a.Path != "" {
			return mcp.ErrorXML(mcp.ErrInternal, "pass symbol or path, not both", &st), true
		}
		if a.Limit <= 0 {
			a.Limit = 10
		}
		if a.Limit > gitMaxHistory {
			a.Limit = gitMaxHistory
		}
		r := runnerFor(ws)
		if _, err := r.Toplevel(ctx); err != nil {
			return gitErr(ws, err), true
		}
		q := gitx.LogQuery{Range: strings.TrimSpace(a.Range), Since: strings.TrimSpace(a.Since),
			Text: a.Text, Limit: a.Limit, Full: detail == detailFull}

		var target strings.Builder
		if s := strings.TrimSpace(a.Symbol); s != "" {
			if !ensureBootstrapped(ctx, ws) {
				return notBootstrapped(ws), true
			}
			res := resolveRef(ws, s)
			if res.id == "" {
				return refFailure(ws, s, res), true
			}
			cb, err := ws.ReadCode(res.id)
			if err != nil {
				code, m := readErr(err, res.id)
				return mcp.ErrorXML(code, m, &st), true
			}
			from, to, ok := headLines(ctx, r, cb.RelPath, cb.StartLine, cb.EndLine)
			if !ok {
				return mcp.ErrorXML(mcp.ErrInternal, fmt.Sprintf("%s is not committed yet, so it has no history", cb.RelPath), &st), true
			}
			q.LineL = fmt.Sprintf("%d,%d:%s", from, to, cb.RelPath)
			fmt.Fprintf(&target, ` id="%s" file="%s" lines="%d-%d"`, mcp.EscapeAttr(res.id), mcp.EscapeAttr(cb.RelPath), cb.StartLine, cb.EndLine)
		} else if p := strings.Trim(strings.TrimSpace(a.Path), "/"); p != "" {
			q.Path = p
			if fi, err := os.Stat(filepath.Join(ws.Root, p)); err == nil && !fi.IsDir() {
				q.Follow = true
			}
			fmt.Fprintf(&target, ` path="%s"`, mcp.EscapeAttr(p))
		}
		if q.Range != "" {
			fmt.Fprintf(&target, ` range="%s"`, mcp.EscapeAttr(q.Range))
		}

		commits, err := r.Log(ctx, q)
		if err != nil {
			return gitErr(ws, err), true
		}

		// Pull requests: gh first, the commit subject otherwise.
		var notes strings.Builder
		prs := map[string]gitx.PR{}
		prSource := "git"
		if state := r.GhState(ctx); state == gitx.GhOK && len(commits) > 0 {
			shas := make([]string, len(commits))
			for i, c := range commits {
				shas[i] = c.SHA
			}
			if m, err := r.CommitPRs(ctx, shas); err == nil {
				prs, prSource = m, "gh"
			} else {
				degraded(&notes, "pr", gitx.GhFailed)
			}
		} else if state != gitx.GhOK {
			degraded(&notes, "pr", state)
		}
		if prSource == "git" {
			for _, c := range commits {
				if n := gitx.PRFromSubject(c.Subject); n > 0 {
					prs[c.SHA] = gitx.PR{Number: n, Source: "git"}
				}
			}
		}

		var sb strings.Builder
		writeStatusPrefix(&sb, ws)
		fmt.Fprintf(&sb, "<history%s commits=\"%d\" pr_source=\"%s\"", target.String(), len(commits), prSource)
		if detail == detailFull {
			sb.WriteString(` detail="full"`)
		}
		sb.WriteString(">")
		sb.WriteString(notes.String())
		const footer = "\n</history>"
		folded := 0
		for _, c := range commits {
			var cb strings.Builder
			fmt.Fprintf(&cb, "\n  <commit sha=\"%s\" date=\"%s\" author=\"%s\"", c.Short, c.Date, mcp.EscapeAttr(c.Author))
			if p, ok := prs[c.SHA]; ok {
				fmt.Fprintf(&cb, ` pr="%d"`, p.Number)
				if p.Title != "" {
					fmt.Fprintf(&cb, ` pr_title="%s"`, mcp.EscapeAttr(p.Title))
				}
			}
			if detail != detailFull {
				fmt.Fprintf(&cb, ">%s</commit>", mcp.EscapeText(c.Subject))
			} else {
				fmt.Fprintf(&cb, ">\n    <subject>%s</subject>", mcp.EscapeText(c.Subject))
				if c.Body != "" {
					fmt.Fprintf(&cb, "\n    <body>%s</body>", mcp.EscapeText(truncRunes(c.Body, gitMaxBodyRunes)))
				}
				for _, f := range c.Files {
					fmt.Fprintf(&cb, "\n    <file status=\"%s\" path=\"%s\" />", f.Status, mcp.EscapeAttr(f.Path))
				}
				cb.WriteString("\n  </commit>")
			}
			if sb.Len()+cb.Len()+len(footer)+80 > gitBudget {
				folded++
				continue
			}
			sb.WriteString(cb.String())
		}
		if detail == detailFull && prSource == "gh" {
			seen := map[int]bool{}
			for _, c := range commits {
				p, ok := prs[c.SHA]
				if !ok || seen[p.Number] || len(seen) == gitMaxPRBodies {
					continue
				}
				seen[p.Number] = true
				full, err := r.PRByNumber(ctx, p.Number, true)
				if err != nil || strings.TrimSpace(full.Body) == "" {
					continue
				}
				var pb strings.Builder
				fmt.Fprintf(&pb, "\n  <pr number=\"%d\" title=\"%s\">%s</pr>", full.Number, mcp.EscapeAttr(full.Title),
					mcp.EscapeText(truncRunes(strings.TrimSpace(full.Body), gitMaxBodyRunes)))
				if sb.Len()+pb.Len()+len(footer)+80 <= gitBudget {
					sb.WriteString(pb.String())
				}
			}
		}
		if folded > 0 {
			fmt.Fprintf(&sb, "\n  <folded what=\"commits\" count=\"%d\" />", folded)
		}
		if len(commits) == 0 {
			sb.WriteString("\n  <hint>no commit matched; widen since or range, or check the path</hint>")
		}
		body := sb.String() + footer
		return body + costLine(len(body)), false
	}
}

// headLines maps a working-tree line range of rel to HEAD's numbering, which
// is what a line-range log starts from. ok is false for an untracked file.
func headLines(ctx context.Context, r *gitx.Runner, rel string, from, to int) (int, int, bool) {
	head, err := r.Commit(ctx, "HEAD")
	if err != nil || r.ObjectType(ctx, head, rel) != "blob" {
		return 0, 0, false
	}
	hunks, err := r.Hunks(ctx, head, "", []string{rel})
	if err != nil {
		return from, to, true
	}
	shift := func(line int) int {
		d := 0
		for _, h := range hunks[rel] {
			if h.NewStart+h.NewLines <= line && h.NewLines > 0 || (h.NewLines == 0 && h.NewStart < line) {
				d += h.OldLines - h.NewLines
			}
		}
		return line + d
	}
	f, t := shift(from), shift(to)
	if f < 1 {
		f = 1
	}
	if t < f {
		t = f
	}
	return f, t, true
}

// --------------------------------------------------------- ref on read/search

var pathLineSpec = regexp.MustCompile(`^(.*[/.].*?)(?::(\d+)(?:-(\d+))?)?$`)

// readAtRef answers read_code with a ref: a file, part of one, or a
// directory listing, as the file was at that ref.
func readAtRef(ctx context.Context, ws *workspace.Workspace, ref, symbol, lines string) (string, bool) {
	st := ws.FSM.Status()
	m := pathLineSpec.FindStringSubmatch(strings.TrimSpace(symbol))
	if m == nil {
		return mcp.ErrorXML(mcp.ErrInternal, fmt.Sprintf(
			"with ref, pass a path, path:line or path:start-end — not a name (%q); find the file first, then read it at the ref", symbol), &st), true
	}
	path := strings.Trim(m[1], "/")
	r := runnerFor(ws)
	sha, err := r.Commit(ctx, ref)
	if err != nil {
		return gitErr(ws, err), true
	}
	switch r.ObjectType(ctx, sha, path) {
	case "tree":
		names, err := r.ListTree(ctx, sha, path)
		if err != nil {
			return gitErr(ws, err), true
		}
		var sb strings.Builder
		writeStatusPrefix(&sb, ws)
		fmt.Fprintf(&sb, "<tree path=\"%s/\" ref=\"%s\" commit=\"%s\" entries=\"%d\">", mcp.EscapeAttr(path), mcp.EscapeAttr(ref), short(sha), len(names))
		for i, n := range names {
			if i == gitMaxTreeList {
				fmt.Fprintf(&sb, "\n  <more count=\"%d\" />", len(names)-gitMaxTreeList)
				break
			}
			fmt.Fprintf(&sb, "\n  <entry name=\"%s\" />", mcp.EscapeAttr(n))
		}
		sb.WriteString("\n</tree>")
		body := sb.String()
		return body + costLine(len(body)), false
	case "blob":
	default:
		return mcp.ErrorXML(mcp.ErrNodeNotFound, fmt.Sprintf("%s does not exist at %s", path, ref), &st), true
	}
	blob, err := r.Blob(ctx, sha, path)
	if err != nil {
		return gitErr(ws, err), true
	}
	if strings.IndexByte(string(blob[:min(len(blob), 8000)]), 0) >= 0 {
		return mcp.ErrorXML(mcp.ErrInternal, fmt.Sprintf("%s is binary at %s", path, ref), &st), true
	}
	all := strings.SplitAfter(string(blob), "\n")
	if len(all) > 0 && all[len(all)-1] == "" {
		all = all[:len(all)-1]
	}
	from, to, kind := 1, len(all), ""
	switch {
	case lines != "":
		f, t, err := parseLines(lines)
		if err != nil {
			return mcp.ErrorXML(mcp.ErrInternal, err.Error(), &st), true
		}
		from, to, kind = f, t, "range"
	case m[3] != "":
		f, _ := strconv.Atoi(m[2])
		t, _ := strconv.Atoi(m[3])
		from, to, kind = f, t, "range"
	case m[2] != "":
		l, _ := strconv.Atoi(m[2])
		from, to, kind = l-gitRefWindow, l+gitRefWindow, "range"
	}
	if from < 1 {
		from = 1
	}
	if to > len(all) {
		to = len(all)
	}
	if from > to && len(all) > 0 {
		return mcp.ErrorXML(mcp.ErrInternal, fmt.Sprintf("%s has %d lines at %s", path, len(all), ref), &st), true
	}
	var code strings.Builder
	partial := false
	for i := from; i <= to; i++ {
		if code.Len()+len(all[i-1]) > gitBudget-600 {
			to, partial = i-1, true
			break
		}
		code.WriteString(all[i-1])
	}
	var sb strings.Builder
	writeStatusPrefix(&sb, ws)
	fmt.Fprintf(&sb, `<code_block file="%s" ref="%s" commit="%s" lines="%d-%d"`, mcp.EscapeAttr(path), mcp.EscapeAttr(ref), short(sha), from, to)
	if kind != "" {
		fmt.Fprintf(&sb, ` kind="%s"`, kind)
	}
	if partial {
		sb.WriteString(` partial="true"`)
	}
	sb.WriteString(">\n")
	mcp.WriteCDATA(&sb, strings.TrimSuffix(code.String(), "\n"))
	sb.WriteString("\n</code_block>")
	if partial {
		fmt.Fprintf(&sb, "\n<hint>the file has %d lines; read the rest with lines</hint>", len(all))
	}
	body := sb.String()
	return body + costLine(len(body)), false
}

// keywordAtRef answers search_keyword with a ref.
func keywordAtRef(ctx context.Context, ws *workspace.Workspace, ref, pattern string, regex bool, pathSub string, topK int) (string, bool) {
	r := runnerFor(ws)
	sha, err := r.Commit(ctx, ref)
	if err != nil {
		return gitErr(ws, err), true
	}
	hits, err := r.Grep(ctx, sha, pattern, regex)
	if err != nil {
		return gitErr(ws, err), true
	}
	type file struct {
		path  string
		lines []gitx.GrepHit
		n     int
	}
	byPath := map[string]*file{}
	var order []*file
	for _, h := range hits {
		if pathSub != "" && !strings.Contains(h.Path, pathSub) {
			continue
		}
		f := byPath[h.Path]
		if f == nil {
			f = &file{path: h.Path}
			byPath[h.Path] = f
			order = append(order, f)
		}
		f.n++
		if len(f.lines) < keywordMaxLines {
			f.lines = append(f.lines, h)
		}
	}
	sort.SliceStable(order, func(i, j int) bool {
		di, dj := isDataPath(order[i].path), isDataPath(order[j].path)
		if di != dj {
			return !di
		}
		return order[i].n > order[j].n
	})
	if len(order) > topK {
		order = order[:topK]
	}
	// Node ids only where the file at the ref is the file graphin indexed.
	var ps []string
	for _, f := range order {
		ps = append(ps, f.path)
	}
	same := map[string]bool{}
	byFile := map[string][]workspace.FileNode{}
	if ws.Bootstrapped() {
		same = r.SameAsWorkingTree(ctx, sha, ps)
		var live []string
		for _, p := range ps {
			if same[p] {
				live = append(live, p)
			}
		}
		byFile = ws.NodesInFiles(live)
	}
	mode := "literal"
	if regex {
		mode = "regex"
	}
	var sb strings.Builder
	writeStatusPrefix(&sb, ws)
	fmt.Fprintf(&sb, `<results retriever="keyword" mode="%s" files="%d" ref="%s" commit="%s">`,
		mode, len(order), mcp.EscapeAttr(ref), short(sha))
	const footer = "\n</results>"
	for i, f := range order {
		var fb strings.Builder
		fmt.Fprintf(&fb, "\n  <file path=\"%s\" matches=\"%d\" rank=\"%d\"", mcp.EscapeAttr(f.path), f.n, i+1)
		if !same[f.path] {
			fb.WriteString(` differs_from_working_tree="true"`)
		}
		fb.WriteString(">")
		var offs []int
		var size int
		if same[f.path] {
			if src, err := os.ReadFile(filepath.Join(ws.Root, f.path)); err == nil {
				offs, size = lineOffsets(src), len(src)
			}
		}
		for _, h := range f.lines {
			id := ""
			if offs != nil {
				if s, e, ok := lineSpan(offs, size, h.Line); ok {
					id, _ = workspace.NodeAtLine(byFile[f.path], s, e)
				}
			}
			if id != "" {
				fmt.Fprintf(&fb, "\n    <node id=\"%s\" line=\"%d\" match_type=\"keyword\">", mcp.EscapeAttr(id), h.Line)
			} else {
				fmt.Fprintf(&fb, "\n    <node line=\"%d\" match_type=\"keyword\">", h.Line)
			}
			fb.WriteString(mcp.EscapeText(truncRunes(h.Text, keywordMaxText)))
			fb.WriteString("</node>")
		}
		fb.WriteString("\n  </file>")
		if sb.Len()+fb.Len()+len(footer) > keywordBudget {
			fmt.Fprintf(&sb, "\n  <file path=\"%s\" matches=\"%d\" rank=\"%d\" omitted=\"budget\" />", mcp.EscapeAttr(f.path), f.n, i+1)
			continue
		}
		sb.WriteString(fb.String())
	}
	if len(order) == 0 {
		fmt.Fprintf(&sb, "\n  <hint>no line contains this text at %s</hint>", mcp.EscapeText(ref))
	}
	body := sb.String() + footer
	return body + costLine(len(body)), false
}

// registerGit adds the three git tools. They load up front with the
// navigation loop: two in three exploring agents reached for git
// (docs/git-tools-design.md §1.2), and a deferred tool is not chosen.
func registerGit(reg *mcp.Registry, ws *workspace.Workspace) {
	reg.Register(&mcp.Tool{
		Name:        "git_status",
		Description: descGitStatus,
		InputSchema: objSchema(map[string]any{
			"worktree":      map[string]any{"type": "string", "description": "A worktree path; default the indexed one."},
			"all_worktrees": map[string]any{"type": "boolean", "description": "List every worktree, not only the indexed one and the one asked about."},
		}, nil),
		Handler: gitStatusHandler(ws),
	})
	reg.Register(&mcp.Tool{
		Name:        "git_changes",
		Description: descGitChanges,
		InputSchema: objSchema(map[string]any{
			"base":   map[string]any{"type": "string", "description": "Ref to compare from; default the merge-base with the default branch."},
			"head":   map[string]any{"type": "string", "description": "Ref to compare to; default the working tree."},
			"commit": map[string]any{"type": "string", "description": "One commit's own changes."},
			"pr":     map[string]any{"type": "integer", "description": "Pull request number."},
			"path":   map[string]any{"type": "string", "description": "Only this file or directory."},
			"detail": map[string]any{
				"type": "string", "enum": []string{"files", "patch"}, "default": "files",
				"description": "files (default) | patch.",
			},
		}, nil),
		Handler: gitChangesHandler(ws),
	})
	reg.Register(&mcp.Tool{
		Name:        "git_history",
		Description: descGitHistory,
		InputSchema: objSchema(map[string]any{
			"symbol": map[string]any{"type": "string", "description": refParamDesc},
			"path":   map[string]any{"type": "string", "description": "File or directory."},
			"range":  map[string]any{"type": "string", "description": "a..b"},
			"since":  map[string]any{"type": "string", "description": "Date or age, e.g. 2026-11-01 or \"2 weeks ago\"."},
			"text":   map[string]any{"type": "string", "description": "Commits that added or removed this text."},
			"limit":  map[string]any{"type": "integer", "default": 10, "maximum": gitMaxHistory, "description": "Max commits (max 50)."},
			"detail": map[string]any{
				"type": "string", "enum": []string{detailIDs, detailFull}, "default": detailIDs,
				"description": "ids (default) | full.",
			},
		}, nil),
		Handler: gitHistoryHandler(ws),
	})
}
