package usage

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func nudgeOnce(t *testing.T, dir string, args []string, payload map[string]any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(payload)
	var out, errb bytes.Buffer
	if rc := runNudge(append([]string{"--state-dir", dir}, args...), bytes.NewReader(b), &out, &errb); rc != 0 {
		t.Fatalf("rc=%d stderr=%s", rc, errb.String())
	}
	if out.Len() == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatalf("non-JSON output %q", out.String())
	}
	return m["hookSpecificOutput"].(map[string]any)
}

func bash(agent, cmd string) map[string]any {
	return map[string]any{"session_id": "s1", "agent_id": agent, "tool_name": "Bash",
		"tool_input": map[string]any{"command": cmd}}
}

func TestNudgeOnlySymbolSearches(t *testing.T) {
	dir := t.TempDir()
	for _, cmd := range []string{
		`rg "database is locked"`,    // literal
		`rg 'fooBar|bazQux'`,         // several names: grep's question
		`grep -rn "^func " internal`, // regex
		`ls internal/usage`,          // not a search
		`rg -n admin`,                // plain lowercase word: not a symbol
	} {
		if got := nudgeOnce(t, dir, nil, bash("a1", cmd)); got != nil {
			t.Errorf("%s: nudged %v, want silence", cmd, got)
		}
	}
	got := nudgeOnce(t, dir, nil, bash("a1", `rg -n "classifyBash" internal`))
	if got == nil || !strings.Contains(got["additionalContext"].(string), `search_hybrid("classifyBash")`) {
		t.Fatalf("symbol search: got %v, want a nudge naming classifyBash", got)
	}
	grep := map[string]any{"session_id": "s1", "agent_id": "a9", "tool_name": "Grep",
		"tool_input": map[string]any{"pattern": "PatternShape"}}
	if nudgeOnce(t, dir, nil, grep) == nil {
		t.Fatal("Grep tool with a symbol pattern: want a nudge")
	}
}

func TestNudgeCapIsPerAgent(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 2; i++ {
		if nudgeOnce(t, dir, []string{"--cap", "2"}, bash("a1", `rg fooBar`)) == nil {
			t.Fatalf("nudge %d under the cap: got none", i+1)
		}
	}
	if got := nudgeOnce(t, dir, []string{"--cap", "2"}, bash("a1", `rg fooBar`)); got != nil {
		t.Fatalf("past the cap: got %v", got)
	}
	if nudgeOnce(t, dir, []string{"--cap", "2"}, bash("a2", `rg fooBar`)) == nil {
		t.Fatal("another agent in the same session has its own budget")
	}
}

func TestStrictDeniesOnceThenNudges(t *testing.T) {
	dir := t.TempDir()
	args := []string{"--mode", "strict", "--cap", "1"}
	first := nudgeOnce(t, dir, args, bash("a1", `rg fooBar`))
	if first["permissionDecision"] != "deny" || !strings.Contains(first["permissionDecisionReason"].(string), "run the search again") {
		t.Fatalf("first symbol search: got %v, want a deny that says it may be repeated", first)
	}
	second := nudgeOnce(t, dir, args, bash("a1", `rg fooBar`))
	if second["permissionDecision"] != nil || second["additionalContext"] == nil {
		t.Fatalf("second: got %v, want a nudge, not a deny", second)
	}
	if got := nudgeOnce(t, dir, args, bash("a1", `rg fooBar`)); got != nil {
		t.Fatalf("third: got %v, want silence past the cap", got)
	}
}

func TestNudgeFailsOpen(t *testing.T) {
	var out, errb bytes.Buffer
	if rc := runNudge([]string{"--state-dir", t.TempDir()}, strings.NewReader("not json"), &out, &errb); rc != 0 || out.Len() != 0 {
		t.Fatalf("garbage input: rc=%d out=%q, want 0 and silence", rc, out.String())
	}
}
