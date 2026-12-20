package main

import (
	"fmt"
	"strings"
)

// The help screens, gh-shaped: a usage line, the commands with one-line
// descriptions, and examples. Headings and command names are bold on a
// terminal (see bold in shell.go); piped output stays plain.

// helpRow is one aligned "name   description" line of a help screen.
func helpRow(b *strings.Builder, name, desc string) {
	helpRowW(b, name, 12, desc)
}

func helpRowW(b *strings.Builder, name string, w int, desc string) {
	b.WriteString("  " + bold(padRight(name, w)) + " " + desc + "\n")
}

func printTopHelp() error { return printOut(topHelpText()) }

func topHelpText() string {
	var b strings.Builder
	b.WriteString(bold("nsh") + " — the Nightshift terminal\n\n")
	b.WriteString(bold("Usage:") + "\n")
	b.WriteString("  nsh [flags]                 Open the dashboard\n")
	b.WriteString("  nsh <command> [flags]       Run a command\n\n")
	b.WriteString(dim("With no -api, nsh bootstraps the local kind cluster (token + port-forward).") + "\n\n")
	b.WriteString(bold("Commands:") + "\n")
	helpRow(&b, "sbx", "Sandboxes, Codespace-style: new, ls, ssh, stop")
	helpRow(&b, "workers", "Lead and worker orchestration")
	helpRow(&b, "roles", "Worker role mappings")
	helpRow(&b, "shell", "Alias for sbx new")
	helpRow(&b, "help", "Show help for a command")
	b.WriteString("\n" + bold("Flags:") + "\n")
	helpRowW(&b, "-api string", 15, "services address (env NIGHTSHIFT_API)")
	helpRowW(&b, "-token string", 15, "bearer token (env NIGHTSHIFT_TOKEN)")
	helpRowW(&b, "-once", 15, "print one dashboard frame and exit")
	helpRowW(&b, "-pr string", 15, "open on a pull request (owner/repo#123 or URL)")
	helpRowW(&b, "-repos", 15, "open on the GitHub Repo view")
	b.WriteString("\n" + bold("Environment:") + "\n")
	helpRowW(&b, "NIGHTSHIFT_CONTEXT", 20, "cluster to bootstrap from (default kind-agent-sandbox)")
	helpRowW(&b, "PORT", 20, "local API port when bootstrapping (default 7777)")
	helpRowW(&b, "NO_COLOR", 20, "turn off styling")
	b.WriteString("\n" + bold("Examples:") + "\n")
	b.WriteString("  nsh\n")
	b.WriteString("  nsh sbx new owner/repo\n")
	b.WriteString("  nsh workers list\n")
	return b.String()
}

// printHelpTopic is `nsh help [topic...]`.
func printHelpTopic(topics []string) error {
	if len(topics) == 0 {
		return printTopHelp()
	}
	switch topics[0] {
	case "sbx":
		return printSBXTopic(topics[1:])
	case "workers":
		return printOut(workersHelpText())
	case "roles":
		return printOut(rolesHelpText())
	case "shell":
		return printSBXNewHelp()
	}
	return fmt.Errorf("unknown help topic %q\nRun 'nsh --help' for the list of commands", strings.Join(topics, " "))
}

func printSBXTopic(topics []string) error {
	if len(topics) == 0 {
		return printSBXHelp()
	}
	switch topics[0] {
	case "new":
		return printSBXNewHelp()
	case "ls":
		return printOut(sbxListHelpText())
	case cmdSSH, "attach":
		return printOut(sbxAttachHelpText())
	case cmdStop:
		return printOut(sbxStopHelpText())
	}
	return fmt.Errorf("unknown help topic %q\nRun 'nsh sbx --help' for the list of commands", "sbx "+strings.Join(topics, " "))
}

func printSBXHelp() error { return printOut(sbxHelpText()) }

func sbxHelpText() string {
	var b strings.Builder
	b.WriteString(bold("sbx") + " — sandboxes, Codespace-style\n\n")
	b.WriteString(bold("Usage:") + "\n")
	b.WriteString("  nsh sbx <command> [flags]\n\n")
	b.WriteString(bold("Commands:") + "\n")
	helpRow(&b, "new", "Create a sandbox and attach its shell")
	helpRow(&b, "ls", "List sandboxes across providers")
	helpRow(&b, cmdSSH, "SSH to a sandbox (alias: attach)")
	helpRow(&b, cmdStop, "Stop a sandbox")
	b.WriteString("\n" + bold("Examples:") + "\n")
	b.WriteString("  nsh sbx new\n")
	b.WriteString("  nsh sbx new owner/repo --branch feat/x\n")
	b.WriteString("  nsh sbx ssh snapshot-pool-xxxxx\n")
	b.WriteString("  nsh sbx stop snapshot-pool-xxxxx --destroy-volume\n\n")
	b.WriteString(dim("Run 'nsh sbx <command> --help' for flags and keys.") + "\n")
	return b.String()
}

func printSBXNewHelp() error { return printOut(sbxNewHelpText()) }

func sbxNewHelpText() string {
	var b strings.Builder
	b.WriteString(bold("Usage:") + " nsh sbx new [flags] [OWNER/REPO]\n\n")
	b.WriteString("Pick a sandbox provider, then create and enter its shell. Local\n")
	b.WriteString("claims a warm Kubernetes sandbox or checks a repository out on its\n")
	b.WriteString("own volume. GitHub Codespaces appears when the active gh login can\n")
	b.WriteString("manage codespaces; Nightshift chooses the repository default branch,\n")
	b.WriteString("first available machine, repository devcontainer, and default\n")
	b.WriteString("permissions unless a flag overrides them, then gh opens SSH.\n\n")
	b.WriteString(bold("Flags:") + "\n")
	helpRowW(&b, "--provider string", 22, "provider ID (default: ask)")
	helpRowW(&b, "--branch string", 22, "branch to check out (repository only)")
	helpRowW(&b, "--destroy-on-exit", 22, "destroy the sandbox when the session ends")
	helpRowW(&b, "--keep", 22, "leave the sandbox running (the default)")
	helpRowW(&b, "--api, --token", 22, "Local services address and token")
	for _, p := range newSandboxProviderRegistry(&workerOptions{}).Catalogue() {
		flags := p.CreateFlags()
		if len(flags) == 0 {
			continue
		}
		b.WriteString("\n" + bold(p.Descriptor().Name+" flags:") + "\n")
		for _, spec := range flags {
			name := "--" + spec.Name
			if !spec.Bool {
				name += " string"
			}
			usage := spec.Usage
			if spec.Default != "" {
				usage += fmt.Sprintf(" (default %q)", spec.Default)
			}
			helpRowW(&b, name, 28, usage)
		}
	}
	b.WriteString("\n" + bold("Keys (inside a Local shell):") + "\n")
	b.WriteString("  ctrl+b c        new window        ctrl+b x    close window\n")
	b.WriteString("  ctrl+b n/p      next/prev tab     ctrl+b z    zoom\n")
	b.WriteString("  ctrl+b 1-9      jump to a tab     ctrl+b q    detach\n")
	return b.String()
}

func sbxListHelpText() string {
	return bold("Usage:") + " nsh sbx ls [--provider PROVIDER]\n\n" +
		"List sandboxes across every provider Nightshift can reach. The\n" +
		"provider, name, template/machine, state, and target are shown;\n" +
		"names here are what ssh and stop take.\n"
}

func sbxAttachHelpText() string {
	return bold("Usage:") + " nsh sbx ssh [SANDBOX] [--provider PROVIDER]\n\n" +
		"Reattach to a sandbox through the provider that owns it. Local\n" +
		"opens its Herdr windows; GitHub Codespaces opens gh's SSH session.\n"
}

func sbxStopHelpText() string {
	return bold("Usage:") + " nsh sbx stop [SANDBOX] [--provider PROVIDER] [--destroy-volume]\n\n" +
		"Stop a sandbox through the provider that owns it. Local accepts\n" +
		"a pod or claim name and keeps its volume unless --destroy-volume\n" +
		"is given. Codespaces are stopped, not deleted.\n"
}

func workersHelpText() string {
	var b strings.Builder
	b.WriteString(bold("Usage:") + " nsh workers <command> [flags]\n\n")
	b.WriteString(bold("Commands:") + "\n")
	helpRow(&b, "spawn", "Start a resident worker")
	helpRow(&b, "message", "Send a worker a message")
	helpRow(&b, "wait", "Wait for a worker to settle")
	helpRow(&b, "get", "Show a worker's summary, transcript, or diff")
	helpRow(&b, "list", "List a lead's workers")
	helpRow(&b, cmdStop, "Stop a worker")
	helpRow(&b, "token", "Mint a lead's scoped token")
	return b.String()
}

func rolesHelpText() string {
	return bold("Usage:") + " nsh roles <list|set|remove> [flags]\n\n" +
		"Worker role mappings: which agent, model, and effort a\n" +
		"role a lead names runs on. See the Roles tab in the\n" +
		"dashboard to edit them interactively.\n"
}
