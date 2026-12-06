package acpworker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
)

// fakeAgentEnv makes the test binary act as a scripted ACP agent on stdio,
// which is how the worker is exercised without a real coding agent.
const fakeAgentEnv = "ACPWORKER_FAKE_AGENT"

func TestMain(m *testing.M) {
	if os.Getenv(fakeAgentEnv) != "" {
		runFakeAgent(os.Stdin, os.Stdout)
		return
	}
	os.Exit(m.Run())
}

// fakeAgent answers the protocol and acts on the words of a prompt: "tool"
// runs a shell tool, "ask" calls ask_lead, "progress" calls update_progress,
// and anything else is echoed.
type fakeAgent struct {
	out      *bufio.Writer
	toolsURL string
}

func runFakeAgent(in, out *os.File) {
	a := &fakeAgent{out: bufio.NewWriter(out)}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var m rpcMessage
		if json.Unmarshal(sc.Bytes(), &m) != nil || m.Method == "" {
			continue
		}
		a.handle(m)
	}
}

func (a *fakeAgent) write(v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		note(os.Stderr, "fake agent: %v", err)
		return
	}
	if _, err := a.out.Write(append(raw, '\n')); err != nil {
		note(os.Stderr, "fake agent: %v", err)
	}
	if err := a.out.Flush(); err != nil {
		note(os.Stderr, "fake agent: %v", err)
	}
}

func (a *fakeAgent) reply(m rpcMessage, result any) {
	a.write(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(m.ID), "result": result})
}

func (a *fakeAgent) update(u map[string]any) {
	a.write(map[string]any{"jsonrpc": "2.0", "method": "session/update",
		"params": map[string]any{"sessionId": "s1", "update": u}})
}

func (a *fakeAgent) handle(m rpcMessage) {
	switch m.Method {
	case "initialize":
		a.reply(m, map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true}})
	case "session/new", "session/load":
		var p struct {
			SessionID  string `json:"sessionId"`
			MCPServers []struct {
				URL string `json:"url"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			note(os.Stderr, "fake agent: %v", err)
		}
		if len(p.MCPServers) > 0 {
			a.toolsURL = p.MCPServers[0].URL
		}
		if m.Method == "session/load" {
			// A real agent replays the conversation as updates.
			a.update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "REPLAYED"}})
			a.reply(m, map[string]any{})
			return
		}
		a.reply(m, map[string]any{"sessionId": "s1"})
	case "session/set_mode":
		a.reply(m, map[string]any{})
	case "session/prompt":
		a.prompt(m)
	}
}

func (a *fakeAgent) prompt(m rpcMessage) {
	var p struct {
		Prompt []struct {
			Text string `json:"text"`
		} `json:"prompt"`
	}
	if err := json.Unmarshal(m.Params, &p); err != nil {
		note(os.Stderr, "fake agent: %v", err)
	}
	text := ""
	if len(p.Prompt) > 0 {
		text = p.Prompt[0].Text
	}
	chunk := func(s string) {
		a.update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": s}})
	}
	switch {
	case strings.Contains(text, "ask"):
		a.callTool("ask_lead", map[string]any{"question": "which table?"})
		chunk("waiting for the lead")
	case strings.Contains(text, "progress"):
		a.callTool("update_progress", map[string]any{"current_step": "writing", "next_action": "test"})
		chunk("saved")
	case strings.Contains(text, "tool"):
		chunk("running it. ")
		a.update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t1", "title": "Ran echo", "kind": "execute",
			"content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "resource", "resource": map[string]any{"text": "echo hi"}}}}})
		a.update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t1", "status": "in_progress",
			"content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "hi"}}}})
		a.update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t1", "status": "completed"})
		chunk("it printed hi")
	default:
		chunk("echo: " + text)
	}
	a.reply(m, map[string]any{"stopReason": "end_turn",
		"usage": map[string]any{"inputTokens": 10, "outputTokens": 2, "cachedReadTokens": 5}})
}

// callTool calls one of the worker's tools the way an agent does, and shows
// the call to the worker as the agent's own tool call too.
func (a *fakeAgent) callTool(name string, args map[string]any) {
	id := "call-" + name
	a.update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": id, "title": "nightshift: " + name, "kind": "other"})
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
	if err != nil {
		note(os.Stderr, "fake agent: %v", err)
		return
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, a.toolsURL, bytes.NewReader(body))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake agent:", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake agent:", err)
		return
	}
	if err := resp.Body.Close(); err != nil {
		note(os.Stderr, "fake agent: %v", err)
	}
	a.update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": id, "status": "completed"})
}
