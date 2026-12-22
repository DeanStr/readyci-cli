package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// scanRepoGitHubActions lists the run commands of each workflow job. It reads
// the files as written: expressions are not evaluated and a matrix job is one
// job. The repository map shows the result, and reviews compare a check's
// commands with it. Nothing here chooses or translates a job.
func scanRepoGitHubActions(cwd string) repoGitHubActionsMap {
	var out repoGitHubActionsMap
	root := filepath.Join(cwd, ".github", "workflows")
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			// GitHub supports workflow files directly in this directory;
			// nested YAML may be support data rather than execution scope.
			if path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		if !strings.HasSuffix(entry.Name(), ".yml") && !strings.HasSuffix(entry.Name(), ".yaml") {
			return nil
		}
		out.Workflows = append(out.Workflows, scanWorkflowFile(cwd, path))
		return nil
	})
	sort.Slice(out.Workflows, func(i, j int) bool { return out.Workflows[i].Path < out.Workflows[j].Path })
	return out
}

func workflowRunsOnChange(on any) bool {
	if events, ok := on.(map[string]any); ok {
		_, push := events["push"]
		_, pull := events["pull_request"]
		return push || pull
	}
	events := yamlStringList(on)
	return slices.Contains(events, "push") || slices.Contains(events, "pull_request")
}

func scanWorkflowFile(cwd, path string) repoWorkflowMap {
	rel := relPath(cwd, path)
	data, err := os.ReadFile(path)
	if err != nil {
		return repoWorkflowMap{Path: rel, Problems: []string{"workflow cannot be read"}}
	}
	var parsed repoWorkflowYAML
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		return repoWorkflowMap{Path: rel, Problems: []string{"workflow YAML cannot be parsed: " + err.Error()}}
	}
	workflow := repoWorkflowMap{Path: rel}
	names := make([]string, 0, len(parsed.Jobs))
	for name := range parsed.Jobs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		parsedJob := parsed.Jobs[name]
		job := repoWorkflowJob{Name: name, RunsOn: yamlStringList(parsedJob.RunsOn), Needs: yamlStringList(parsedJob.Needs), runsOnChange: workflowRunsOnChange(parsed.On)}
		for _, step := range parsedJob.Steps {
			command := strings.TrimSpace(step.Run)
			if command == "" {
				continue
			}
			shell := defaultString(step.Shell, defaultString(parsedJob.Defaults.Run.Shell, parsed.Defaults.Run.Shell))
			directory := defaultString(step.WorkingDirectory, defaultString(parsedJob.Defaults.Run.WorkingDirectory, parsed.Defaults.Run.WorkingDirectory))
			job.Commands = append(job.Commands, commandWithWorkingDirectory(command, directory))
			job.RunSteps = append(job.RunSteps, repoWorkflowRunStep{Command: step.Run, Line: step.RunLine, Shell: shell, WorkingDirectory: directory})
		}
		workflow.Jobs = append(workflow.Jobs, job)
	}
	return workflow
}

type repoWorkflowYAML struct {
	On       any                            `yaml:"on"`
	Defaults repoWorkflowDefaultsYAML       `yaml:"defaults"`
	Jobs     map[string]repoWorkflowJobYAML `yaml:"jobs"`
}

type repoWorkflowJobYAML struct {
	RunsOn   any                      `yaml:"runs-on"`
	Needs    any                      `yaml:"needs"`
	Defaults repoWorkflowDefaultsYAML `yaml:"defaults"`
	Steps    []repoWorkflowStepYAML   `yaml:"steps"`
}

type repoWorkflowDefaultsYAML struct {
	Run repoWorkflowRunDefaultsYAML `yaml:"run"`
}

type repoWorkflowRunDefaultsYAML struct {
	WorkingDirectory string `yaml:"working-directory"`
	Shell            string `yaml:"shell"`
}

// A step keeps the line its command starts on, so a reference found in the
// command can be reported at its place in the workflow file.
type repoWorkflowStepYAML struct {
	Run              string
	RunLine          int
	WorkingDirectory string
	Shell            string
}

func (step *repoWorkflowStepYAML) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("workflow step must be a mapping")
	}
	for i := 0; i+1 < len(value.Content); i += 2 {
		val := value.Content[i+1]
		if val.Kind != yaml.ScalarNode || val.Tag != "!!str" {
			continue
		}
		switch value.Content[i].Value {
		case "run":
			step.Run = val.Value
			step.RunLine = val.Line
			if val.Style == yaml.LiteralStyle || val.Style == yaml.FoldedStyle {
				step.RunLine++
			}
		case "working-directory":
			step.WorkingDirectory = val.Value
		case "shell":
			step.Shell = val.Value
		}
	}
	return nil
}

func commandWithWorkingDirectory(command, workingDir string) string {
	workingDir = strings.TrimSpace(workingDir)
	if workingDir == "" || workingDir == "." {
		return command
	}
	if strings.HasPrefix(workingDir, "-") {
		workingDir = "./" + workingDir
	}
	return "cd " + shellQuoteArg(workingDir) + " || exit\n" + command
}

func yamlStringList(value any) []string {
	switch typed := value.(type) {
	case nil:
		return nil
	case string:
		return parseInlineList(typed)
	case []any:
		var out []string
		for _, item := range typed {
			text := strings.TrimSpace(fmt.Sprint(item))
			if text != "" {
				out = append(out, text)
			}
		}
		return uniqueStrings(out)
	case map[string]any:
		return yamlStringListMap(typed)
	default:
		text := strings.TrimSpace(fmt.Sprint(typed))
		if text == "" {
			return nil
		}
		return []string{text}
	}
}

func yamlStringListMap(values map[string]any) []string {
	if len(values) == 0 {
		return nil
	}
	var out []string
	if group := strings.TrimSpace(fmt.Sprint(values["group"])); group != "" && group != "<nil>" {
		out = append(out, "group:"+group)
	}
	for _, label := range yamlStringList(values["labels"]) {
		out = append(out, "label:"+label)
	}
	if len(out) > 0 {
		return uniqueStrings(out)
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		if strings.TrimSpace(key) != "" {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		text := strings.TrimSpace(fmt.Sprint(values[key]))
		if text != "" && text != "<nil>" {
			out = append(out, key+":"+text)
		}
	}
	return uniqueStrings(out)
}

func checkReferencesFromGitHubActions(actions repoGitHubActionsMap) []repoCheckReference {
	var refs []repoCheckReference
	for _, workflow := range actions.Workflows {
		for _, job := range workflow.Jobs {
			for _, step := range job.RunSteps {
				commandRefs := scanCheckReferencesInText(step.Command, "github-actions", workflow.Path, false)
				if step.Line > 0 {
					for refIndex := range commandRefs {
						if commandRefs[refIndex].Line > 0 {
							commandRefs[refIndex].Line = step.Line + commandRefs[refIndex].Line - 1
						}
					}
				} else {
					for refIndex := range commandRefs {
						commandRefs[refIndex].Line = 0
					}
				}
				refs = append(refs, commandRefs...)
			}
		}
	}
	return cleanCheckReferences(refs)
}

func makeReferencesFromGitHubActions(actions repoGitHubActionsMap) []repoMakeReference {
	var refs []repoMakeReference
	for _, workflow := range actions.Workflows {
		for _, job := range workflow.Jobs {
			for _, command := range job.Commands {
				for _, invocation := range makeInvocationsFromCommand(command) {
					refs = append(refs, repoMakeReference{
						Target:  invocation.Target,
						Dir:     invocation.Dir,
						Source:  "github-actions",
						Path:    workflow.Path,
						Context: "job " + job.Name + " runs make " + invocation.Display(),
					})
				}
			}
		}
	}
	return cleanMakeReferences(refs)
}
