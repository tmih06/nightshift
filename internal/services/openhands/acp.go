package openhands

import "encoding/json"

const openCodeLauncher = "/tmp/opencode-acp"

// rewriteOpenCodeSettings points OpenHands's OpenCode provider at the launcher
// the sandbox image entrypoint writes. The SDK's default npx command cannot
// run opencode-ai's postinstall in the upstream image because npm 12 blocks
// lifecycle scripts there, which leaves only the package's erroring shim.
func rewriteOpenCodeSettings(payload map[string]any) bool {
	settings, ok := payload["agent_settings"].(map[string]any)
	if !ok || settings["acp_server"] != "opencode" {
		return false
	}
	command, hasCommand := settings["acp_command"].([]any)
	if hasCommand && len(command) > 0 {
		first, isString := command[0].(string)
		if !isString || first != "npx" {
			return false
		}
	}
	settings["acp_command"] = []any{openCodeLauncher}
	return true
}

func rewriteOpenCodeBody(raw []byte) []byte {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return raw
	}
	if !rewriteOpenCodeSettings(payload) {
		return raw
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return raw
	}
	return encoded
}
