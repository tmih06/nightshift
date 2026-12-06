package acpworker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// acpVersion is the protocol version the worker speaks.
const acpVersion = 1

// The pieces of ACP the worker uses. Anything else the agent sends is ignored.

type acpUpdate struct {
	SessionUpdate string         `json:"sessionUpdate"`
	ToolCallID    string         `json:"toolCallId"`
	Title         string         `json:"title"`
	Kind          string         `json:"kind"`
	Status        string         `json:"status"`
	RawInput      map[string]any `json:"rawInput"`
	Meta          map[string]any `json:"_meta"`
	// Text is what a message chunk says; ToolOutput what a tool call shows.
	// Both come out of the update's "content", which is an object for the
	// first and a list for the second.
	Text       string         `json:"-"`
	ToolOutput []acpToolBlock `json:"-"`
}

// acpToolBlock is one block of a tool call's content.
type acpToolBlock struct {
	Type    string `json:"type"`
	Content struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Resource struct {
			Text string `json:"text"`
		} `json:"resource"`
	} `json:"content"`
}

// text is what a tool call's content says, as plain text.
func (u *acpUpdate) text(blocks []acpToolBlock) string {
	var parts []string
	for i := range blocks {
		c := blocks[i].Content
		switch {
		case c.Text != "":
			parts = append(parts, c.Text)
		case c.Resource.Text != "":
			parts = append(parts, c.Resource.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// parseUpdate reads a session/update notification's update.
func parseUpdate(params json.RawMessage) (acpUpdate, string, bool) {
	var wire struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &wire) != nil {
		return acpUpdate{}, "", false
	}
	var u acpUpdate
	if json.Unmarshal(wire.Update, &u) != nil {
		return acpUpdate{}, "", false
	}
	var content struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(wire.Update, &content) == nil {
		readContent(&u, bytes.TrimSpace(content.Content))
	}
	return u, wire.SessionID, true
}

// readContent takes an update's content: a message chunk's is an object with
// text, a tool call's is a list of what it showed.
func readContent(u *acpUpdate, content []byte) {
	if len(content) > 0 && content[0] == '[' {
		if err := json.Unmarshal(content, &u.ToolOutput); err != nil {
			u.ToolOutput = nil
		}
		return
	}
	var chunk struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &chunk) == nil {
		u.Text = chunk.Text
	}
}

// toolName is what the agent calls the tool, as precisely as it says.
func (u *acpUpdate) toolName() string {
	if name, ok := u.Meta["cognition.ai/inferenceToolName"].(string); ok && name != "" {
		return name
	}
	if u.Kind != "" {
		return u.Kind
	}
	return u.Title
}

// isWorkerTool is whether the call is one of the worker's own tools, which
// the worker records itself when the agent calls them.
func (u *acpUpdate) isWorkerTool() bool {
	for _, s := range []string{u.toolName(), u.Title} {
		low := strings.ToLower(s)
		if strings.Contains(low, askTool) || strings.Contains(low, progressTool) {
			return true
		}
	}
	return false
}

// toolInput is what to record as a call's input.
func (u *acpUpdate) toolInput() map[string]any {
	if len(u.RawInput) > 0 {
		return u.RawInput
	}
	if text := u.text(u.ToolOutput); text != "" {
		return map[string]any{"command": text}
	}
	return map[string]any{"title": u.Title}
}

// promptResult is what session/prompt answers with.
type promptResult struct {
	StopReason string `json:"stopReason"`
	Usage      struct {
		InputTokens      int64 `json:"inputTokens"`
		OutputTokens     int64 `json:"outputTokens"`
		CachedReadTokens int64 `json:"cachedReadTokens"`
	} `json:"usage"`
}

// stopReason is the events file's word for why a response ended.
func (r promptResult) stopReason() string {
	switch r.StopReason {
	case "max_tokens", "max_turn_requests":
		return "length"
	case outcomeCancelled:
		return "aborted"
	case "refusal":
		return "error"
	}
	return "stop"
}

// agentSession is one ACP conversation.
type agentSession struct {
	conn *rpcConn
	id   string
}

func (s *agentSession) initialize(ctx context.Context) error {
	_, err := s.conn.call(ctx, "initialize", map[string]any{
		"protocolVersion":    acpVersion,
		"clientCapabilities": map[string]any{},
	})
	return err
}

// mcpServers is the one MCP server the agent is given: the worker's tools.
func mcpServers(url string) []map[string]any {
	return []map[string]any{{"type": "http", "name": "nightshift", "url": url, "headers": []any{}}}
}

func (s *agentSession) create(ctx context.Context, cwd, toolsURL string) error {
	raw, err := s.conn.call(ctx, "session/new", map[string]any{"cwd": cwd, "mcpServers": mcpServers(toolsURL)})
	if err != nil {
		return err
	}
	var res struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.SessionID == "" {
		return fmt.Errorf("the agent made no session: %s", raw)
	}
	s.id = res.SessionID
	return nil
}

func (s *agentSession) load(ctx context.Context, id, cwd, toolsURL string) error {
	_, err := s.conn.call(ctx, "session/load", map[string]any{
		keySession: id, "cwd": cwd, "mcpServers": mcpServers(toolsURL),
	})
	if err == nil {
		s.id = id
	}
	return err
}

func (s *agentSession) setMode(ctx context.Context, mode string) error {
	_, err := s.conn.call(ctx, "session/set_mode", map[string]any{keySession: s.id, "modeId": mode})
	return err
}

func (s *agentSession) prompt(ctx context.Context, text string) (promptResult, error) {
	raw, err := s.conn.call(ctx, "session/prompt", map[string]any{
		keySession: s.id,
		"prompt":   []map[string]any{{keyType: eventText, keyText: text}},
	})
	if err != nil {
		return promptResult{}, err
	}
	var res promptResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return promptResult{}, fmt.Errorf("read the agent's answer: %w", err)
	}
	return res, nil
}

func (s *agentSession) cancel() error {
	return s.conn.tell("session/cancel", map[string]any{keySession: s.id})
}

// permissionAnswer approves what the agent asks to do: nobody is there to
// answer, and the sandbox is what contains it.
func permissionAnswer(params json.RawMessage) map[string]any {
	var p struct {
		Options []struct {
			ID   string `json:"optionId"`
			Kind string `json:"kind"`
		} `json:"options"`
	}
	if json.Unmarshal(params, &p) != nil {
		return map[string]any{keyOutcome: map[string]any{keyOutcome: outcomeCancelled}}
	}
	pick := ""
	for _, kind := range []string{"allow_always", "allow_once"} {
		for i := range p.Options {
			if pick == "" && p.Options[i].Kind == kind {
				pick = p.Options[i].ID
			}
		}
	}
	if pick == "" {
		return map[string]any{keyOutcome: map[string]any{keyOutcome: outcomeCancelled}}
	}
	return map[string]any{keyOutcome: map[string]any{keyOutcome: "selected", "optionId": pick}}
}
