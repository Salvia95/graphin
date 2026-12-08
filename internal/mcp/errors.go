package mcp

import "strings"

// Tool-level error codes (§3.0). They travel as XML inside a tool result with
// isError=true, not as JSON-RPC protocol errors.
const (
	ErrNodeNotFound     = "NODE_NOT_FOUND"
	ErrNodeGone         = "NODE_GONE"
	ErrNotBootstrapped  = "NOT_BOOTSTRAPPED"
	ErrLockHeld         = "LOCK_HELD"
	ErrModelUnavailable = "MODEL_UNAVAILABLE"
	// ErrLeaderChanged: this server answers through the session that holds
	// the workspace lock, and that session ended mid-call. Reads are retried
	// internally; this surfaces only for a call that may already have
	// written, which the caller has to look at before repeating.
	ErrLeaderChanged = "LEADER_CHANGED"
	// ErrAmbiguousRef: a name given in place of a node id matched several
	// units. The response lists them; the server does not pick one.
	ErrAmbiguousRef = "AMBIGUOUS_REF"
	// ErrGitUnavailable: git is not installed, or the workspace is not in a
	// git repository. The git tools and the ref parameters cannot answer.
	ErrGitUnavailable = "GIT_UNAVAILABLE"
	// ErrBadRef: a ref or range that does not name a commit here.
	ErrBadRef = "BAD_REF"
	// ErrInternal covers unexpected failures outside the five spec codes.
	ErrInternal = "INTERNAL"
)

// ErrorXML renders a tool error body, optionally with the current system
// status attached.
func ErrorXML(code, msg string, st *Status) string {
	var sb strings.Builder
	sb.WriteString(`<error code="`)
	sb.WriteString(EscapeAttr(code))
	sb.WriteString(`">`)
	sb.WriteString(EscapeText(msg))
	sb.WriteString(`</error>`)
	if st != nil {
		sb.WriteString("\n")
		sb.WriteString(st.XML())
	}
	return sb.String()
}
