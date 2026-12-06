package acpworker

// Words the worker repeats: the kinds of event it commits, the keys of the
// JSON it speaks, and the one agent it has a profile for.
const (
	eventInput      = "input"
	eventText       = "text"
	eventToolCall   = "tool_call"
	eventToolResult = "tool_result"
	eventUsage      = "usage"

	keyType     = "type"
	keyName     = "name"
	keyText     = "text"
	keyQuestion = "question"

	keySession = "sessionId"
	keyOutcome = "outcome"

	outcomeCancelled = "cancelled"

	jsonrpcVersion = "2.0"
	agentDevin     = "devin"
)
