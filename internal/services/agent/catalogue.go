package agent

import v1 "github.com/tmih06/nightshift/api/v1"

// Names and notes the catalogue repeats.
const (
	labelDefault        = "default"
	noteAnthropic       = "anthropic"
	noteOpenAI          = "openai"
	modelClaudeSonnetPi = "anthropic/claude-sonnet"
	modelCodexOpenAI    = "openai/gpt-5.3-codex"
	modelGemini         = "google/gemini-2.5-pro"
	nameCodex           = "codex"
	nameOpencode        = "opencode"
	nameDevin           = "devin"
	nameAgy             = "agy"
	shortSonnet         = "sonnet"
	shortOpus           = "opus"
)

// DefaultWorker is the worker agent a request that names none gets.
// TestTheDefaultWorkerIsAWorker keeps it one.
const DefaultWorker = "devin"

// model is a model offered under its own ID.
func model(id, note string) v1.HarnessModel { return v1.HarnessModel{ID: id, Label: id, Note: note} }

// short is a model the CLI resolves by family name to its latest version.
func short(id, family string) v1.HarnessModel {
	return v1.HarnessModel{ID: id, Label: id, Note: "latest " + family}
}

// catalogue is every agent. Match takes the first that names a sandbox, so an
// agent whose words another's could contain comes first, and the short
// tokens come last.
func catalogue() []Agent {
	return []Agent{claudeCode(), codex(), opencode(), devin(), agy(), pi()}
}

func claudeCode() Agent {
	return Agent{
		Name: "claude-code", Label: "Claude Code", Command: "claude",
		Contains: []string{"claude"},
		Task:     `claude --dangerously-skip-permissions%s --print -- "$p"`,
		Models:   []v1.HarnessModel{short(shortSonnet, "Sonnet"), short(shortOpus, "Opus"), short("haiku", "Haiku")},
	}
}

func codex() Agent {
	return Agent{
		Name: nameCodex, Label: "Codex", Command: nameCodex,
		Contains: []string{nameCodex},
		Task:     `codex exec --dangerously-bypass-approvals-and-sandbox%s -- "$p"`,
		Models: []v1.HarnessModel{
			model("gpt-5.3-codex", "coding"), model("gpt-5.2-codex", "coding"),
			model("gpt-5.5", "general"), model("gpt-5.2", "general"),
		},
	}
}

func opencode() Agent {
	return Agent{
		Name: nameOpencode, Label: "OpenCode", Command: nameOpencode,
		Contains: []string{nameOpencode},
		Task:     `opencode run --auto%s -- "$p"`,
		Models: []v1.HarnessModel{
			model("opencode/beam-free", "free"), model("opencode/big-pickle", "free"),
			model("opencode/deepseek-v4.1-flash-free", "free"),
			model("opencode/flint-40b-free", "free"), model("opencode/glm-5.3-flash-free", "free"),
			model("opencode/hy4-flash-free", "free"), model("opencode/iceman-free", "free"),
			model("opencode/inkling-2-small-free", "free"),
			model("opencode/longcat-2.5-free", "free"), model("opencode/mimo-v2.6-flash-free", "free"),
			model("opencode/nemotron-3.5-lightning-free", "free"),
			model("opencode/nemotron-3.5-super-vl-free", "free"),
		},
	}
}

// devin is Cognition's Devin CLI. Its family names always resolve to the
// newest model in the family.
func devin() Agent {
	return Agent{
		Name: nameDevin, Label: "Devin", Command: nameDevin,
		Contains: []string{nameDevin},
		// --print cannot ask whether to trust the workspace, so it skips it.
		Task: `devin --permission-mode dangerous --respect-workspace-trust=false%s --print -- "$p"`,
		// Devin speaks ACP, so the generic ACP worker hosts it (acpworker).
		Worker: &Worker{Program: "nightshift-acp-worker", Args: []string{"--agent", nameDevin}},
		Models: []v1.HarnessModel{
			short("swe", "SWE"), short(shortOpus, "Opus"), short(shortSonnet, "Sonnet"),
			short("gpt", "GPT"), short(nameCodex, "Codex"), short("gemini", "Gemini"),
		},
	}
}

func agy() Agent {
	return Agent{
		Name: nameAgy, Label: "Antigravity", Command: nameAgy,
		Tokens: []string{nameAgy},
		Task:   `agy --dangerously-skip-permissions%s --print="$p"`,
		Models: []v1.HarnessModel{
			model("gemini-3.8-flash-high", "gemini"), model("gemini-3.8-flash-medium", "gemini"),
			model("claude-sonnet-4-6", noteAnthropic), model("claude-opus-4-6-thinking", noteAnthropic),
			model("gpt-oss-120b-medium", noteOpenAI),
		},
	}
}

func pi() Agent {
	return Agent{
		Name: "pi", Label: "Pi", Command: "pi",
		Tokens: []string{"pi"},
		Task:   `pi%s --print -- "$p"`,
		Models: []v1.HarnessModel{
			model(modelClaudeSonnetPi, noteAnthropic), model("anthropic/claude-opus", noteAnthropic),
			model(modelCodexOpenAI, noteOpenAI), model(modelGemini, "google"),
		},
	}
}
