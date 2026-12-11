package gitx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Status reads the workspace's branch and file state.
func (r *Runner) Status(ctx context.Context, dir string) (Status, error) {
	out, err := r.Git(ctx, dir, "status", "--porcelain=v2", "--branch", "-z", "--untracked-files=all")
	if err != nil {
		return Status{}, err
	}
	return ParseStatus(out), nil
}

// Worktrees lists the repository's worktrees.
func (r *Runner) Worktrees(ctx context.Context) ([]Worktree, error) {
	out, err := r.Git(ctx, "", "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	return ParseWorktrees(out), nil
}

// DefaultBranch names the default branch and a ref for it that exists here
// (origin/<name> when fetched, else <name>). source says who answered.
func (r *Runner) DefaultBranch(ctx context.Context) (name, ref, source string) {
	if r.GhState(ctx) == GhOK {
		if out, err := r.GhRun(ctx, "repo", "view", "--json", "defaultBranchRef", "-q", ".defaultBranchRef.name"); err == nil {
			if n := strings.TrimSpace(string(out)); n != "" {
				name, source = n, "gh"
			}
		}
	}
	if name == "" {
		if out, err := r.Git(ctx, "", "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil {
			name, source = strings.TrimPrefix(strings.TrimSpace(string(out)), "origin/"), "git"
		}
	}
	if name == "" {
		for _, n := range []string{"main", "master"} {
			if _, err := r.Commit(ctx, n); err == nil {
				name, source = n, "git"
				break
			}
		}
	}
	if name == "" {
		return "", "", ""
	}
	for _, cand := range []string{"origin/" + name, name} {
		if _, err := r.Commit(ctx, cand); err == nil {
			return name, cand, source
		}
	}
	return name, "", source
}

// MergeBase is the best common ancestor of a and b.
func (r *Runner) MergeBase(ctx context.Context, a, b string) (string, error) {
	out, err := r.Git(ctx, "", "merge-base", a, b)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// diffArgs builds the shared part of a diff between base and head
// (head "" = the working tree).
func diffArgs(base, head string, paths []string, extra ...string) []string {
	args := append([]string{"diff", "--no-ext-diff", "--no-textconv", "--relative", "-M"}, extra...)
	args = append(args, base)
	if head != "" {
		args = append(args, head)
	}
	args = append(args, "--")
	return append(args, paths...)
}

// Changes lists the files that differ between base and head (head "" = the
// working tree, untracked files included).
func (r *Runner) Changes(ctx context.Context, base, head string, paths []string) ([]FileChange, error) {
	ns, err := r.Git(ctx, "", diffArgs(base, head, paths, "--name-status", "-z")...)
	if err != nil {
		return nil, err
	}
	num, err := r.Git(ctx, "", diffArgs(base, head, paths, "--numstat", "-z")...)
	if err != nil {
		return nil, err
	}
	files := ParseNameStatus(ns)
	counts := ParseNumstat(num)
	for i := range files {
		key := files[i].Path
		if v, ok := counts[key]; ok {
			files[i].Added, files[i].Removed, files[i].Binary = v[0], v[1], v[2] == 1
		}
	}
	if head == "" {
		args := []string{"ls-files", "--others", "--exclude-standard", "-z", "--"}
		out, err := r.Git(ctx, "", append(args, paths...)...)
		if err == nil {
			for _, p := range bytes.Split(bytes.TrimSuffix(out, []byte{0}), []byte{0}) {
				if len(p) > 0 {
					files = append(files, FileChange{Path: string(p), Status: "??"})
				}
			}
		}
	}
	return files, nil
}

// Hunks returns the -U0 hunks between base and head, by new path.
func (r *Runner) Hunks(ctx context.Context, base, head string, paths []string) (map[string][]Hunk, error) {
	out, err := r.Git(ctx, "", diffArgs(base, head, paths, "-U0", "--no-color")...)
	if err != nil {
		return nil, err
	}
	return ParseHunks(out), nil
}

// Patch returns the unified diff for paths.
func (r *Runner) Patch(ctx context.Context, base, head string, paths []string) (string, error) {
	out, err := r.Git(ctx, "", diffArgs(base, head, paths, "--no-color")...)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// SplitPatch cuts a unified diff into per-file pieces keyed by new path.
func SplitPatch(patch string) map[string]string {
	res := map[string]string{}
	var cur string
	var b strings.Builder
	flush := func() {
		if cur != "" {
			res[cur] = b.String()
		}
		b.Reset()
	}
	for _, line := range strings.SplitAfter(patch, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			flush()
			cur = ""
			if i := strings.LastIndex(line, " b/"); i >= 0 {
				cur = strings.TrimSpace(line[i+3:])
			}
		}
		b.WriteString(line)
	}
	flush()
	return res
}

// LogQuery selects commits.
type LogQuery struct {
	Range  string // "a..b"; "" = HEAD
	Path   string
	Follow bool
	Since  string
	Text   string // pickaxe -S
	LineL  string // "start,end:file" for -L
	Limit  int
	Full   bool
}

// Log runs git log for q.
func (r *Runner) Log(ctx context.Context, q LogQuery) ([]Commit, error) {
	args := []string{"log", "--no-color", "--date=short", "--format=" + logFormat, "-n", strconv.Itoa(q.Limit)}
	if q.Since != "" {
		args = append(args, "--since="+q.Since)
	}
	if q.Text != "" {
		args = append(args, "-S"+q.Text)
	}
	if q.LineL != "" {
		args = append(args, "-L"+q.LineL, "-s")
	}
	if q.Follow {
		args = append(args, "--follow")
	}
	if q.Range != "" {
		a, b, isRange := strings.Cut(q.Range, "..")
		if !isRange || unsafeRef(a) || unsafeRef(strings.TrimPrefix(b, ".")) {
			return nil, &Error{KindBadRef, fmt.Sprintf("range %q must be <ref>..<ref>", q.Range)}
		}
		args = append(args, "--end-of-options", q.Range)
	}
	if q.Path != "" && q.LineL == "" {
		args = append(args, "--", q.Path)
	}
	out, err := r.Git(ctx, "", args...)
	if err != nil {
		return nil, err
	}
	commits := ParseLog(out)
	if q.Full && len(commits) > 0 {
		// Every file of each commit, not only those under Path or in the
		// traced lines: what else changed alongside is the point of the full
		// entry. A second pass, because --follow and -L cannot list them.
		files := []string{"log", "--no-walk=unsorted", "--no-color", "--date=short", "--format=" + logFormat, "--name-status"}
		for _, c := range commits {
			files = append(files, c.SHA)
		}
		if out, err := r.Git(ctx, "", files...); err == nil {
			byFull := map[string][]FileChange{}
			for _, c := range ParseLog(out) {
				byFull[c.SHA] = c.Files
			}
			for i := range commits {
				commits[i].Files = byFull[commits[i].SHA]
			}
		}
	}
	return commits, nil
}

// ObjectType is the type of <sha>:<path> ("blob", "tree"), "" if missing.
func (r *Runner) ObjectType(ctx context.Context, sha, path string) string {
	out, err := r.Git(ctx, "", "cat-file", "-t", sha+":./"+path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// Blob reads <sha>:<path>.
func (r *Runner) Blob(ctx context.Context, sha, path string) ([]byte, error) {
	return r.Git(ctx, "", "cat-file", "blob", sha+":./"+path)
}

// ListTree lists the entries of directory path at sha, directories with a
// trailing slash.
func (r *Runner) ListTree(ctx context.Context, sha, path string) ([]string, error) {
	spec := sha + ":./" + strings.Trim(path, "/")
	out, err := r.Git(ctx, "", "ls-tree", "-z", spec)
	if err != nil {
		return nil, err
	}
	var res []string
	for _, rec := range bytes.Split(bytes.TrimSuffix(out, []byte{0}), []byte{0}) {
		meta, name, ok := strings.Cut(string(rec), "\t")
		if !ok {
			continue
		}
		if strings.Contains(meta, " tree ") {
			name += "/"
		}
		res = append(res, name)
	}
	return res, nil
}

// Grep searches the tree at sha, case-insensitively.
func (r *Runner) Grep(ctx context.Context, sha, pattern string, regex bool) ([]GrepHit, error) {
	args := []string{"grep", "-z", "-n", "-I", "-i", "--no-color"}
	if regex {
		args = append(args, "-E")
	} else {
		args = append(args, "-F")
	}
	args = append(args, "-e", pattern, sha)
	out, err := r.Git(ctx, "", args...)
	if err != nil {
		// git grep exits 1 when nothing matched.
		if KindOf(err) == KindFailed && len(out) == 0 {
			return nil, nil
		}
		return nil, err
	}
	return ParseGrep(out, sha), nil
}

// SameAsWorkingTree reports, per path, whether the blob at sha equals the
// file in the working tree.
func (r *Runner) SameAsWorkingTree(ctx context.Context, sha string, paths []string) map[string]bool {
	res := map[string]bool{}
	// hash-object fails the whole batch on one missing file: a file deleted
	// since is simply not the same.
	kept := paths[:0:0]
	for _, p := range paths {
		if fi, err := os.Stat(filepath.Join(r.Root, p)); err == nil && fi.Mode().IsRegular() {
			kept = append(kept, p)
		} else {
			res[p] = false
		}
	}
	paths = kept
	if len(paths) == 0 {
		return res
	}
	specs := make([]string, len(paths))
	for i, p := range paths {
		specs[i] = sha + ":./" + p
	}
	atRef, err := r.Git(ctx, "", append([]string{"rev-parse"}, specs...)...)
	if err != nil {
		return res
	}
	work, err := r.Git(ctx, "", append([]string{"hash-object", "--"}, paths...)...)
	if err != nil {
		return res
	}
	a, b := strings.Fields(string(atRef)), strings.Fields(string(work))
	if len(a) != len(paths) || len(b) != len(paths) {
		return res
	}
	for i, p := range paths {
		res[p] = a[i] == b[i]
	}
	return res
}

// PR is what the tools report about a pull request.
type PR struct {
	Number  int
	Title   string
	State   string
	Draft   bool
	Base    string
	HeadSHA string
	URL     string
	Checks  map[string]int // success / failure / pending
	Files   []FileChange
	Body    string
	Source  string // gh | git
}

type ghPR struct {
	Number      int    `json:"number"`
	Title       string `json:"title"`
	State       string `json:"state"`
	IsDraft     bool   `json:"isDraft"`
	BaseRefName string `json:"baseRefName"`
	HeadRefOid  string `json:"headRefOid"`
	URL         string `json:"url"`
	Body        string `json:"body"`
	Files       []struct {
		Path      string `json:"path"`
		Additions int    `json:"additions"`
		Deletions int    `json:"deletions"`
	} `json:"files"`
	StatusCheckRollup []struct {
		Conclusion string `json:"conclusion"`
		State      string `json:"state"`
		Status     string `json:"status"`
	} `json:"statusCheckRollup"`
}

func (p ghPR) toPR() *PR {
	pr := &PR{Number: p.Number, Title: p.Title, State: p.State, Draft: p.IsDraft, Base: p.BaseRefName,
		HeadSHA: p.HeadRefOid, URL: p.URL, Body: p.Body, Source: "gh"}
	if len(p.StatusCheckRollup) > 0 {
		pr.Checks = map[string]int{}
		for _, c := range p.StatusCheckRollup {
			v := strings.ToUpper(c.Conclusion)
			if v == "" {
				v = strings.ToUpper(c.State)
			}
			switch v {
			case "SUCCESS", "NEUTRAL", "SKIPPED":
				pr.Checks["success"]++
			case "FAILURE", "ERROR", "CANCELLED", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE":
				pr.Checks["failure"]++
			default:
				pr.Checks["pending"]++
			}
		}
	}
	for _, f := range p.Files {
		pr.Files = append(pr.Files, FileChange{Path: f.Path, Status: "M", Added: f.Additions, Removed: f.Deletions})
	}
	return pr
}

// CurrentPR is the pull request of the checked-out branch, via gh. nil
// without an error means the branch has none.
func (r *Runner) CurrentPR(ctx context.Context) (*PR, error) {
	out, err := r.GhRun(ctx, "pr", "view", "--json",
		"number,title,state,isDraft,baseRefName,headRefOid,url,statusCheckRollup")
	if err != nil {
		if strings.Contains(err.Error(), "no pull requests found") {
			return nil, nil
		}
		return nil, err
	}
	var p ghPR
	if err := json.Unmarshal(out, &p); err != nil {
		return nil, &Error{KindFailed, "gh pr view: " + err.Error()}
	}
	return p.toPR(), nil
}

// PRByNumber reads pull request n via gh.
func (r *Runner) PRByNumber(ctx context.Context, n int, withBody bool) (*PR, error) {
	fields := "number,title,state,isDraft,baseRefName,headRefOid,url,files"
	if withBody {
		fields += ",body"
	}
	out, err := r.GhRun(ctx, "pr", "view", strconv.Itoa(n), "--json", fields)
	if err != nil {
		return nil, err
	}
	var p ghPR
	if err := json.Unmarshal(out, &p); err != nil {
		return nil, &Error{KindFailed, "gh pr view: " + err.Error()}
	}
	return p.toPR(), nil
}

// PRDiff is `gh pr diff n`.
func (r *Runner) PRDiff(ctx context.Context, n int) (string, error) {
	out, err := r.GhRun(ctx, "pr", "diff", strconv.Itoa(n), "--color", "never")
	return string(out), err
}

// PRHeadViaRemote finds the head commit of pull request n without gh, from
// the refs/pull/<n>/head ref GitHub publishes. It reads the remote; it never
// fetches.
func (r *Runner) PRHeadViaRemote(ctx context.Context, n int) (string, error) {
	out, err := r.Git(ctx, "", "ls-remote", "origin", fmt.Sprintf("refs/pull/%d/head", n))
	if err != nil {
		return "", err
	}
	f := strings.Fields(string(out))
	if len(f) == 0 {
		return "", &Error{KindBadRef, fmt.Sprintf("origin has no pull request %d", n)}
	}
	return f[0], nil
}

// HasObject reports whether sha is present locally.
func (r *Runner) HasObject(ctx context.Context, sha string) bool {
	_, err := r.Git(ctx, "", "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

var (
	squashPR = regexp.MustCompile(`\(#(\d+)\)\s*$`)
	mergePR  = regexp.MustCompile(`^Merge pull request #(\d+)`)
)

// PRFromSubject reads a PR number from a commit subject: "… (#123)" from a
// squash merge or "Merge pull request #123" from a merge commit.
func PRFromSubject(subject string) int {
	for _, re := range []*regexp.Regexp{squashPR, mergePR} {
		if m := re.FindStringSubmatch(subject); m != nil {
			n, _ := strconv.Atoi(m[1])
			return n
		}
	}
	return 0
}

// CommitPRs maps commit shas to the pull request that merged them, in one
// GraphQL call. Commits with none are absent.
func (r *Runner) CommitPRs(ctx context.Context, shas []string) (map[string]PR, error) {
	_, owner, name := ParseRemote(r.OriginURL(ctx))
	if owner == "" || len(shas) == 0 {
		return map[string]PR{}, nil
	}
	var q strings.Builder
	fmt.Fprintf(&q, "query{repository(owner:%q,name:%q){", owner, name)
	for i, s := range shas {
		fmt.Fprintf(&q, "c%d:object(oid:%q){...on Commit{associatedPullRequests(first:1){nodes{number title}}}}", i, s)
	}
	q.WriteString("}}")
	out, err := r.GhRun(ctx, "api", "graphql", "-f", "query="+q.String())
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data struct {
			Repository map[string]*struct {
				AssociatedPullRequests struct {
					Nodes []struct {
						Number int    `json:"number"`
						Title  string `json:"title"`
					} `json:"nodes"`
				} `json:"associatedPullRequests"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, &Error{KindFailed, "gh api graphql: " + err.Error()}
	}
	res := map[string]PR{}
	for i, s := range shas {
		c := resp.Data.Repository["c"+strconv.Itoa(i)]
		if c == nil || len(c.AssociatedPullRequests.Nodes) == 0 {
			continue
		}
		n := c.AssociatedPullRequests.Nodes[0]
		res[s] = PR{Number: n.Number, Title: n.Title, Source: "gh"}
	}
	return res, nil
}

// SortChanges orders files by lines changed, then path.
func SortChanges(files []FileChange) {
	sort.SliceStable(files, func(i, j int) bool {
		a, b := files[i].Added+files[i].Removed, files[j].Added+files[j].Removed
		if a != b {
			return a > b
		}
		return files[i].Path < files[j].Path
	})
}
