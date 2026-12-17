package main

import (
	_ "embed"
	"strings"
)

func readyCISlashCommandsSnippet() string {
	return `## Ready CI Slash Commands

If the agent host supports slash commands, use these names as command
templates. If it does not, run the shell commands directly. Keep ` + "`TASK_ID`" + `
stable, set ` + "`SESSION_KEY`" + ` to a fresh value after each edit, and set
` + "`PREVIOUS_SESSION_ID`" + ` to the last session ID (or empty for the first session).

- ` + "`/readyci-plan`" + `: ` + "`readyci agent plan --json --intent edit-loop`" + `
- ` + "`/readyci-verify`" + `: ` + "`readyci verify --json --progress=status --intent edit-loop --task-id \"$TASK_ID\" --idempotency-key \"$SESSION_KEY\" --predecessor \"$PREVIOUS_SESSION_ID\"`" + `
- ` + "`/readyci-final`" + `: ` + "`readyci verify --json --progress=status --intent final-handoff --task-id \"$TASK_ID\" --idempotency-key \"$SESSION_KEY\" --predecessor \"$PREVIOUS_SESSION_ID\"`" + `
- ` + "`/readyci-explain RUN_ID`" + `: ` + "`readyci agent explain --json RUN_ID`" + `
- ` + "`/readyci-fixtures RUN_ID PATHS`" + `: run ` + "`readyci agent artifacts plan --json RUN_ID --paths PATHS`" + `, preview with ` + "`readyci agent artifacts apply --json RUN_ID --paths PATHS`" + `, then add ` + "`--confirm`" + ` only after paths are expected.`
}

//go:embed agent_instructions/protocol.md
var readyCIProtocol string

//go:embed agent_instructions/setup.md
var readyCISetupReference string

//go:embed agent_instructions/advanced.md
var readyCIAdvancedReference string

func readyCIAgentSkill() string {
	return `---
name: readyci-verify
description: Set up Ready CI for a repository, verify code changes remotely, or diagnose a Ready CI run. Use for Ready CI onboarding and verification requests.
---

# Ready CI

` + readyCIProtocol + `
For configuration examples or runtime issues, read [setup](references/setup.md).
For retries, session continuity or fixture updates, read [advanced commands](references/advanced.md).
`
}

// Instruction-only hosts do not install the skill's supporting files.
func readyCIInstructionBlock(heading string) string {
	body := readyCIProtocol + "\n" + strings.TrimPrefix(readyCIAdvancedReference, "# Sessions and generated files\n\n")
	return agentInstructionsStart + "\n## " + heading + "\n\n" + strings.ReplaceAll(body, "\n## ", "\n### ") + agentInstructionsEnd + "\n"
}

func readyCIAgentsSnippet() string {
	return readyCIInstructionBlock("Ready CI verification")
}

func readyCICodexSnippet() string {
	return readyCIInstructionBlock("Ready CI Verification")
}

func readyCIGenericShellSnippet() string {
	return readyCIInstructionBlock("Ready CI Shell Contract")
}
