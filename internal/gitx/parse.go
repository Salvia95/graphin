package gitx

import (
	"bytes"
	"strconv"
	"strings"
)

// Status is `git status --porcelain=v2 --branch -z`.
type Status struct {
	Head      string // sha, "" before the first commit
	Branch    string // "" when detached
	Upstream  string
	Ahead     int
	Behind    int
	HasAB     bool
	Staged    []string
	Unstaged  []string
	Untracked []string
	Conflicts []string
}

// ParseStatus reads porcelain v2 with -z. Renames carry their original
// path as an extra NUL-terminated field.
func ParseStatus(out []byte) Status {
	var s Status
	recs := bytes.Split(out, []byte{0})
	for i := 0; i < len(recs); i++ {
		rec := string(recs[i])
		switch {
		case strings.HasPrefix(rec, "# branch.oid "):
			if v := strings.TrimPrefix(rec, "# branch.oid "); v != "(initial)" {
				s.Head = v
			}
		case strings.HasPrefix(rec, "# branch.head "):
			if v := strings.TrimPrefix(rec, "# branch.head "); v != "(detached)" {
				s.Branch = v
			}
		case strings.HasPrefix(rec, "# branch.upstream "):
			s.Upstream = strings.TrimPrefix(rec, "# branch.upstream ")
		case strings.HasPrefix(rec, "# branch.ab "):
			f := strings.Fields(strings.TrimPrefix(rec, "# branch.ab "))
			if len(f) == 2 {
				s.Ahead, _ = strconv.Atoi(strings.TrimPrefix(f[0], "+"))
				s.Behind, _ = strconv.Atoi(strings.TrimPrefix(f[1], "-"))
				s.HasAB = true
			}
		case strings.HasPrefix(rec, "1 ") || strings.HasPrefix(rec, "2 "):
			// 1 XY sub mH mI mW hH hI path / 2 XY sub mH mI mW hH hI Xscore path \0 orig
			n := 9
			if rec[0] == '2' {
				n = 10
				i++ // the original path follows
			}
			f := strings.SplitN(rec, " ", n)
			if len(f) < n {
				continue
			}
			xy, path := f[1], f[n-1]
			if xy[0] != '.' {
				s.Staged = append(s.Staged, path)
			}
			if xy[1] != '.' {
				s.Unstaged = append(s.Unstaged, path)
			}
		case strings.HasPrefix(rec, "u "):
			f := strings.SplitN(rec, " ", 11)
			if len(f) == 11 {
				s.Conflicts = append(s.Conflicts, f[10])
			}
		case strings.HasPrefix(rec, "? "):
			s.Untracked = append(s.Untracked, strings.TrimPrefix(rec, "? "))
		}
	}
	return s
}

// Worktree is one entry of `git worktree list --porcelain`.
type Worktree struct {
	Path     string
	Head     string
	Branch   string // short name, "" when detached or bare
	Detached bool
	Bare     bool
}

// ParseWorktrees reads `git worktree list --porcelain` (blank-line separated).
func ParseWorktrees(out []byte) []Worktree {
	var wts []Worktree
	var cur *Worktree
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			wts = append(wts, Worktree{Path: strings.TrimPrefix(line, "worktree ")})
			cur = &wts[len(wts)-1]
		case cur == nil:
		case strings.HasPrefix(line, "HEAD "):
			cur.Head = strings.TrimPrefix(line, "HEAD ")
		case strings.HasPrefix(line, "branch "):
			cur.Branch = strings.TrimPrefix(strings.TrimPrefix(line, "branch "), "refs/heads/")
		case line == "detached":
			cur.Detached = true
		case line == "bare":
			cur.Bare = true
		}
	}
	return wts
}

// FileChange is one changed path between two points.
type FileChange struct {
	Path    string
	OldPath string // set for renames and copies
	Status  string // A M D R C T, or ?? for untracked
	Added   int
	Removed int
	Binary  bool
}

// ParseNameStatus reads `git diff --name-status -z -M`.
func ParseNameStatus(out []byte) []FileChange {
	f := bytes.Split(bytes.TrimSuffix(out, []byte{0}), []byte{0})
	var res []FileChange
	for i := 0; i < len(f); i++ {
		st := string(f[i])
		if st == "" {
			continue
		}
		c := FileChange{Status: st[:1]}
		if c.Status == "R" || c.Status == "C" {
			if i+2 >= len(f) {
				break
			}
			c.OldPath, c.Path = string(f[i+1]), string(f[i+2])
			i += 2
		} else {
			if i+1 >= len(f) {
				break
			}
			c.Path = string(f[i+1])
			i++
		}
		res = append(res, c)
	}
	return res
}

// ParseNumstat reads `git diff --numstat -z -M` into added/removed counts by
// new path. A rename record is "a\tb\t" followed by old and new paths.
func ParseNumstat(out []byte) map[string][3]int {
	res := map[string][3]int{} // added, removed, binary(1)
	f := bytes.Split(bytes.TrimSuffix(out, []byte{0}), []byte{0})
	for i := 0; i < len(f); i++ {
		rec := string(f[i])
		parts := strings.SplitN(rec, "\t", 3)
		if len(parts) < 3 {
			continue
		}
		path := parts[2]
		if path == "" { // rename: old and new follow
			if i+2 >= len(f) {
				break
			}
			path = string(f[i+2])
			i += 2
		}
		var v [3]int
		if parts[0] == "-" {
			v[2] = 1
		} else {
			v[0], _ = strconv.Atoi(parts[0])
			v[1], _ = strconv.Atoi(parts[1])
		}
		res[path] = v
	}
	return res
}

// Hunk is one `@@ -a,b +c,d @@` header: the old and new line ranges.
type Hunk struct {
	OldStart, OldLines int
	NewStart, NewLines int
}

// ParseHunks reads `git diff -U0` output into hunks by new path. Deleted
// files are keyed by their old path.
func ParseHunks(out []byte) map[string][]Hunk {
	res := map[string][]Hunk{}
	var cur, oldPath string
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			cur, oldPath = "", ""
		case strings.HasPrefix(line, "--- "):
			oldPath = strings.TrimPrefix(strings.TrimPrefix(line, "--- "), "a/")
		case strings.HasPrefix(line, "+++ "):
			p := strings.TrimPrefix(line, "+++ ")
			if p == "/dev/null" {
				cur = oldPath
			} else {
				cur = strings.TrimPrefix(p, "b/")
			}
		case strings.HasPrefix(line, "@@ ") && cur != "":
			if h, ok := parseHunkHeader(line); ok {
				res[cur] = append(res[cur], h)
			}
		}
	}
	return res
}

func parseHunkHeader(line string) (Hunk, bool) {
	// @@ -a[,b] +c[,d] @@
	f := strings.Fields(line)
	if len(f) < 3 || !strings.HasPrefix(f[1], "-") || !strings.HasPrefix(f[2], "+") {
		return Hunk{}, false
	}
	os, ol := rangePair(f[1][1:])
	ns, nl := rangePair(f[2][1:])
	return Hunk{os, ol, ns, nl}, true
}

func rangePair(s string) (int, int) {
	a, b, has := strings.Cut(s, ",")
	start, _ := strconv.Atoi(a)
	n := 1
	if has {
		n, _ = strconv.Atoi(b)
	}
	return start, n
}

// Commit is one log entry.
type Commit struct {
	SHA     string
	Short   string
	Date    string // YYYY-MM-DD
	Author  string
	Subject string
	Body    string
	Files   []FileChange // detail=full only
}

// Log separators: a record starts with \x1e, fields split on \x1f, and the
// format block ends with \x1d so name-status lines after it stay apart.
const logFormat = "%x1e%H%x1f%h%x1f%ad%x1f%an%x1f%s%x1f%b%x1d"

// ParseLog reads output produced with logFormat, optionally followed by
// --name-status lines per commit.
func ParseLog(out []byte) []Commit {
	var res []Commit
	for _, rec := range strings.Split(string(out), "\x1e") {
		if strings.TrimSpace(rec) == "" {
			continue
		}
		head, tail, _ := strings.Cut(rec, "\x1d")
		f := strings.SplitN(head, "\x1f", 6)
		if len(f) < 6 {
			continue
		}
		c := Commit{SHA: f[0], Short: f[1], Date: f[2], Author: f[3], Subject: f[4], Body: strings.TrimSpace(f[5])}
		for _, line := range strings.Split(tail, "\n") {
			p := strings.Split(strings.TrimSpace(line), "\t")
			if len(p) < 2 || p[0] == "" {
				continue
			}
			fc := FileChange{Status: p[0][:1], Path: p[len(p)-1]}
			if len(p) == 3 {
				fc.OldPath = p[1]
			}
			c.Files = append(c.Files, fc)
		}
		res = append(res, c)
	}
	return res
}

// GrepHit is one `git grep -z -n` line.
type GrepHit struct {
	Path string
	Line int
	Text string
}

// ParseGrep reads `git grep -z -n <pattern> <sha>` output: "sha:path\0line\0text".
func ParseGrep(out []byte, sha string) []GrepHit {
	var res []GrepHit
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.SplitN(line, "\x00", 3)
		if len(f) != 3 {
			continue
		}
		n, err := strconv.Atoi(f[1])
		if err != nil {
			continue
		}
		res = append(res, GrepHit{Path: strings.TrimPrefix(f[0], sha+":"), Line: n, Text: f[2]})
	}
	return res
}
