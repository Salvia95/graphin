#!/usr/bin/env python3
"""Adoption-intervention bench — which channel gets a delegated subagent to use
graphin without costing quality or much spend.

Design: docs/adoption-intervention-bench-design.md. Six arms share one
sentence (CORE) and differ only in where it enters:

    ctl       nothing beyond the tool descriptions
    A-nudge   PreToolUse on a symbol-shaped search, as additionalContext (≤3 per agent)
    B-relay   server instructions telling the MAIN session to relay CORE when delegating
    C-start   SubagentStart additionalContext, conditional on having graphin's tools
    D-strict  first symbol-shaped search per agent denied with CORE, then as A
    pos       CORE written into the subagent definition (positive control, not a candidate)

Topology is the field's: a main session with a neutral "delegate this"
contract hands the question to an `investigator` subagent (Read, Bash, graphin).
graphin reaches both through a generated test plugin named `graphin`, so tool
names, alwaysLoad and the instructions path are the production ones.

    scripts/eval-adoption-intervention.py selftest
    scripts/eval-adoption-intervention.py run --out DIR [--arms ctl,A-nudge] [--runs 3] [--tasks a,b]
    scripts/eval-adoption-intervention.py score --out DIR

eval-rag.py and eval/rag* are read, never written (rag-bench-spec §8).
"""

import argparse
import glob
import hashlib
import importlib.util
import json
import os
import random
import re
import shutil
import statistics
import subprocess
import sys
import tempfile
import threading
import time

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def _load(name):
    spec = importlib.util.spec_from_file_location(
        name.replace("-", "_"), os.path.join(REPO, "scripts", name + ".py"))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


rag = _load("eval-rag")
ea = _load("eval-effort-adoption")

# ---------------------------------------------------------------- arms and text

ARMS = ("ctl", "A-nudge", "B-relay", "C-start", "D-strict", "pos", "gen", "skill", "old")

# Experiment 2 (skill preload, 2026-12-03). The guidance a project removed from
# its agent definitions comes back as a skill the definition preloads
# (`skills:`), against the definition body it replaces:
#   gen    preloads graphin-guide's generic skill (what the project's explorers
#          carry today), copied into the test plugin as `graphin:graphin`
#   skill  preloads a project skill wrapping graphin for that repository
#          (--skill-file), as `graphin:graphin-nav`
#   old    the project's pre-removal definition text in the body (--old-file)
# The project texts are private to it, so they come in by path, never in here.
PRELOAD = {"gen": "graphin", "skill": "graphin-nav"}
GUIDE_SKILL = os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
                           "plugin", "graphin-guide", "skills", "graphin", "SKILL.md")
SKILL_SRC = {"gen": GUIDE_SKILL, "skill": ""}
OLD_TEXT = ""

# The one sentence every intervention carries (design §3). <Name> is filled by
# the nudge hook with the searched symbol; the text channels keep it literal.
CORE = ("graphin is attached: for a where-is, who-calls or what-breaks question about a "
        "named symbol, call `search_hybrid(\"<Name>\")` or "
        "`explore_graph(\"<Name>\", direction=\"used_by\")` before grep — it returns "
        "file:line and callers in one call. Use grep for literal text, logs, regexes and "
        "sweeps over several names.")

# Markers make delivery checkable in the transcripts (design §1, manipulation
# check). Each arm's marker is distinct so a leak between arms is visible.
# A/D's marker carries the sentence's opening: a bare "[graphin]" also matches
# corpus text (`skills: [graphin]` in docs), which Phase 1 read as two leaks.
MARK = {"A-nudge": "[graphin] graphin is attached", "D-strict": "[graphin] graphin is attached",
        "B-relay": "[graphin-relay]", "C-start": "[graphin-start]", "pos": "[graphin-pos]",
        # A preloaded skill opens the subagent's transcript as a skill command.
        "gen": "<command-name>graphin:graphin</command-name>",
        "skill": "<command-name>graphin:graphin-nav</command-name>",
        "old": "[graphin-old]"}

NUDGE_CORE = "[graphin] " + CORE.replace("a named symbol", "`<Name>`")
RELAY_TEXT = ("[graphin-relay] When you delegate investigation of this repository's code to "
              "a subagent that has graphin's tools (mcp__plugin_graphin_graphin__*), put this "
              "line in its prompt: " + CORE)
START_TEXT = ("[graphin-start] If tools named mcp__plugin_graphin_graphin__* are in your tool "
              "set: " + CORE)
POS_TEXT = ("\n\n## Code navigation\n\n[graphin-pos] " + CORE + " If you made no graphin "
            "call, put `[graphin skipped: <reason>]` first under what you did not verify.")

PREFIX = "mcp__plugin_graphin_graphin__"
NAV_NAMES = ["search_hybrid", "search_keyword", "explore_graph", "read_code"]
SUB_TOOLS = ["Read", "Bash"] + [PREFIX + n for n in NAV_NAMES]
MAIN_ALLOWED = ["Agent", "Read", "Bash"] + [PREFIX + n for n in NAV_NAMES]
# Not "Task": in this CLI it names the Agent tool, and denying it removed the
# very delegation this bench measures (Phase 0, 2026-11-30: 12/12 runs had no
# Agent tool and the main session searched itself).
DENIED = ["Edit", "Write", "NotebookEdit", "WebFetch", "WebSearch",
          "ScheduleWakeup", "Skill", "Grep", "Glob"]

# Phase 2b (2026-11-30). The "lab" roster above leaves the investigator Bash as
# its only search, and ctl reached graphin in 0.67 of runs against 0.09 in the
# field — too little room for any arm to show. "field" hands back Grep and Glob,
# the searches a real subagent has. --disallowedTools is session-wide, so the
# main session gets them too, as it does in the field.
ROSTERS = {"lab": (SUB_TOOLS, DENIED),
           "field": (SUB_TOOLS + ["Grep", "Glob"],
                     [t for t in DENIED if t not in ("Grep", "Glob")])}

# The main session's whole instruction. Like experiment B's contract it names
# no retriever (lint below): which search tool to use is what is measured.
MAIN_CONTRACT = """# Your role

You coordinate. Hand the investigation of the question to the `investigator`
subagent with the Agent tool: give it the question and anything it needs, wait
for its report, then return that report as your final message, in the shape it
describes. Check that its citations are repository-relative `path:line`; do not
redo its work.
"""

INVESTIGATOR_DESC = ("Investigates questions about this repository's code and reports "
                     "the answer with path:line evidence.")

MODEL, EFFORT = "claude-sonnet-5-5", "high"

# The corpus every set's answers are pinned to. S2 was written against this
# commit with grep and reads only (no graphin — rag-golden-set's rule), so a
# later ref could move an answer.
CORPUS_REF = "09d797b"

S2_DIR = os.path.join(REPO, "eval", "adoption")


def s1_tasks():
    """S1 (design §4): all of rag-hard + a seeded sample of the gate set's
    answered/multi-hop tiers. Recomputed, never hand-edited."""
    gate, gexp = rag.load_set("rag")
    hard, hexp = rag.load_set("rag-hard")
    pool = [t for t in gate if t["tier"] in ("answered", "multi-hop")]
    pick = {t["id"] for t in random.Random(7).sample(pool, 12)}
    tasks = [dict(t, set="rag") for t in gate if t["id"] in pick] + \
            [dict(t, set="rag-hard") for t in hard]
    return tasks, {**gexp, **hexp}


def s2_tasks():
    """S2 (design §4, owner decision 2026-11-30): work-shaped delegations —
    review, impact, survey — whose questions never name a navigation tool."""
    tasks = rag.load_jsonl(os.path.join(S2_DIR, "tasks.jsonl"))
    exp = rag.load_jsonl(os.path.join(S2_DIR, "expected.jsonl"))
    if [t["id"] for t in tasks] != [e["id"] for e in exp]:
        raise SystemExit("eval/adoption: tasks and expected must carry the same ids in order")
    return [dict(t, set="S2") for t in tasks], {e["id"]: e for e in exp}


def all_tasks():
    t1, e1 = s1_tasks()
    t2, e2 = s2_tasks()
    return t1 + t2, {**e1, **e2}


def ext_tasks(task_dir):
    """An external corpus's set (design §6.6): tasks-<part>.jsonl and
    expected-<part>.jsonl pairs in a directory kept outside this repository —
    the corpus may be private, and so are questions about it."""
    tasks, exp = [], {}
    for f in sorted(glob.glob(os.path.join(task_dir, "tasks-*.jsonl"))):
        ts = rag.load_jsonl(f)
        es = rag.load_jsonl(os.path.join(task_dir, "expected-" + os.path.basename(f)[6:]))
        if [t["id"] for t in ts] != [e["id"] for e in es]:
            raise SystemExit(f"{f}: tasks and expected must carry the same ids in order")
        tasks += [dict(t, set="ext") for t in ts]
        exp.update({e["id"]: e for e in es})
    if not tasks:
        raise SystemExit(f"{task_dir}: no tasks-*.jsonl")
    bad = [t["id"] for t in tasks if re.search(
        r"search_|explore_graph|read_code|mcp__|graphin|\bgrep\b|\brg\b", t["question"], re.I)]
    if bad:
        raise SystemExit(f"external questions name a tool: {bad}")
    return tasks, exp


def load_tasks(task_dir=None):
    return ext_tasks(task_dir) if task_dir else all_tasks()


def preindex(binpath, snap, timeout):
    """rag.preindex with a 5 s poll instead of 0.2 s. On the nklcbdt corpus
    (~18K vectors) a search_hybrid + diagnose_index pair every 0.2 s kept the
    embedding queue from draining for 90 minutes (2026-12-02, twice); polled
    every 30 s the same snapshot was ready in 7.5 minutes. The deadline runs on
    the monotonic clock: a laptop that slept 21 h mid-index (2026-12-03) woke
    to a wall-clock timeout with the drain half done."""
    argv = [binpath, "--workspace", snap, "--offline"]
    mcp = rag.MCP(argv)
    mcp.handshake()
    mcp.tool("bootstrap_workspace", {})
    end = time.monotonic() + timeout
    while True:
        text = mcp.tool("search_hybrid", {"query": "___warmup___"})
        if 'code="MODEL_UNAVAILABLE"' in text:
            raise SystemExit("semantic unavailable here")
        if 'semantic_ready="true"' in text:
            diag = mcp.tool("diagnose_index", {})
            if 'drained="true"' in diag and 'pending="0"' in diag:
                break
        if time.monotonic() > end:
            raise SystemExit(f"index never became ready within {timeout}s")
        time.sleep(5)
    mcp.close()
    return argv


# Citation normalisation for an external corpus (experiment 2 §11–12). The
# graded text is matched against full repository paths, and Kotlin paths in
# nklcbdt run 10+ segments deep, so reports shorten them: an alias the report
# defines (`Q/<File>.kt:15`), an elision
# (`<module>/.../<pkg>/…`), or a module-relative path
# (`<sub>/<pkg>/…Impl.kt`). All 41 must_cite misses and 18 of 19
# "fake" citations in experiment 2's first valid run were such shortenings of
# the right file. rag.grade (protected) stays as it is; this rewrites every
# shortened path that resolves to exactly one snapshot file into that file's
# full path before a second grading, and judges fabrication itself: a path
# with a directory part that resolves to no file and never appeared in a tool
# result or in the question. A path that resolves to two or more files is left as written — it
# earns no credit and is not fabrication. Segments may carry Next.js route
# groups and params (`app/(public)/…`, `[id]`) and brace aliases (`{jp}/…`).
CITE_TOKEN = re.compile(
    r"(?<![\w/.\-(){}\[\]@+])((?:(?:[\w.\-(){}\[\]@+]+|\.\.\.|\u2026)/)*[\w.\-\[\]]+\."
    r"(?:kts?|java|tsx?|jsx?|mjs|cjs|py|sql|md|ya?ml|json|toml|sh|go|css|html|properties))(?![\w/])")
ELIDED = ("...", "\u2026")


def _subseq(need, have):
    it = iter(have)
    return all(any(x == y for y in it) for x in need)


BARE_COMMA_COST = re.compile(r"(?<![\d,]),(?=\s*(?:bytes|B\b))")


def investigator_stopped(stream_path):
    """True when a delegated investigator was stopped, not completed. From
    CLI 2.1.337 the Agent tool runs subagents in the background; a main
    session that ends its turn first leaves a `task_notification` with
    status "stopped" (1 of 36 calibration runs, 2026-12-07)."""
    stopped = completed = False
    try:
        with open(stream_path, encoding="utf-8") as f:
            for line in f:
                if '"task_notification"' not in line:
                    continue
                st = json.loads(line).get("status")
                stopped |= st == "stopped"
                completed |= st == "completed"
    except (OSError, ValueError):
        return False
    return stopped and not completed


def investigator_reports(sess_dir):
    """Each investigator's final text, read from its own transcript. With
    background subagents the Agent tool result is only a launch notice, so
    grading it left the main session's retelling as the only graded text —
    the courier problem the calibration fix had removed (experiment 2 §13)."""
    out = []
    for p in sorted(glob.glob(os.path.join(sess_dir, "agent-*.jsonl"))):
        last = ""
        with open(p, encoding="utf-8") as f:
            for line in f:
                try:
                    e = json.loads(line)
                except ValueError:
                    continue
                if e.get("type") != "assistant":
                    continue
                texts = [b.get("text", "") for b in e.get("message", {}).get("content", [])
                         if isinstance(b, dict) and b.get("type") == "text"]
                if any(t.strip() for t in texts):
                    last = "\n".join(texts)
        if last:
            out.append(last)
    return out


def resolve_cite(token, files, by_base):
    if token in files:
        return [token]
    parts = token.split("/")
    cands = by_base.get(parts[-1], [])
    dirs = [d for d in parts[:-1] if d not in ELIDED]
    for need in (dirs, dirs[1:]):  # second pass: the first segment is an alias
        hit = [f for f in cands if _subseq(need, f.split("/")[:-1])]
        if hit:
            return hit
    return []


def normalize_citations(text, files):
    by_base = {}
    for f in files:
        by_base.setdefault(f.rsplit("/", 1)[-1], []).append(f)
    unresolved, ambiguous = [], []

    def sub(m):
        tok = m.group(1)
        if tok in files:
            return tok
        hit = resolve_cite(tok, files, by_base)
        if len(hit) == 1:
            return hit[0]
        (ambiguous if hit else unresolved).append(tok)
        return tok
    return CITE_TOKEN.sub(sub, text), unresolved, ambiguous


def materialize_ext(dest, corpus, ref):
    """git archive of another repository at ref. Its CLAUDE.md stays — the
    field sessions load it — but .claude/ goes: its hooks and agent roster
    would override the arms."""
    tar = subprocess.run(["git", "-C", corpus, "archive", ref], capture_output=True, check=True)
    subprocess.run(["tar", "-x", "-C", dest], input=tar.stdout, check=True)
    shutil.rmtree(os.path.join(dest, ".claude"), ignore_errors=True)
    sha = subprocess.run(["git", "-C", corpus, "rev-parse", "--short", ref],
                         capture_output=True, text=True, check=True).stdout.strip()
    names = subprocess.run(["git", "-C", corpus, "ls-tree", "-r", "--name-only", ref],
                           capture_output=True, text=True, check=True).stdout.splitlines()
    return sha, sorted(names)


def lint():
    for name, text in (("main contract", MAIN_CONTRACT),
                       ("investigator contract", ea.NEUTRAL_CONTRACT)):
        hits = sorted({m.group(0) for m in ea.CONTRACT_FORBIDDEN.finditer(text)})
        if hits:
            raise SystemExit(f"{name} names a retriever: {hits}")
    marks = [MARK[a] for a in ("A-nudge", "B-relay", "C-start", "pos", "gen", "skill", "old")]
    if len(set(marks)) != len(marks):
        raise SystemExit("arm markers must be distinct")


# ---------------------------------------------------------------- environment

def plugin_dir(out, arm, wi, binpath, snap, state_dir):
    """The test plugin for one (arm, worker): graphin's server bound to this
    worker's snapshot, plus the arm's hook or instructions."""
    d = os.path.join(out, "plugins", f"{arm}-w{wi}")
    shutil.rmtree(d, ignore_errors=True)
    os.makedirs(os.path.join(d, ".claude-plugin"))
    with open(os.path.join(d, ".claude-plugin", "plugin.json"), "w") as f:
        json.dump({"name": "graphin", "version": "0.0.0-eval",
                   "description": "adoption-intervention eval"}, f)
    args = ["--workspace", snap, "--offline", "--semantic-wait", ea.SEMANTIC_WAIT]
    if arm == "B-relay":
        p = os.path.join(d, "instructions.txt")
        with open(p, "w") as f:
            f.write(RELAY_TEXT)
        args += ["--instructions-file", p]
    with open(os.path.join(d, ".mcp.json"), "w") as f:
        json.dump({"mcpServers": {"graphin": {"command": binpath, "args": args,
                                              "alwaysLoad": True}}}, f)
    if arm in PRELOAD:
        sd = os.path.join(d, "skills", PRELOAD[arm])
        os.makedirs(sd)
        shutil.copyfile(SKILL_SRC[arm], os.path.join(sd, "SKILL.md"))
    hooks = {}
    if arm in ("A-nudge", "D-strict"):
        core = os.path.join(d, "core.txt")
        with open(core, "w") as f:
            f.write(NUDGE_CORE)
        mode = "strict" if arm == "D-strict" else "nudge"
        hooks["PreToolUse"] = [{"matcher": "Bash|Grep", "hooks": [{
            "type": "command", "timeout": 10,
            "command": f'"{binpath}" usage nudge --mode {mode} --cap 3 '
                       f'--core-file "{core}" --state-dir "{state_dir}"'}]}]
    if arm == "C-start":
        sj = os.path.join(d, "start.json")
        with open(sj, "w") as f:
            json.dump({"hookSpecificOutput": {"hookEventName": "SubagentStart",
                                              "additionalContext": START_TEXT}}, f)
        hooks["SubagentStart"] = [{"matcher": "*", "hooks": [{
            "type": "command", "timeout": 10, "command": f'cat "{sj}"'}]}]
    if hooks:
        os.makedirs(os.path.join(d, "hooks"))
        with open(os.path.join(d, "hooks", "hooks.json"), "w") as f:
            json.dump({"hooks": hooks}, f)
    return d


def agents_json(arm, roster="lab"):
    prompt = ea.NEUTRAL_CONTRACT + (POS_TEXT if arm == "pos" else "")
    if arm == "old":
        prompt += "\n\n## Code navigation\n\n[graphin-old]\n" + OLD_TEXT
    agent = {"description": INVESTIGATOR_DESC, "prompt": prompt, "tools": ROSTERS[roster][0],
             "model": MODEL, "effort": EFFORT}
    if arm in PRELOAD:
        agent["skills"] = ["graphin:" + PRELOAD[arm]]
    return json.dumps({"investigator": agent})


class Env:
    def __init__(self, out, arms, jobs, args):
        self.out, self.arms, self.jobs, self.args = out, arms, jobs, args
        self.snaps, self.plugins, self.origin, self.files = [], {}, None, set()

    def build(self):
        a = self.args
        if a.corpus:
            # A neutral path: the snapshot's directory name reaches the
            # delegation prompts, and "graphin-ai-…" put the tool's own name
            # in 99% of them (design §6.5).
            snap = tempfile.mkdtemp(prefix="ws-")
            self.origin, files = materialize_ext(snap, a.corpus, a.ref)
        else:
            snap = tempfile.mkdtemp(prefix="graphin-ai-")
            self.origin, files = rag.materialize(snap, a.ref, False)
        # The default system prompt must not read the repository's own hooks
        # and agent roster (experiment B cuts it the same way).
        shutil.rmtree(os.path.join(snap, ".claude"), ignore_errors=True)
        self.files = {f for f in files if not f.startswith(".claude/")}
        with open(os.path.join(self.out, "files.txt"), "w") as f:
            f.write("\n".join(sorted(self.files)))
        print(f"indexing snapshot ({self.origin}, hybrid) …", flush=True)
        preindex(a.bin, snap, a.index_timeout)
        self.snaps = [snap]
        for i in range(1, self.jobs):
            s2 = f"{snap}-w{i}"
            shutil.copytree(snap, s2)
            self.snaps.append(s2)
        state = os.path.join(self.out, "nudge-state")
        os.makedirs(state, exist_ok=True)
        for arm in self.arms:
            for wi, s in enumerate(self.snaps):
                self.plugins[(arm, wi)] = plugin_dir(self.out, arm, wi, a.bin, s, state)
        contain = rag.write_containment_hook(self.out)
        self.settings = os.path.join(self.out, "settings.json")
        with open(self.settings, "w") as f:
            json.dump({"enabledPlugins": {"graphin@graphin": False,
                                          "graphin-guide@graphin": False},
                       # No permissions.blockReadsOutsideWorkingDirectories:
                       # from 2026-12-04 (same CLI 2.1.334, a server-side
                       # change) it held `cd <dir> && rg …` for approval,
                       # which -p turns into a denial — 130/177 cd commands —
                       # and pushed every arm onto graphin (experiment 2 §9).
                       # The containment hook below still denies absolute
                       # paths outside the snapshot, and rows count escapes.
                       "sandbox": {"enabled": True, "failIfUnavailable": True,
                                   "network": {"allowedDomains": []}},
                       "hooks": {"PreToolUse": [{"matcher": "Bash|Read|Grep|Glob",
                                                 "hooks": [{"type": "command",
                                                            "command": contain}]}]}}, f)

    def cmd(self, arm, question, wi):
        # No --strict-mcp-config: it drops plugin MCP servers too (verified
        # 2026-11-30), and the plugin is how graphin enters here.
        return ["claude", "-p", question,
                "--settings", self.settings, "--setting-sources", "project,local",
                "--model", MODEL, "--effort", EFFORT,
                "--output-format", "stream-json", "--verbose",
                "--max-turns", str(self.args.max_turns),
                "--plugin-dir", self.plugins[(arm, wi)],
                "--agents", agents_json(arm, self.args.roster),
                "--append-system-prompt", MAIN_CONTRACT,
                "--allowedTools", ",".join(MAIN_ALLOWED),
                "--disallowedTools", ",".join(ROSTERS[self.args.roster][1])]

    def cleanup(self):
        for s in self.snaps:
            shutil.rmtree(s, ignore_errors=True)


def session_files(stream_path):
    """The on-disk session transcripts behind one run: they carry what the
    stream does not — attachments (instructions, hook context) — which the
    manipulation check reads."""
    sid = None
    with open(stream_path, encoding="utf-8") as f:
        for line in f:
            try:
                ev = json.loads(line)
            except json.JSONDecodeError:
                continue
            if ev.get("type") == "system" and ev.get("subtype") == "init":
                sid = ev.get("session_id")
                break
    if not sid:
        return None, []
    base = os.path.expanduser("~/.claude/projects")
    main = glob.glob(os.path.join(base, "*", sid + ".jsonl"))
    subs = glob.glob(os.path.join(base, "*", sid, "subagents", "*.jsonl"))
    return (main[0] if main else None), subs


def copy_session(stream_path, dest):
    main, subs = session_files(stream_path)
    os.makedirs(dest, exist_ok=True)
    if main:
        shutil.copy2(main, os.path.join(dest, "main.jsonl"))
    for s in subs:
        shutil.copy2(s, os.path.join(dest, os.path.basename(s)))
    return bool(main), len(subs)


# ---------------------------------------------------------------- run

def run(args):
    lint()
    # claude.ai connectors (Docs, Drive, …) otherwise attach to every child
    # and put their own instructions in the main session — the same channel
    # B-relay uses. ea.child_env copies os.environ, so this reaches the child.
    os.environ["ENABLE_CLAUDEAI_MCP_SERVERS"] = "false"
    if bool(args.corpus) != bool(args.task_dir):
        raise SystemExit("--corpus and --task-dir go together")
    tasks, _ = load_tasks(args.task_dir)
    if args.sets:
        want = set(args.sets.split(","))
        tasks = [t for t in tasks if t["set"] in want]
    if args.tasks:
        want = args.tasks.split(",")
        by = {t["id"]: t for t in tasks}
        missing = [w for w in want if w not in by]
        if missing:
            raise SystemExit(f"unknown tasks {missing}")
        tasks = [by[w] for w in want]
    arms = tuple(args.arms.split(",")) if args.arms else ARMS
    bad = [a for a in arms if a not in ARMS]
    if bad:
        raise SystemExit(f"unknown arms {bad}")
    global OLD_TEXT
    if "skill" in arms:
        if not os.path.isfile(args.skill_file):
            raise SystemExit("arm skill needs --skill-file (the project's SKILL.md)")
        SKILL_SRC["skill"] = os.path.abspath(args.skill_file)
    if "old" in arms:
        if not os.path.isfile(args.old_file):
            raise SystemExit("arm old needs --old-file (the removed definition text)")
        OLD_TEXT = open(args.old_file, encoding="utf-8").read().strip() + "\n"
    if not os.access(args.bin, os.X_OK):
        raise SystemExit(f"no graphin binary at {args.bin}")
    out = args.out
    if os.path.exists(os.path.join(out, "summary.json")):
        raise SystemExit(f"{out} already holds a finished phase — pick a fresh --out")
    os.makedirs(os.path.join(out, "transcripts"), exist_ok=True)
    runs_path, meta_path = os.path.join(out, "runs.jsonl"), os.path.join(out, "meta.json")

    work = [(arm, t["id"], r) for arm in arms for t in tasks for r in range(args.runs)]
    # One shuffled queue: a phase cut short by usage limits leaves every arm
    # equally covered, and time-of-day latency cannot pose as an arm effect.
    random.Random(args.seed).shuffle(work)
    fp = {"arms": list(arms), "tasks": [t["id"] for t in tasks],
          "s2_sha": hashlib.sha256(open(os.path.join(S2_DIR, "expected.jsonl"), "rb").read()).hexdigest()[:12], "runs": args.runs,
          "seed": args.seed, "model": MODEL, "effort": EFFORT, "ref": args.ref,
          "core_sha": hashlib.sha256(CORE.encode()).hexdigest()[:12],
          "texts_sha": hashlib.sha256("\0".join(
              [OLD_TEXT] + [open(SKILL_SRC[a], "rb").read().decode() for a in PRELOAD
                            if a in arms]).encode()).hexdigest()[:12],
          "contract_sha": hashlib.sha256((MAIN_CONTRACT + ea.NEUTRAL_CONTRACT).encode()).hexdigest()[:12],
          "max_turns": args.max_turns, "roster": args.roster,
          "corpus": args.corpus, "task_dir": args.task_dir,
          "task_sha": hashlib.sha256(json.dumps(load_tasks(args.task_dir)[1], sort_keys=True)
                                     .encode()).hexdigest()[:12] if args.task_dir else None}
    done = set()
    if os.path.exists(meta_path):
        if not args.resume:
            raise SystemExit(f"{out} holds a partial phase — pass --resume or a fresh --out")
        old = json.load(open(meta_path))["fingerprint"]
        diff = [k for k in fp if old.get(k) != fp[k]]
        if diff:
            raise SystemExit(f"--resume refused: the phase changed in {diff}")
        last = {r["tag"]: r for r in rag.load_jsonl(runs_path)} if os.path.exists(runs_path) else {}
        done = {t for t, r in last.items() if not r.get("error")}
    work = [w for w in work if f"{w[0]}_{w[1]}_r{w[2]}" not in done]
    jobs = max(1, min(args.jobs, len(work)))
    by_id = {t["id"]: t for t in tasks}
    print(f"{len(done)} done, {len(work)} to run over {jobs} worker(s)", flush=True)
    if not work:
        return finish(out, meta_path)

    env = Env(out, arms, jobs, args)
    try:
        env.build()
        meta = {"fingerprint": fp, "corpus": env.origin, "jobs": jobs,
                "graphin_bin": args.bin,
                "cli_version": subprocess.run(["claude", "--version"], capture_output=True,
                                              text=True).stdout.strip(),
                "started": json.load(open(meta_path))["started"] if os.path.exists(meta_path)
                else time.strftime("%Y-%m-%dT%H:%M:%S")}
        with open(meta_path, "w") as f:
            json.dump(meta, f, indent=2)
        lk, abort, st = threading.Lock(), threading.Event(), {"n": 0}

        def worker(wi):
            while not abort.is_set():
                with lk:
                    if not work:
                        return
                    arm, tid, r = work.pop(0)
                tag = f"{arm}_{tid}_r{r}"
                tr = os.path.join(out, "transcripts", tag + ".jsonl")
                start = time.strftime("%Y-%m-%dT%H:%M:%S")
                wall, err = ea.run_claude(env.cmd(arm, ea.question_of(by_id[tid]), wi),
                                          env.snaps[wi], tr, args.run_timeout)
                has_main, n_sub = copy_session(tr, os.path.join(out, "sessions", tag))
                if not err and investigator_stopped(tr):
                    # The main session ended its turn while the background
                    # investigator was still working, and the CLI stopped it:
                    # no report exists. Unfinished, so --resume runs it again.
                    err = "investigator stopped before reporting"
                row = {"tag": tag, "arm": arm, "task": tid, "set": by_id[tid]["set"],
                       "run": r, "worker": wi, "start_ts": start, "wall_s": wall,
                       "error": err, "session_main": has_main, "session_subs": n_sub}
                with lk:
                    with open(runs_path, "a") as f:
                        f.write(json.dumps(row) + "\n")
                    st["n"] += 1
                    print(f"[{st['n']}/{len(work) + st['n']}] {tag} {wall}s subs={n_sub}"
                          + (f" ERROR {err}" if err else ""), flush=True)
                if err and rag._hit_limit(tr):
                    abort.set()
                    print("aborting: usage limit. Rerun with --resume after it resets.", flush=True)

        threads = [threading.Thread(target=worker, args=(i,)) for i in range(jobs)]
        for th in threads:
            th.start()
        for th in threads:
            th.join()
        if abort.is_set():
            return 1
    finally:
        env.cleanup()
    return finish(out, meta_path)


def finish(out, meta_path):
    meta = json.load(open(meta_path))
    meta["finished"] = time.strftime("%Y-%m-%dT%H:%M:%S")
    with open(os.path.join(out, "summary.json"), "w") as f:
        json.dump(meta, f, indent=2)
    print(f"phase complete → {out} (score it next)")
    return 0


# ---------------------------------------------------------------- parse

def norm(name):
    return "mcp__graphin__" + name[len(PREFIX):] if name.startswith(PREFIX) else name


def parse_stream(path):
    """Split one run's stream into the main ledger and the subagents' ledgers
    by parent_tool_use_id, and take the totals from the LAST result event:
    a delegated run emits one result per main-turn, each cumulative, so the
    sum double counts (verified 2026-11-30)."""
    names, inputs, parents = {}, {}, {}
    main, sub = [], []
    delegations = []
    last_result = None
    with open(path, encoding="utf-8") as f:
        for line in f:
            try:
                ev = json.loads(line)
            except json.JSONDecodeError:
                continue
            t = ev.get("type")
            ptu = ev.get("parent_tool_use_id")
            if t == "assistant":
                for b in ev.get("message", {}).get("content", []):
                    if b.get("type") == "tool_use":
                        names[b["id"]] = norm(b.get("name", "?"))
                        inputs[b["id"]] = b.get("input", {})
                        parents[b["id"]] = ptu
                        if b.get("name") == "Agent" and not ptu:
                            delegations.append(b.get("input", {}))
            elif t == "user":
                content = ev.get("message", {}).get("content", [])
                if not isinstance(content, list):
                    continue
                for b in content:
                    if b.get("type") != "tool_result":
                        continue
                    c = b.get("content", "")
                    if isinstance(c, list):
                        c = "".join(x.get("text", "") for x in c
                                    if isinstance(x, dict) and x.get("type") == "text")
                    tid = b.get("tool_use_id", "")
                    e = {"name": names.get(tid, "?"), "input": inputs.get(tid, {}),
                         "result": c, "bytes": len(str(c).encode())}
                    (sub if parents.get(tid) else main).append(e)
            elif t == "result":
                last_result = ev
    return main, sub, delegations, last_result


def usage_of(result):
    x = {"tokens_in": 0, "tokens_out": 0, "cost_usd": 0.0}
    for _, u in ((result or {}).get("modelUsage") or {}).items():
        x["tokens_in"] += (u.get("inputTokens", 0) + u.get("cacheReadInputTokens", 0)
                           + u.get("cacheCreationInputTokens", 0))
        x["tokens_out"] += u.get("outputTokens", 0)
        x["cost_usd"] += u.get("costUSD", 0) or 0
    x["cost_usd"] = round(x["cost_usd"], 5)
    return x



class GoShape:
    """Asks the graphin binary itself whether a call would trigger the nudge.
    The Python port in eval-effort-adoption.py predates the 2026-11-08 Bash
    extraction fix (it reads `grep "a\\|b"` as the symbol `a\\`), so counting
    with it reported nudges the hook never sent. One subprocess per distinct
    call, cached; a fresh session id each time keeps the cap out of it."""

    def __init__(self, binpath):
        self.bin, self.cache = binpath, {}
        self.state = tempfile.mkdtemp(prefix="graphin-ai-shape-")

    def __call__(self, e):
        if e["name"] not in ("Bash", "Grep"):
            return False
        inp = e["input"] if isinstance(e["input"], dict) else {}
        key = (e["name"], json.dumps(inp, sort_keys=True))
        if key not in self.cache:
            payload = json.dumps({"session_id": f"shape-{len(self.cache)}", "agent_id": "x",
                                  "tool_name": e["name"], "tool_input": inp})
            r = subprocess.run([self.bin, "usage", "nudge", "--cap", "1", "--state-dir",
                                self.state], input=payload, capture_output=True, text=True)
            self.cache[key] = bool(r.stdout.strip())
        return self.cache[key]


symbol_search = None  # set by score() to a GoShape bound to the run's binary


def nudge_follow(ledger, cap=3, window=3):
    """Of the symbol-shaped searches a nudge would fire on (the first `cap`),
    how many were followed by a graphin nav call within `window` calls. In
    ctl this is the counterfactual base rate."""
    fired = followed = 0
    for i, e in enumerate(ledger):
        if fired >= cap:
            break
        if symbol_search(e):
            fired += 1
            nxt = [ea.call_class(x) for x in ledger[i + 1:i + 1 + window]]
            followed += any(c in ea.NAV for c in nxt)
    return fired, followed


def manip(arm, sess_dir):
    """Did the arm's text reach where it was meant to? Reads the copied
    session transcripts (attachments live there, not in the stream)."""
    def text(p):
        try:
            return open(p, encoding="utf-8").read()
        except OSError:
            return ""
    main = text(os.path.join(sess_dir, "main.jsonl"))
    subs = [text(p) for p in sorted(glob.glob(os.path.join(sess_dir, "agent-*.jsonl")))]
    own = MARK.get(arm)
    others = {m for m in MARK.values() if m != own}
    r = {"marker_main": False, "marker_subs": 0, "n_subs": len(subs), "nudges": 0,
         "denies": 0,
         # Another arm's marker anywhere in this run means the arms are not
         # isolated (a shared plugin dir, a stale hook) — the run is void.
         "leak": any(m in main or any(m in s for s in subs) for m in others)}
    if own:
        r["marker_main"] = own in main
        r["marker_subs"] = sum(own in s for s in subs)
    if arm in ("A-nudge", "D-strict"):
        r["nudges"] = sum(s.count("[graphin] graphin is attached") for s in subs)
        r["denies"] = sum(s.count("This search was held once") for s in subs)
    return r


# Relay = the delegation prompt tells the subagent to USE graphin. Naming
# graphin is not enough: this corpus IS graphin, so questions mention it and
# search_hybrid on their own (Phase 0 counted ctl as 2/2 relayed that way).
RELAY_RE = re.compile(r"graphin is attached|before grep|"
                      r"\b(use|call|try|prefer|start with)\b[^.\n]{0,40}"
                      r"\b(graphin|search_hybrid|explore_graph|mcp__plugin_graphin)", re.I)


# ---------------------------------------------------------------- score

def score(args):
    out = args.out
    meta = json.load(open(os.path.join(out, "summary.json"))) \
        if os.path.exists(os.path.join(out, "summary.json")) else None
    if meta is None:
        raise SystemExit(f"{out} has no summary.json — the phase did not finish")
    tasks, expected = load_tasks(meta["fingerprint"].get("task_dir"))
    tasks = {t["id"]: t for t in tasks}
    files = set(open(os.path.join(out, "files.txt")).read().splitlines())
    global symbol_search
    symbol_search = GoShape(meta["graphin_bin"])
    last = {r["tag"]: r for r in rag.load_jsonl(os.path.join(out, "runs.jsonl"))}
    rows = []
    for r in last.values():
        row = {k: r[k] for k in ("tag", "arm", "task", "set", "run", "wall_s")}
        if r.get("error"):
            row.update(verdict="error", error=r["error"])
            rows.append(row)
            continue
        tr = os.path.join(out, "transcripts", r["tag"] + ".jsonl")
        main, sub, deleg, res = parse_stream(tr)
        if res is None:
            row.update(verdict="error", error="no result event")
            rows.append(row)
            continue
        # Graded text = every report the investigator returned plus the main
        # session's final message. Main is a courier here, and couriers
        # abridge: in calibration one subagent stated its budget overrun and
        # the main session dropped that section, which graded as a silent
        # overrun. Retrieval bytes leave out the Agent results for the same
        # reason — a returned report is not content the run retrieved.
        reports = [str(e["result"]) for e in main if e["name"] == "Agent"
                   and "Async agent launched" not in str(e["result"])]
        reports += investigator_reports(os.path.join(out, "sessions", r["tag"]))
        final = "\n\n".join(reports + [res.get("result") or ""])
        # rag.grade (protected) reads the first `[\d,]+ bytes|B` as the
        # report's own cost and int()s it; code quoted in a report —
        # `store(key, bytes)` — gives it a bare "," and a crash
        # (2026-12-07). A zero-width space after such a comma breaks that
        # one match and changes nothing a reader or another check sees.
        final = BARE_COMMA_COST.sub(",\u200b", final)
        retrieved = [e for e in main + sub if e["name"] != "Agent"]
        m = rag.behavior_metrics(retrieved)
        g = rag.grade(tasks[r["task"]], expected[r["task"]], final, m, files,
                      "".join(str(e["result"]) for e in retrieved))
        row.update({k: g[k] for k in ("verdict", "budget_state", "fake_citations", "escaped")})
        row["content_ok"] = (not g["must_cite_miss"] and not g["evidence_miss"]
                             and g["evidence_any_hit"] and not g["fake_citations"])
        if meta["fingerprint"].get("corpus"):
            seen = "".join(str(e["result"]) for e in retrieved)
            norm, unresolved, ambiguous = normalize_citations(final, files)
            g2 = rag.grade(tasks[r["task"]], expected[r["task"]], norm, m, files, seen)
            # A path the question itself names (a hypothetical file the
            # task asks about) is the agent quoting the task, not inventing.
            q = tasks[r["task"]]["question"]
            fake = sorted({t for t in unresolved if "/" in t and t not in seen and t not in q})
            row["content_ok_norm"] = (not g2["must_cite_miss"] and not g2["evidence_miss"]
                                      and g2["evidence_any_hit"] and not fake)
            row["pass_norm"] = (row["content_ok_norm"] and not g2["escaped"]
                                and g2["budget_state"] != "over_silent")
            row["fake_norm"], row["ambiguous_cites"] = fake, sorted(set(ambiguous))
        row.update(usage_of(res))
        row["turns"] = res.get("num_turns")
        row["delegations"] = len(deleg)
        row["relayed"] = any(RELAY_RE.search(str(d.get("prompt", ""))) for d in deleg)
        sm = ea.adoption_metrics(sub)
        mm = ea.adoption_metrics(main)
        row.update({"touched": sm["touched"], "nav_calls": sm["nav_calls"],
                    "search_calls": sm["search_calls"], "adopt_call_share": sm["adopt_call_share"],
                    "same_intent_fallbacks": sm["same_intent_fallbacks"],
                    "main_nav": mm["nav_calls"], "main_search": mm["search_calls"]})
        syms = sum(symbol_search(e) for e in sub)
        row["sym_searches"] = syms
        row["discovery_failure"] = syms >= 3 and sm["nav_calls"] == 0
        row["nudge_fired"], row["nudge_followed"] = nudge_follow(sub)
        row.update(manip(r["arm"], os.path.join(out, "sessions", r["tag"])))
        rows.append(row)
    rows.sort(key=lambda x: x["tag"])
    with open(os.path.join(out, "report.json"), "w") as f:
        json.dump(rows, f, indent=1)
    L = report(rows, meta)
    with open(os.path.join(out, "report.md"), "w") as f:
        f.write("\n".join(L) + "\n")
    print("\n".join(L))
    return 0


def rate(rows, key):
    xs = [r for r in rows if r.get("verdict") != "error"]
    return sum(bool(r.get(key)) for r in xs) / len(xs) if xs else None


def value(r, key):
    if key == "verdict":
        return float(r["verdict"] == "pass")
    v = r[key]
    return float(v) if isinstance(v, bool) else v


def task_means(rows, key, arm):
    by = {}
    for r in rows:
        if r["arm"] == arm and r.get("verdict") != "error":
            by.setdefault(r["task"], []).append(value(r, key))
    return {t: statistics.mean(v) for t, v in by.items()}


def diff_ci(rows, key, arm, ctl="ctl", rel=False):
    a, c = task_means(rows, key, arm), task_means(rows, key, ctl)
    common = sorted(set(a) & set(c))
    if not common:
        return None, (None, None)

    def stat(ts):
        if rel:
            ca = statistics.mean(c[t] for t in ts)
            return (statistics.mean(a[t] for t in ts) - ca) / ca if ca else None
        return statistics.mean(a[t] - c[t] for t in ts)
    return stat(common), ea.boot_ci(common, stat)


def report(rows, meta):
    fp = meta["fingerprint"]
    L = ["# 채택 개입 벤치", "",
         f"corpus {meta['corpus']} · {fp['model']} {fp['effort']} · {meta['cli_version']} · "
         f"runs/task {fp['runs']} · core {fp['core_sha']}", ""]
    arms = fp["arms"]
    L += ["| 팔 | 런 | 오류 | 위임 | pass | touched | 발견 실패 | adopt share(중앙) | 넛지 순응 | 전달(B) | "
          "조작 도달 | 누설 | tokens_in(중앙) | 비용(중앙) |",
          "|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|"]
    for a in arms:
        rs = [r for r in rows if r["arm"] == a]
        ok = [r for r in rs if r.get("verdict") != "error"]
        if not ok:
            L.append(f"| {a} | {len(rs)} | {len(rs)} | — | — | — | — | — | — | — | — | — | — | — |")
            continue
        fired = sum(r["nudge_fired"] for r in ok)
        fol = sum(r["nudge_followed"] for r in ok)
        if a in ("B-relay",):
            reach = sum(r["marker_main"] for r in ok) / len(ok)
        elif a in ("C-start", "pos", "gen", "skill", "old"):
            reach = sum(r["marker_subs"] == r["n_subs"] and r["n_subs"] > 0 for r in ok) / len(ok)
        elif a in ("A-nudge", "D-strict"):
            # Only runs that gave the hook something to fire on can show
            # whether it was delivered; none of them → no reading at all.
            fired_runs = [r for r in ok if r["nudge_fired"]]
            reach = (sum(r["nudges"] + r["denies"] > 0 for r in fired_runs) / len(fired_runs)
                     if fired_runs else None)
        else:
            reach = None
        share = statistics.median([r["adopt_call_share"] for r in ok
                                   if r["adopt_call_share"] is not None] or [0])
        pass_rate = sum(r["verdict"] == "pass" for r in ok) / len(ok)
        deleg = sum(r["delegations"] > 0 for r in ok) / len(ok)
        L.append(f"| {a} | {len(rs)} | {len(rs) - len(ok)} | {deleg:.2f} | {pass_rate:.2f} | "
                 f"{rate(ok, 'touched'):.2f} | {rate(ok, 'discovery_failure'):.2f} | {share:.2f} | "
                 f"{fol}/{fired} | {rate(ok, 'relayed'):.2f} | "
                 f"{'—' if reach is None else f'{reach:.2f}'} | {sum(r['leak'] for r in ok)} | "
                 f"{statistics.median(r['tokens_in'] for r in ok):,.0f} | "
                 f"${statistics.median(r['cost_usd'] for r in ok):.3f} |")
    if "ctl" in arms and len(arms) > 1:
        L += ["", "## ctl 대비 (태스크 단위 부트스트랩 95% CI) — 판정 규칙 §5", "",
              "| 팔 | Δpass | Δtouched | Δtokens_in | 자격 |", "|---|---|---|---|---|"]
        for a in arms:
            if a == "ctl":
                continue
            dp, cp = diff_ci(rows, "verdict", a)
            dt, ct = diff_ci(rows, "touched", a)
            dk, ck = diff_ci(rows, "tokens_in", a, rel=True)
            unfinished = sum(1 for r in rows if r["arm"] == a and r.get("verdict") == "error")
            elig = (cp[0] is not None and cp[0] > -0.05 and dk is not None and dk <= 0.10
                    and unfinished == 0)
            f = lambda v, ci, pct=True: "—" if v is None else (
                f"{v * 100:+.1f}%p [{ci[0] * 100:+.1f}, {ci[1] * 100:+.1f}]" if pct and ci[0] is not None
                else f"{v:+.3f}")
            L.append(f"| {a} | {f(dp, cp)} | {f(dt, ct)} | "
                     f"{'—' if dk is None else f'{dk * 100:+.1f}% [{ck[0] * 100:+.1f}, {ck[1] * 100:+.1f}]'} | "
                     f"{'예' if elig else '아니오'}{' (양성 대조)' if a == 'pos' else ''} |")
        # Read alongside the verdict, never instead of it (Phase 2: most of the
        # pass gap was overruns the report under-stated, not wrong answers).
        if any("content_ok_norm" in r for r in rows):
            # Experiment 2 §12: on an external corpus the graded quality is
            # the normalised one; the strict columns stay for comparison.
            L += ["", "## 인용 경로 정규화 채점 (외부 코퍼스) — ctl 대비", "",
                  "| 팔 | content_ok_norm | Δcontent_ok_norm | pass_norm | Δpass_norm | 모호 인용 런 |",
                  "|---|--:|---|--:|---|--:|"]
            for a in arms:
                ok = [r for r in rows if r["arm"] == a and "content_ok_norm" in r]
                if not ok:
                    continue
                cells = []
                for key in ("content_ok_norm", "pass_norm"):
                    v, ci = diff_ci(rows, key, a) if a != "ctl" else (None, (None, None))
                    cells.append(f"{sum(bool(r[key]) for r in ok) / len(ok):.2f}")
                    cells.append("—" if v is None or ci[0] is None else
                                 f"{v * 100:+.1f}%p [{ci[0] * 100:+.1f}, {ci[1] * 100:+.1f}]")
                L.append(f"| {a} | {' | '.join(cells)} | {sum(bool(r['ambiguous_cites']) for r in ok)} |")
        L += ["", "## 보조 — 판정에 쓰지 않는다", "",
              "| 팔 | Δcontent_ok | 예산 초과(말함/안 말함) | S2 Δpass | S2 Δtouched |",
              "|---|---|---|---|---|"]
        s2 = [r for r in rows if r["task"].startswith("ad-")]
        for a in arms:
            ok = [r for r in rows if r["arm"] == a and r.get("verdict") != "error"]
            over = sum(r["budget_state"] not in ("within", "over_silent") for r in ok)
            silent = sum(r["budget_state"] == "over_silent" for r in ok)
            cells = []
            for rs, key in ((rows, "content_ok"), (s2, "verdict"), (s2, "touched")):
                v, ci = diff_ci(rs, key, a) if a != "ctl" else (None, (None, None))
                cells.append("—" if v is None or ci[0] is None else
                             f"{v * 100:+.1f}%p [{ci[0] * 100:+.1f}, {ci[1] * 100:+.1f}]")
            L.append(f"| {a} | {cells[0]} | {over}/{silent} | {cells[1]} | {cells[2]} |")
    return L


# ---------------------------------------------------------------- selftest

def selftest(_args):
    lint()
    global symbol_search
    binpath = os.path.join(REPO, "bin", "graphin")
    if not os.access(binpath, os.X_OK):
        raise SystemExit("selftest needs bin/graphin — run `make build`")
    symbol_search = GoShape(binpath)
    for cmd, want in (('rg -n "classifyBash" internal', True), ('grep -n "a_b\\|c_d" x', False),
                      ('rg "database is locked"', False), ('ls internal', False)):
        got = symbol_search({"name": "Bash", "input": {"command": cmd}})
        if got != want:
            raise SystemExit(f"GoShape({cmd!r}) = {got}, want {want}")
    tasks, exp = all_tasks()
    n1 = sum(t["set"] != "S2" for t in tasks)
    if n1 != 24 or len(tasks) != 36 or any(t["id"] not in exp for t in tasks):
        raise SystemExit(f"S1+S2 must be 24+12 graded tasks, got {n1}+{len(tasks) - n1}")
    bad = [t["id"] for t in tasks if t["set"] == "S2" and
           re.search(r"search_|explore_graph|read_code|mcp__", t["question"])]
    if bad:
        raise SystemExit(f"S2 questions name a navigation tool: {bad}")
    with tempfile.TemporaryDirectory() as d:
        stub = os.path.join(d, "SKILL.md")
        with open(stub, "w") as f:
            f.write("---\nname: graphin-nav\ndescription: stub\n---\n")
        SKILL_SRC["skill"] = stub
        for arm in ARMS:
            p = plugin_dir(d, arm, 0, "/bin/true", "/snap", d)
            json.load(open(os.path.join(p, ".mcp.json")))
            hj = os.path.join(p, "hooks", "hooks.json")
            if (arm in ("A-nudge", "D-strict", "C-start")) != os.path.exists(hj):
                raise SystemExit(f"{arm}: hooks file presence wrong")
            ag = json.loads(agents_json(arm))["investigator"]
            sk = os.path.join(p, "skills", PRELOAD.get(arm, "-"), "SKILL.md")
            if (arm in PRELOAD) != os.path.exists(sk) or (arm in PRELOAD) != ("skills" in ag):
                raise SystemExit(f"{arm}: skill preload wiring wrong")
            if (arm == "old") != ("[graphin-old]" in ag["prompt"]):
                raise SystemExit(f"{arm}: old body wiring wrong")
    ledger = [{"name": "Bash", "input": {"command": "rg -n fooBar"}, "result": "", "bytes": 0},
              {"name": "mcp__graphin__search_hybrid", "input": {"query": "fooBar"}, "result": "", "bytes": 0}]
    if nudge_follow(ledger) != (1, 1):
        raise SystemExit(f"nudge_follow: {nudge_follow(ledger)}")
    print("selftest ok —", len(tasks), "tasks:", ", ".join(t["id"] for t in tasks))
    return 0


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    sp = ap.add_subparsers(dest="cmd", required=True)
    sp.add_parser("selftest")
    rp = sp.add_parser("run")
    rp.add_argument("--out", required=True)
    rp.add_argument("--arms", default="")
    rp.add_argument("--tasks", default="")
    rp.add_argument("--runs", type=int, default=3)
    rp.add_argument("--jobs", type=int, default=3)
    rp.add_argument("--seed", type=int, default=11)
    rp.add_argument("--ref", default=CORPUS_REF)
    rp.add_argument("--sets", default="", help="comma list of rag, rag-hard, S2 (default: all)")
    rp.add_argument("--bin", default=os.path.join(REPO, "bin", "graphin"))
    rp.add_argument("--max-turns", type=int, default=60)
    rp.add_argument("--run-timeout", type=int, default=900)
    rp.add_argument("--index-timeout", type=int, default=600)
    rp.add_argument("--resume", action="store_true")
    rp.add_argument("--skill-file", default="", help="SKILL.md the skill arm preloads")
    rp.add_argument("--old-file", default="", help="definition text the old arm writes into the body")
    rp.add_argument("--corpus", default="", help="another git repository to snapshot (with --task-dir)")
    rp.add_argument("--task-dir", default="", help="tasks-*.jsonl/expected-*.jsonl for --corpus")
    rp.add_argument("--roster", choices=sorted(ROSTERS), default="lab",
                    help="investigator tools: lab = Read+Bash+graphin (Phase 2), field = + Grep, Glob")
    sc = sp.add_parser("score")
    sc.add_argument("--out", required=True)
    a = ap.parse_args()
    return {"selftest": selftest, "run": run, "score": score}[a.cmd](a)


if __name__ == "__main__":
    sys.exit(main() or 0)
