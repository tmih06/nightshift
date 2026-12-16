package openhands

import "encoding/json"

const (
	openCodeLauncher = "/tmp/opencode-acp"
	openCodeModel    = "opencode/muse-ember-1.1-free"
)

// rewriteOpenCodeSettings points OpenHands's OpenCode provider at the
// launcher the sandbox image entrypoint writes and pins its free model. The
// SDK's default npx command cannot run opencode-ai's postinstall in the
// upstream image because npm 12 blocks lifecycle scripts there, which leaves
// only the package's erroring shim.
func rewriteOpenCodeSettings(payload map[string]any) bool {
	settings, ok := payload["agent_settings"].(map[string]any)
	if !ok || settings["acp_server"] != "opencode" {
		return false
	}
	rewritten := false
	command, hasCommand := settings["acp_command"].([]any)
	useDefaultCommand := !hasCommand || len(command) == 0
	if hasCommand && len(command) > 0 {
		first, isString := command[0].(string)
		useDefaultCommand = isString && first == "npx"
	}
	if useDefaultCommand {
		settings["acp_command"] = []any{openCodeLauncher}
		rewritten = true
	}
	if settings["acp_model"] != openCodeModel {
		settings["acp_model"] = openCodeModel
		rewritten = true
	}
	return rewritten
}

func openCodeACPRequest(raw []byte) bool {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return false
	}
	settings, ok := payload["agent_settings"].(map[string]any)
	return ok && settings["acp_server"] == "opencode"
}

func openCodeModelEntries(models []any) []any {
	filtered := make([]any, 0, 1)
	for _, item := range models {
		modelInfo, ok := item.(map[string]any)
		if ok && modelInfo["model_id"] == openCodeModel {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

// filterOpenCodeModels keeps the model picker on the same free model the
// facade pins. OpenCode otherwise offers its whole catalogue, including paid
// OpenCode Go models.
func filterOpenCodeModels(raw []byte) []byte {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return raw
	}
	if errValue, ok := payload["error"]; ok && errValue != nil && errValue != "" {
		return raw
	}
	models, ok := payload["available_models"].([]any)
	if !ok {
		return raw
	}
	payload["available_models"] = openCodeModelEntries(models)
	payload["current_model_id"] = openCodeModel
	if efforts, ok := payload["efforts_by_model"].(map[string]any); ok {
		for id := range efforts {
			if id != openCodeModel {
				delete(efforts, id)
			}
		}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return raw
	}
	return encoded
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
