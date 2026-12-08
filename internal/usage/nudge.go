package usage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Nudge is a PreToolUse hook for the adoption-intervention eval
// (docs/adoption-intervention-bench-design.md §3, arms A and D). When an agent
// is about to run a SYMBOL-shaped search — the same classification the usage
// report counts as a missed navigation (PatternShape, classifyBash) — it puts
// one sentence naming the graphin call in front of the agent:
//
//   - nudge: as additionalContext, at most --cap times per agent.
//   - strict: the first such search per agent is denied with that sentence as
//     the reason; after that it behaves like nudge.
//
// Every other search (regex, literal text, sweeps over several names) passes
// silently: those are grep's questions, and a reminder there is the noise that
// made Graphify's 8,348 nudges cost 3.7× the graph calls they produced
// (graphify#3435).
//
// It fails open. A hook that fires on every Bash call must never stop work
// because of its own error, so anything unexpected exits 0 with no output.
const defaultCore = "[graphin] graphin is attached: for a where-is, who-calls or what-breaks question " +
	"about `<Name>`, call `search_hybrid(\"<Name>\")` or `explore_graph(\"<Name>\", direction=\"used_by\")` " +
	"before grep — it returns file:line and callers in one call. Use grep for literal text, logs, " +
	"regexes and sweeps over several names."

const strictTail = " This search was held once; if graphin does not answer it, run the search again."

type nudgeInput struct {
	SessionID string         `json:"session_id"`
	AgentID   string         `json:"agent_id"`
	ToolName  string         `json:"tool_name"`
	ToolInput map[string]any `json:"tool_input"`
}

type nudgeState struct {
	Nudges int  `json:"nudges"`
	Denied bool `json:"denied"`
}

func runNudge(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("usage nudge", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		mode     = fs.String("mode", "nudge", "nudge | strict")
		cap_     = fs.Int("cap", 3, "nudges per agent")
		coreFile = fs.String("core-file", "", "sentence to show, with <Name> for the symbol (default: built in)")
		stateDir = fs.String("state-dir", filepath.Join(os.TempDir(), "graphin-nudge"), "per-agent counters")
	)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *mode != "nudge" && *mode != "strict" {
		fmt.Fprintf(stderr, "graphin usage nudge: --mode must be nudge or strict, got %q\n", *mode)
		return 2
	}
	core := defaultCore
	if *coreFile != "" {
		b, err := os.ReadFile(*coreFile)
		if err != nil {
			return 0 // fail open
		}
		core = strings.TrimSpace(string(b))
	}

	var in nudgeInput
	if err := json.NewDecoder(stdin).Decode(&in); err != nil {
		return 0
	}
	name := symbolOf(in)
	if name == "" {
		return 0
	}

	agent := in.AgentID
	if agent == "" {
		agent = "main"
	}
	sum := sha256.Sum256([]byte(in.SessionID + "\x00" + agent))
	path := filepath.Join(*stateDir, hex.EncodeToString(sum[:12])+".json")
	var st nudgeState
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &st)
	}

	text := strings.ReplaceAll(core, "<Name>", name)
	var out map[string]any
	switch {
	case *mode == "strict" && !st.Denied:
		st.Denied = true
		out = map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName":            "PreToolUse",
			"permissionDecision":       "deny",
			"permissionDecisionReason": text + strictTail,
		}}
	case st.Nudges < *cap_:
		st.Nudges++
		out = map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName":     "PreToolUse",
			"additionalContext": text,
		}}
	default:
		return 0
	}

	// The counter is written before the decision is emitted: a lost write
	// costs one extra nudge, a lost decision costs nothing — never the reverse
	// order, which could deny twice.
	if err := os.MkdirAll(*stateDir, 0o700); err != nil {
		return 0
	}
	if b, err := json.Marshal(st); err == nil {
		if err := os.WriteFile(path, b, 0o600); err != nil {
			return 0
		}
	}
	_ = json.NewEncoder(stdout).Encode(out)
	return 0
}

// symbolOf returns the identifier a symbol-shaped search is looking for, or ""
// when the call is not a search or its pattern is not symbol-shaped.
func symbolOf(in nudgeInput) string {
	var pattern string
	switch in.ToolName {
	case "Bash":
		cmd, _ := in.ToolInput["command"].(string)
		ok, p := classifyBash(cmd)
		if !ok {
			return ""
		}
		pattern = p
	case "Grep":
		pattern, _ = in.ToolInput["pattern"].(string)
	default:
		return ""
	}
	if PatternShape(pattern) != ShapeSymbol {
		return ""
	}
	for _, t := range strings.Fields(normalizePattern(pattern)) {
		if strongIdent(t) {
			return t
		}
	}
	return ""
}
