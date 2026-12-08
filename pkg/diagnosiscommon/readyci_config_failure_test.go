package diagnosiscommon

import "testing"

func TestReadyCIConfigFailureText(t *testing.T) {
	for _, test := range []struct {
		name    string
		command string
		output  string
		want    bool
	}{
		{name: "configuration error names the file as its source", command: "make check", output: "/workspace/.readyci.yml: checks.test.command is required\n", want: true},
		{name: "wrapped CLI requires a remote project", command: "make check", output: "readyci: project id is required for a non-local ready ci api; set project in .readyci.yml, readyci_project_id, or --project\nmake: *** [check] error 2\n", want: true},
		{name: "repository mentions the project setting", command: "make lint", output: "set project in .readyci.yml, readyci_project_id, or --project\n"},
		{name: "decoder error under a ready ci command", command: "readyci config validate", output: "yaml: unmarshal errors:\n  line 4: field unknown not found\n", want: true},
		{name: "cli reports a missing configuration", command: "make check", output: "readyci: no .readyci.yml found\n", want: true},
		{name: "cli reports neither spelling", command: "readyci project policy", output: "readyci: no .readyci.yml or .readyci.yaml found\n", want: true},
		{name: "setup cannot run without configured checks", command: "readyci setup --run", output: "readyci: configuration required: add the repository's documented test command to .readyci.yml before running setup\n", want: true},
		{name: "cli needs the file for a flag", command: "readyci sync --dry-run --check test", output: "readyci: --check requires .readyci.yml\n", want: true},
		{name: "cli needs the file in this directory", command: "readyci check", output: "readyci: --trusted-secret-check requires .readyci.yml in the current directory\n", want: true},
		{name: "cli error behind a script prefix", command: "pnpm check", output: ". check: readyci: no .readyci.yml found\n", want: true},
		{name: "structured missing config", output: `script started
{
  "schema_version": "readyci.cli.v1",
  "command": "config explain",
  "ok": false,
  "error": {"classification": "config_invalid", "message": "no .readyci.yml found"}
}
script exited 2`, want: true},
		{name: "envelope quoted as a nested log value", output: `{"messages":[
{"schema_version":"readyci.cli.v1","ok":false,"error":{"classification":"config_invalid"}}
]}`},
		{name: "malformed log before an independent CLI envelope", output: `{"other":
not json
{"schema_version":"readyci.cli.v1","ok":false,"error":{"classification":"config_invalid"}}`, want: true},
		{name: "an invalid prefix followed immediately by the CLI", output: `{
{"ok":false,"error":{"classification":"config_invalid"},"schema_version":"readyci.cli.v1"}`, want: true},
		{name: "unrelated structured error", output: `{"ok":false,"error":{"classification":"config_invalid","message":"no .readyci.yml found"}}`},
		{name: "successful structured response", output: `{"schema_version":"readyci.cli.v1","ok":true,"error":{"classification":"config_invalid"}}`},
		// The CLI ran with inferred checks; whatever failed afterwards is not a configuration error.
		{name: "cli notice that it inferred checks", command: "readyci check", output: "readyci: no .readyci.yml found; inferred 2 check(s): test, lint\nFAIL\n"},
		{name: "doctor check needs config", command: "readyci doctor --check suite", output: "  fail: --check requires .readyci.yml or .readyci.yaml", want: true},
		{name: "wrapped doctor report", command: "make verify", output: "doctor: readyci\ncheck:\n  fail: --check requires .readyci.yml or .readyci.yaml", want: true},
		{name: "doctor config warning", command: "readyci doctor", output: "doctor: readyci\n  warn: no .readyci.yml found; defaults will be used"},
		{name: "unrelated tool", command: "make verify", output: "  fail: --check requires .readyci.yml or .readyci.yaml"},
		{name: "prettier lists the file", command: "pnpm test", output: ". test:format$ prettier . --list-different\n. test:format: .readyci.yml\n. test:format: Failed\n"},
		{name: "prettier check warns about the file", command: "npm run format:check", output: "[warn] .readyci.yml\n[warn] Code style issues found in the above file. Run Prettier with --write to fix.\n"},
		{name: "yamllint reports a position in the file", command: "yamllint -f parsable .", output: "./.readyci.yaml:12:3: [error] wrong indentation: expected 4 but found 2 (indentation)\n"},
		{name: "a script named after the cli lists the file", command: "pnpm run readyci", output: ". readyci: .readyci.yml\n"},
		{name: "another yaml file's position", command: "make lint", output: "config/app.yaml:3:1: error\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := ReadyCIConfigFailureText(test.command, test.output); got != test.want {
				t.Fatalf("ReadyCIConfigFailureText = %v, want %v", got, test.want)
			}
		})
	}
}
