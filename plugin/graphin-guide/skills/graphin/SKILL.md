---
name: graphin
description: >-
  Explore a codebase with the graphin MCP server next to Read, Grep and Glob:
  graphin for structure and history — where a symbol lives, what calls it, what
  a change would break, which code touches a database table, what changed and
  when — and the primitives for exact text, file sets and whole files, so
  exploration finishes without a shell. Use when you need to locate a feature
  or symbol, trace callers and callees, do impact analysis, review a change, or
  map code to database tables. Triggers: "where is X implemented", "what calls
  this", "what would this change break", "what changed", "why is this like
  this", exploring an unfamiliar or large repo, tracing data flow, mapping code
  ↔ DB relationships.
---

# Graphin — code navigation next to Read, Grep and Glob

graphin answers **structure and history** questions: where a symbol is defined,
who calls it, what it depends on, which code touches a table, what changed
between two points and how a unit got its current shape. Every answer carries
`file` and `line`.

Read, Grep and Glob answer **text and file** questions exactly and completely:
every occurrence of a string, every file matching a pattern, the whole of a
file. Route each question by its shape and pass results between the two.

Do not explore with a shell. Use Grep instead of `rg`/`grep`, Glob instead of
`find`/`fd`/`ls`, Read instead of `cat`/`head`/`sed -n`, and graphin's git tools
instead of `git`/`gh`. Keep Bash for running builds, tests and the app. If this
session has no Grep or Glob tool, run `rg` or `fd` through Bash for those
text and file questions only; git questions still go to the git tools.

## Which tool for which question

| You need | Call |
|---|---|
| Where a named symbol is defined | `search_hybrid("<Name>")` — its `file`/`line` is the answer |
| Where a behaviour lives (a sentence) | `search_hybrid("<sentence>", target="code")` |
| Who calls it / what breaks if it changes | `explore_graph("<name or id>", direction="used_by")` |
| What it depends on | `explore_graph("<name or id>", direction="uses")` |
| Which code reads or writes a table | `search_hybrid("<table>", target="db")` → `explore_graph(<table id>, direction="used_by")` |
| The body of one unit, or of several | `read_code` (`symbols`/`node_ids`, up to 20) |
| The owner of an exact string | `search_keyword("<literal>")` — `file`/`line` and the owning node id |
| **Every** occurrence of a string, or a count | **Grep** |
| Importers of a module, URL strings, annotations, text in config files | **Grep** |
| Files by name or path pattern | **Glob** |
| A whole file you will edit, or a config file | **Read** |
| Branch, HEAD, uncommitted files, worktrees, the current PR | `git_status` |
| What changed — on this branch, in a commit, in a PR | `git_changes` |
| How a unit or file got this way, and which PR did it | `git_history` |
| A file, directory or text match as it is at another ref | `read_code(<path>, ref=…)`, `search_keyword(<pattern>, ref=…)` |

## Passing results between tools

- **Grep → graphin.** Pass a Grep hit as `path:line` to `explore_graph` or
  `read_code`: you get the unit enclosing that line, its callers or its body.
- **graphin → Read.** For lines around a unit or outside every unit, Read that
  stretch with `offset`/`limit`, or `read_code(<path>, lines="a-b")`.
- **Changes → graph.** `git_changes` lists the changed units with their ids;
  pass them to `explore_graph(direction="used_by")` to see what a change can
  break.
- **Prove absence with Grep.** Before you call a symbol unused or a change
  safe, Grep its name as a whole word. An empty `used_by` is not proof.
- **One retriever per question at a time.** Read one answer before you ask
  another tool the same thing.
- **Stop early.** A location question ends at the search result.

## The graph tools

| Tool | Returns | Parameters |
|---|---|---|
| `search_hybrid` | Ranked node ids with `file`/`line` | `query`: one identifier or one sentence, not a keyword list. `top_k` (5, max 20). `target`: `code` \| `docs` \| `db`. `detail`: `ids` \| `full` |
| `explore_graph` | Neighbours that the node uses and that use it, each with `confidence` and `file`/`line`; paginated | `symbol` or `node_id`. `direction`: `uses` \| `used_by` \| `both` (default). `min_confidence` (0.85). `cursor`. `detail` |
| `search_keyword` | Literal or regex matches, each line with its owning node id; at most 3 lines per file and 20 files | `pattern`. `regex`. `path` (substring). `top_k` (files). `context` (0–5 lines). `ref` |
| `read_code` | The source of one unit, several units, or some lines | `symbol`/`node_id` or `symbols`/`node_ids` (≤20). `lines` (`"a-b"`, ≤200). `detail`: `code` \| `full`. `ref` |

- `symbol` takes a name, `Type.method`, a file path or `path:line`. Never build
  an id yourself: pass a returned id or the name.
- `AMBIGUOUS_REF` lists the units sharing a name: choose by file or pass
  `Type.method`.
- `target="code"` for a sentence about implementation; `target="docs"` for
  prose; `target="db"` for tables. A symbol query needs no `target`.
- If the top code hits are all tests, `explore_graph` one of them and read its
  `uses`.
- `detail="full"` adds what you would otherwise fetch next — signatures,
  snippets, the top result's body and callers, the line of each call — at
  about three times the bytes. Use it when you will follow up at once.
- Edges at `0.80` are same-name guesses with no import or scope behind them,
  and often wrong. `min_confidence=0.75` shows them: use it only when the
  default shows too few callers, and read the call line of each `0.80` edge
  before you rely on it. For completeness, Grep the name instead. Raise
  toward `0.95` on a node with too many edges.

## The git tools

| Tool | Returns | Parameters |
|---|---|---|
| `git_status` | Branch, HEAD, upstream ahead/behind, default branch and merge-base, staged/unstaged/untracked files, worktrees, files where the index may differ from a worktree, the current branch's PR and its checks | `worktree` (path; default the workspace). `all_worktrees` (list every worktree, not only the indexed one) |
| `git_changes` | Changed files with status and line counts, and the changed units with ids (for files whose copy at the head matches the working tree); hunks with `detail="patch"` | `base` (default: merge-base with the default branch). `head` (default: working tree, uncommitted and untracked included). `commit`, or `pr`, instead of a base/head pair. `path`. `detail`: `files` \| `patch` |
| `git_history` | Commits with date, author, subject and PR, newest first | `symbol` (the history of that unit's lines) or `path`. `range` (`a..b`). `since`. `text` (commits that added or removed it). `limit` (10, max 50). `detail`: `ids` \| `full` (message, files, PR body) |

- Review a change with `git_changes` first (files and units), then
  `detail="patch"` with `path` for the files you need to read.
- `ref` on `read_code` and `search_keyword` reads another branch, commit or
  tag. With a `ref`, `read_code` takes a path, `path:line` or `path:a-b`, not a
  name, and a directory path lists its files; `search_keyword` takes no
  `context`, and marks files that differ from the working tree.
- `git_status` says `<pr none="true">` when the branch has no pull request.
- A response part marked `<degraded what="…">` could not be fetched (for
  example, PR details without GitHub access). Report it as unverified; do not
  work around it with a shell.

## Reading responses

- `candidates="N"` with no `exact` match: the ranking guessed — narrow the
  query.
- `match_type`: `exact` > `both` > a single engine.
- `<hint>`: follow it; it names the tool that can answer.
- `<cost bytes="N"/>`: add these up if you work to a budget.
- `both` fills its 20-edge page with `uses` first. For callers, ask
  `direction="used_by"`; a short list with `has_more` is not "few callers".
- `<omitted reason="budget">`: request those ids again. `<folded what="…">`:
  that part was shortened; ask for it directly if you need it.
- A long markdown section has a `hit_line`: read around it with `lines`.

## The index

- An indexed workspace is ready when the server starts. `state="indexing"` is
  normal: keyword matching works at once and meaning-based matching sharpens
  shortly after.
- `state="not_bootstrapped"`: this tree was never indexed. Ask the user before
  calling `bootstrap_workspace` (it scans the tree and may download a model);
  if you do not have that tool, tell your caller. Grep, Glob, Read and
  `search_keyword` work meanwhile.
- `diagnose_index`: when a symbol you know exists is not found, or an edge you
  know exists is missing. Not per question.
- `index_scope`: when the node count looks wrong. Ask the user before excluding
  anything.

## Limits

- Graph edges exist for Java, Kotlin, Python, JavaScript, TypeScript (JSX/TSX),
  Go and Markdown. Other files are text nodes without edges.
- Edges are missing for dynamic dispatch, reflection, string-built calls,
  functions passed as values (callbacks, handler registration, wrapper
  arguments), calls inside anonymous callbacks such as test blocks
  (`describe`/`it`), calls at module top level, and imports that could not be
  resolved. Type and value references are only partly edges. Grep for those.
- Each markdown heading is a section node (`path/to/doc.md#slug`).
- The index follows the workspace's working tree. For another worktree,
  `git_status(worktree=…)` lists the files whose answers may differ: read and
  Grep those directly.
- Database nodes come from a committed schema snapshot, not a live database.
  graphin knows structure and history, not runtime values.
- Everything under the workspace root with a known extension is indexed,
  minus `.gitignore`, `.graphin/ignore` and build directories.

## Don't

- Don't explore with a shell while Grep, Glob and Read are available.
- Don't use `read_code` to read whole code files; use Read.
- Don't lower `min_confidence` by default.
- Don't call `bootstrap_workspace` to speed things up.
- Don't conclude "nothing exists" from graphin alone; Grep first.

## Recipes

- **Every place a string occurs** → Grep. **Who owns it** →
  `search_keyword("…")`.
- **What breaks if I change X** → `explore_graph(X, direction="used_by")` →
  `read_code` the callers that matter → Grep `X` for callers the graph cannot
  see.
- **What does this line belong to and who reaches it** →
  `explore_graph("path/to/file.go:120", direction="used_by")`.
- **Review this branch** → `git_changes()` → `explore_graph` the changed units
  with `direction="used_by"` → `git_changes(path=…, detail="patch")` for the
  files to read.
- **Why is this unit like this** → `git_history(symbol=…, detail="full")`.
- **How does it look on main** → `read_code("<path>", ref="main")`.
- **Which code touches table `orders`** → `search_hybrid("orders",
  target="db")` → `explore_graph(<table id>, direction="used_by")`.
