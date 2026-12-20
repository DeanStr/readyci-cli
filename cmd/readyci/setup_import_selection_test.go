package main

import (
	"strings"
	"testing"
)

func setupDetectedTemplate(root, projectID string, options setupOptions) (string, error) {
	proposal, err := setupDetectedProposal(root, projectID, options)
	return proposal.template, err
}

func explicitTestTemplate(root, id string) (string, error) {
	report, err := proposeSetupConfig(root, "fixture", setupOptions{Detect: true, Profile: "remote-ci", ImportCandidate: id})
	return report.ProposedConfig, err
}

func setupImportSelectionCandidates() []repoImportCandidate {
	parent := "github-actions:.github/workflows/tests.yml:test"
	return []repoImportCandidate{
		{ID: parent, Source: "github-actions", Name: "test", Command: "go test ./...", Unsupported: []string{"matrix strategy requires explicit Ready CI matrix configuration"}},
		{ID: parent + ":matrix:linux", ParentJobID: parent, Source: "github-actions", Name: "test", Command: "go test ./...", Matrix: map[string]string{"os": "ubuntu-latest", "go": "1.27"}},
		{ID: parent + ":matrix:windows", ParentJobID: parent, Source: "github-actions", Name: "test", Command: "go test ./...", Matrix: map[string]string{"os": "windows-latest", "go": "1.27"}, Unsupported: []string{"non-Ubuntu runner requires explicit configuration"}},
		{ID: "github-actions:.github/workflows/tests.yml:integration", Source: "github-actions", Name: "integration", Command: "go test -tags=integration ./...", Unsupported: []string{"service topology requires explicit Ready CI services configuration"}},
	}
}

func TestSetupImportRequiresConcreteID(t *testing.T) {
	candidates := setupImportSelectionCandidates()
	for _, tc := range []struct{ id, want string }{
		{"", "unknown import candidate"}, {"1", "unknown import candidate"},
		{candidates[0].ID, "matrix strategy"}, {candidates[2].ID, "non-Ubuntu runner"},
		{candidates[3].ID, "service topology"},
	} {
		if selected, err := selectSetupImport(tc.id, candidates); err == nil || selected != nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("id=%q selected=%v err=%v", tc.id, selected, err)
		}
	}
	selected, err := selectSetupImport(candidates[1].ID, candidates)
	if err != nil || selected.ID != candidates[1].ID {
		t.Fatalf("selected=%v err=%v", selected, err)
	}
	scope := selectedSetupImportScope(*selected, candidates)
	if len(scope.Omitted) != 2 || scope.Omitted[0].ID != candidates[2].ID || scope.Omitted[1].ID != candidates[3].ID {
		t.Fatalf("omitted=%+v", scope.Omitted)
	}
}
