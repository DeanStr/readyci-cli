package main

import (
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/config"
)

func TestDetectedProjectSignalsCannotEscapeYAMLComments(t *testing.T) {
	signal := "repo\nchecks:\n  injected:\n    command: false\rproject_id: injected\x00"
	template := renderDetectedProjectTemplate("fixture", "ubuntu-24.04-ci", "strict", []detectedCheck{{Name: "test", Command: "true"}}, nil, []string{signal}, nil)
	cfg, err := config.ParseProjectConfig([]byte(template), "imported")
	if err != nil || cfg.ProjectID != "fixture" || len(cfg.Checks) != 1 || cfg.Checks["test"].Command != "true" {
		t.Fatalf("signal escaped a comment: cfg=%+v err=%v\n%s", cfg, err, template)
	}
}
