package preflightapi

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func validVerificationRequest() CreateVerificationSessionRequest {
	return CreateVerificationSessionRequest{
		ProjectID: "project", IdempotencyKey: "task-1",
		Recipe:   VerificationRecipe{SchemaVersion: VerificationRecipeSchemaVersion, Rerunnable: true, ChangeMode: "working", Source: &VerificationSourceRecipe{IncludeUntracked: true, UseProjectIgnore: true}},
		Snapshot: VerificationSnapshot{Digest: "sha256:" + strings.Repeat("a", 64), ChangeMode: "working", ChangedFiles: []string{"a.go"}},
		Coverage: VerificationCoverage{MatchedFiles: []string{"a.go"}},
		Plan:     VerificationPlan{Nodes: []VerificationNodePlan{{ID: "test", Name: "test", Kind: "check", Required: true, Retry: VerificationRetryPolicy{MaxAttempts: 2}, Run: CreateRunRequest{Command: "go test ./..."}}}},
	}
}

func TestLiteralRecipeOptionsMustMatchThePlan(t *testing.T) {
	req := validVerificationRequest()
	req.Recipe.Purpose, req.Recipe.Command = ExecutionPurpose, "make test"
	req.Recipe.LiteralRunOptions = &LiteralRunOptions{Runtime: &LiteralRuntimeOptions{}, CachePaths: []string{"explicit"}, KeepFailed: true}
	source := &RunCommandSource{Command: req.Recipe.Command, CachePaths: []string{"default", "explicit"}, KeepFailed: true}
	req.Plan.Nodes[0].Retry.MaxAttempts = 1
	req.Plan.Nodes[0].Run.ArtifactPaths = []string{"./" + FailedWorkspaceArtifactPath}
	req.Plan.Nodes[0].Run.CommandSource = source
	if _, err := NormalizeCreateVerificationSessionRequest(req); err != nil {
		t.Fatal(err)
	}
	for name, alter := range map[string]func(*RunCommandSource){
		"path missing":       func(s *RunCommandSource) { s.CachePaths = []string{"default"} },
		"retention mismatch": func(s *RunCommandSource) { s.KeepFailed = false },
		"setup":              func(s *RunCommandSource) { s.Prepare = []string{"make setup"} },
		"teardown":           func(s *RunCommandSource) { s.Post = []string{"make teardown"} },
		"cleanup":            func(s *RunCommandSource) { s.Always = []string{"make clean"} },
		"environment":        func(s *RunCommandSource) { s.Env = map[string]string{"MODE": "test"} },
	} {
		t.Run(name, func(t *testing.T) {
			modified := CloneRunCommandSource(source)
			alter(modified)
			req.Plan.Nodes[0].Run.CommandSource = modified
			if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil {
				t.Fatal("accepted explicit rerun options that cannot reproduce the sealed node")
			}
		})
	}
}

func TestLiteralReplayRejectsGeneratedInputAndMissingRetainedArtifact(t *testing.T) {
	req := validVerificationRequest()
	node := &req.Plan.Nodes[0]
	node.Retry.MaxAttempts = 1
	node.Run.Command = "generated script"
	node.Run.CommandSource = &RunCommandSource{Command: "authored input", KeepFailed: true}
	node.Run.ArtifactPaths = []string{FailedWorkspaceArtifactPath}
	req.Recipe.Purpose, req.Recipe.Command = ExecutionPurpose, node.Run.Command
	req.Recipe.LiteralRunOptions = &LiteralRunOptions{Runtime: &LiteralRuntimeOptions{}, KeepFailed: true}
	if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil {
		t.Error("accepted a rendered script in place of its recorded source")
	}
	req.Recipe.Command = node.Run.CommandSource.Command
	node.Run.ArtifactPaths = []string{"logs/**"}
	if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil {
		t.Error("accepted a rerun that adds a failed-workspace archive")
	}
}

func TestLiteralRerunRejectsConflictingSecretOptIn(t *testing.T) {
	for _, requested := range []bool{true, false} {
		req := validVerificationRequest()
		req.Recipe.Purpose, req.Recipe.Command, req.Recipe.RequestSecrets = ExecutionPurpose, "make test", requested
		req.Recipe.LiteralRunOptions = &LiteralRunOptions{Runtime: &LiteralRuntimeOptions{}}
		other := !requested
		node := &req.Plan.Nodes[0]
		node.Run.Command, node.Run.SecretsRequested = req.Recipe.Command, &other
		if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil || !strings.Contains(err.Error(), "secret request") {
			t.Errorf("recipe request_secrets=%t, sealed request=%t: %v", requested, other, err)
		}
		req.Recipe.LiteralRunOptions = nil
		if _, err := node.LiteralRerunOptions(req.Recipe); err == nil || !strings.Contains(err.Error(), "secret request") {
			t.Errorf("older mismatched literal recipe: %v", err)
		}
	}
}

func TestLiteralReplayRequiresSealedRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name         string
		provided     bool
		retries, max int
	}{
		{"recipe permits extra attempts", true, 2, 1},
		{"implicit retry drops sealed attempts", false, 0, 3},
		{"sealed retry eligibility differs", true, 2, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := validVerificationRequest()
			node := &req.Plan.Nodes[0]
			req.Recipe.Purpose, req.Recipe.Command = ExecutionPurpose, node.Run.Command
			req.Recipe.LiteralRunOptions = &LiteralRunOptions{Runtime: &LiteralRuntimeOptions{}}
			req.Recipe.RetryCount, req.Recipe.RetryProvided = tc.retries, tc.provided
			node.Retry = VerificationRetryPolicy{MaxAttempts: tc.max, RetryableClassifications: []string{ClassificationTimeout}}
			if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil || !strings.Contains(err.Error(), "retry") {
				t.Fatalf("admission accepted inconsistent retry policy: %v", err)
			}
			if _, err := node.LiteralRerunOptions(req.Recipe); err == nil || !strings.Contains(err.Error(), "retry") {
				t.Fatalf("stored plan offered an inconsistent retry: %v", err)
			}
		})
	}
}

func TestLiteralAllowlistStoresOnlyCanonicalHosts(t *testing.T) {
	req := validVerificationRequest()
	node := &req.Plan.Nodes[0]
	node.Retry.MaxAttempts = 1
	hosts := []string{"a.example", "z.example"}
	node.Run.NetworkMode, node.Run.NetworkAllowlist = "allowlist", hosts
	req.Recipe.Purpose, req.Recipe.Command = ExecutionPurpose, node.Run.Command
	raw := []string{"https://Z.example/path?view=short", "https://discarded-user@A.example", "Z.example"}
	runtime := &LiteralRuntimeOptions{NetworkAllowlist: &raw}
	req.Recipe.LiteralRunOptions = &LiteralRunOptions{Runtime: runtime}
	normalized, err := NormalizeCreateVerificationSessionRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*normalized.Recipe.LiteralRunOptions.Runtime.NetworkAllowlist, hosts) {
		t.Error("stored recipe retained the original URL")
	}
	projected, err := node.LiteralRerunOptions(req.Recipe)
	if err != nil || !reflect.DeepEqual(*projected.Runtime.NetworkAllowlist, hosts) {
		t.Fatalf("run detail did not project only canonical hosts: %v", err)
	}
	if !strings.HasPrefix((*runtime.NetworkAllowlist)[0], "https://") {
		t.Error("normalization modified the input recipe")
	}
	runtime.NetworkAllowlist = &hosts
	canonical, err := NormalizeCreateVerificationSessionRequest(req)
	if err != nil || canonical.Recipe.Digest != normalized.Recipe.Digest {
		t.Fatalf("equivalent allowlists produced different recipe digests: %v", err)
	}
	node.Run.NetworkAllowlist, node.Run.NetworkMode = nil, "none"
	empty := []string{}
	runtime.NetworkAllowlist = &empty
	cleared, err := NormalizeCreateVerificationSessionRequest(req)
	if err != nil || cleared.Recipe.LiteralRunOptions.Runtime.NetworkAllowlist == nil || *cleared.Recipe.LiteralRunOptions.Runtime.NetworkAllowlist == nil {
		t.Fatalf("explicitly empty list lost its value: %v", err)
	}
	runtime.NetworkAllowlist = nil
	absent, err := NormalizeCreateVerificationSessionRequest(req)
	if err != nil || absent.Recipe.Digest == cleared.Recipe.Digest {
		t.Fatalf("absent and cleared allowlists have the same identity: %v", err)
	}
}

func TestStandaloneAdmissionRequiresEffectiveRuntime(t *testing.T) {
	req := validVerificationRequest()
	node := &req.Plan.Nodes[0]
	node.Retry.MaxAttempts = 1
	run := &node.Run
	run.Image, run.CacheMode, run.Region, run.RunnerSize = DefaultImage, "cache-only", "us-test", "large"
	run.Docker, run.TimeoutSeconds, run.NetworkMode = true, 75, "allowlist"
	run.NetworkAllowlist = []string{"example.com"}
	run.ConcurrencyGroup, run.ConcurrencyLimit = "build", 2
	req.Recipe.Purpose, req.Recipe.Command = ExecutionPurpose, run.Command
	runtime := LiteralRuntimeOptions{
		Standalone: &StandaloneRunOptions{Image: run.Image, CacheMode: run.CacheMode, ArtifactPaths: []string{}},
		Docker:     &run.Docker, Region: &run.Region, RunnerSize: &run.RunnerSize, TimeoutSeconds: &run.TimeoutSeconds,
		NetworkMode: &run.NetworkMode, NetworkAllowlist: &run.NetworkAllowlist, ConcurrencyGroup: &run.ConcurrencyGroup, ConcurrencyLimit: &run.ConcurrencyLimit,
	}
	req.Recipe.LiteralRunOptions = &LiteralRunOptions{Runtime: &runtime}
	if _, err := NormalizeCreateVerificationSessionRequest(req); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"Docker", "Region", "RunnerSize", "TimeoutSeconds", "NetworkMode", "NetworkAllowlist", "ConcurrencyGroup", "ConcurrencyLimit"} {
		t.Run(field, func(t *testing.T) {
			partial := runtime
			reflect.ValueOf(&partial).Elem().FieldByName(field).SetZero()
			req.Recipe.LiteralRunOptions = &LiteralRunOptions{Runtime: &partial}
			if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil {
				t.Fatalf("admitted standalone recipe without %s", field)
			}
		})
	}
}

func TestLiteralRuntimeOverridesMatchNormalizedEnvironment(t *testing.T) {
	explicit := []string{"a.example", "zzz.example"}
	docker := true
	region := "US-test"
	runtime := LiteralRuntimeOptions{Standalone: &StandaloneRunOptions{Image: "ubuntu-24.04-ci-docker", CacheMode: "cache-only", CacheLaneSizeBytes: 12345, ArtifactPaths: []string{"test-results/**"}}, Docker: &docker, Region: &region, NetworkAllowlist: &explicit}
	run := CreateRunRequest{Image: runtime.Standalone.Image, CacheMode: runtime.Standalone.CacheMode, CacheLaneSizeBytes: runtime.Standalone.CacheLaneSizeBytes, ArtifactPaths: runtime.Standalone.ArtifactPaths, Docker: true, Region: "us-test", NetworkMode: "allowlist", NetworkAllowlist: []string{"a.example", "zzz.example"}}
	run.RunnerSize, run.TimeoutSeconds = "standard", 75
	runtime.RunnerSize, runtime.TimeoutSeconds = &run.RunnerSize, &run.TimeoutSeconds
	runtime.NetworkMode, runtime.ConcurrencyGroup, runtime.ConcurrencyLimit = &run.NetworkMode, &run.ConcurrencyGroup, &run.ConcurrencyLimit
	if err := runtime.validateSealedRun(run); err != nil {
		t.Fatal(err)
	}
	for name, modify := range map[string]func(*CreateRunRequest){
		"artifact paths": func(r *CreateRunRequest) { r.ArtifactPaths = nil },
		"cache size":     func(r *CreateRunRequest) { r.CacheLaneSizeBytes = 0 },
		"cache mode":     func(r *CreateRunRequest) { r.CacheMode = "ephemeral" },
		"image":          func(r *CreateRunRequest) { r.Image = "ubuntu-24.04-ci" },
		"docker":         func(r *CreateRunRequest) { r.Docker = false },
		"region":         func(r *CreateRunRequest) { r.Region = "different" },
		"allowlist":      func(r *CreateRunRequest) { r.NetworkAllowlist = []string{"a.example"} },
	} {
		t.Run(name, func(t *testing.T) {
			wrong := run
			modify(&wrong)
			if err := runtime.validateSealedRun(wrong); err == nil {
				t.Fatal("accepted a conflicting runtime override")
			}
		})
	}
}

func TestLiteralRerunRejectsCheckOnlyRunRequirements(t *testing.T) {
	for name, run := range map[string]CreateRunRequest{
		"service":          {Services: []RunServiceSpec{{Name: "postgres", Type: "postgres"}}},
		"runtime":          {RuntimeRequirements: map[string]string{"node": "24"}},
		"worker selection": {WorkerSelector: map[string]string{"pool": "private"}},
		"steps":            {Steps: []RunStepSpec{{Command: "make prepare"}}},
		"matrix":           {MatrixVariant: "os=linux"},
	} {
		node := VerificationNodePlan{Kind: "check", Required: true, Run: run}
		if _, err := node.LiteralRerunOptions(VerificationRecipe{}); err == nil {
			t.Errorf("%s requirement was dropped", name)
		}
	}
}

func TestLiteralSessionPayloadReusesOnlyItsOwnCommandSource(t *testing.T) {
	req := validVerificationRequest()
	req.Recipe.Purpose, req.Recipe.Command = ExecutionPurpose, "echo original"
	req.Plan.Nodes[0].Run.CommandSource = &RunCommandSource{Command: req.Recipe.Command, KeepFailed: true}
	payload := req.Payload()
	if payload.Recipe.Command != "" || payload.RecipeCommandFromNode != req.Plan.Nodes[0].ID {
		t.Fatal("wire recipe did not reference its source")
	}
	restored, err := payload.Request()
	if err != nil || !reflect.DeepEqual(restored, req) {
		t.Fatalf("request changed during round trip: %v", err)
	}
	for _, alter := range []func(*CreateVerificationSessionPayload){
		func(p *CreateVerificationSessionPayload) { p.Recipe.Command = "conflicting command" },
		func(p *CreateVerificationSessionPayload) { p.RecipeCommandFromNode = "missing" },
		func(p *CreateVerificationSessionPayload) { p.Recipe.Purpose = "" },
		func(p *CreateVerificationSessionPayload) { p.Plan.Nodes[0].Run.CommandAlias = "named" },
	} {
		p := req.Payload()
		alter(&p)
		if _, err := p.Request(); err == nil {
			t.Fatal("accepted invalid command reference")
		}
	}
}

func TestBareLiteralPayloadReferencesExactCommandOnce(t *testing.T) {
	req := validVerificationRequest()
	command := "printf '%s' " + strings.Repeat("x", 660_000)
	req.Recipe.Purpose, req.Recipe.Command = ExecutionPurpose, command
	req.Plan.Nodes[0].Run.Command = command
	payload := req.Payload()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > 1<<20 || payload.RecipeCommandFromNode != req.Plan.Nodes[0].ID {
		t.Fatalf("bare payload size=%d reference=%q", len(encoded), payload.RecipeCommandFromNode)
	}
	recovered, err := payload.Request()
	if err != nil || !reflect.DeepEqual(recovered, req) {
		t.Fatalf("bare reference round trip: %v", err)
	}
	req.Recipe.Command += "\n"
	if req.Payload().RecipeCommandFromNode != "" {
		t.Fatal("reference lost distinct authored whitespace")
	}
}

func TestLiteralSessionPayloadChecksNodePhase(t *testing.T) {
	for _, tt := range []struct {
		phase string
		valid bool
	}{
		{"", true}, {" verify ", true}, {"warm", false}, {" warm ", false}, {"future", false},
	} {
		t.Run(tt.phase, func(t *testing.T) {
			req := validVerificationRequest()
			req.Recipe.Purpose, req.Recipe.Command = ExecutionPurpose, "echo original"
			node := &req.Plan.Nodes[0]
			node.Phase = tt.phase
			node.Run.CommandSource = &RunCommandSource{Command: req.Recipe.Command}
			payload := req.Payload()
			if referenced := payload.RecipeCommandFromNode == node.ID; referenced != tt.valid {
				t.Errorf("encoder referenced node = %t, want %t", referenced, tt.valid)
			}
			payload.RecipeCommandFromNode = node.ID
			payload.Recipe.Command = ""
			if _, err := payload.Request(); (err == nil) != tt.valid {
				t.Errorf("decoder error = %v, want valid = %t", err, tt.valid)
			}
		})
	}
}

func TestNormalizeCreateVerificationSessionRequestRequiresRecipe(t *testing.T) {
	req := validVerificationRequest()
	req.Recipe = VerificationRecipe{}
	if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil || !strings.Contains(err.Error(), "recipe.schema_version is required") {
		t.Fatalf("missing recipe error = %v", err)
	}
	req.Recipe.SchemaVersion = VerificationRecipeSchemaVersion
	if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil || !strings.Contains(err.Error(), "recipe.change_mode is required") {
		t.Fatalf("missing recipe change mode error = %v", err)
	}
	req = validVerificationRequest()
	req.Recipe.Source = nil
	if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil || !strings.Contains(err.Error(), "recipe.source is required") {
		t.Fatalf("missing recipe source error = %v", err)
	}
}

func TestNormalizeCreateVerificationSessionRequestRejectsRecipeSnapshotModeMismatch(t *testing.T) {
	req := validVerificationRequest()
	req.Recipe.ChangeMode = "staged"
	if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil || !strings.Contains(err.Error(), "does not match snapshot") {
		t.Fatalf("recipe mismatch error = %v", err)
	}
}

func TestNormalizeCreateVerificationSessionRequestSealsCanonicalPlan(t *testing.T) {
	req, err := NormalizeCreateVerificationSessionRequest(validVerificationRequest())
	if err != nil {
		t.Fatal(err)
	}
	if req.SchemaVersion != VerificationSchemaVersion || !strings.HasPrefix(req.Plan.Digest, "sha256:") {
		t.Fatalf("normalized request = %+v", req)
	}
	if req.Plan.Nodes[0].Run.ProjectID != "project" {
		t.Fatalf("node project = %q", req.Plan.Nodes[0].Run.ProjectID)
	}
}

func TestNormalizeCreateVerificationSessionRequestPersistsVersionedRecipe(t *testing.T) {
	req := validVerificationRequest()
	req.Recipe = VerificationRecipe{
		SchemaVersion:  VerificationRecipeSchemaVersion,
		Check:          " cli ",
		Rerunnable:     true,
		ChangeMode:     "working",
		RequestSecrets: true,
		RetryCount:     2,
		RetryProvided:  true,
		Source: &VerificationSourceRecipe{
			ExcludePatterns:        []string{" tmp/** ", "dist/**", "tmp/**"},
			DefaultExcludePatterns: []string{".env*"},
			IncludeUntracked:       true,
			UseProjectIgnore:       true,
		},
	}
	normalized, err := NormalizeCreateVerificationSessionRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if normalized.Recipe.SchemaVersion != VerificationRecipeSchemaVersion ||
		normalized.Recipe.Check != "cli" || normalized.Recipe.RetryCount != 2 || normalized.Recipe.Digest == "" ||
		strings.Join(normalized.Recipe.Source.ExcludePatterns, ",") != "dist/**,tmp/**" {
		t.Fatalf("recipe = %+v", normalized.Recipe)
	}
	req.Recipe.SchemaVersion = "readyci.verification_recipe.v2"
	if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil {
		t.Fatal("unsupported recipe schema was accepted")
	}
}

func TestNormalizeCreateVerificationSessionRequestDefaultsDependencyConditionToOnSuccess(t *testing.T) {
	req := validVerificationRequest()
	req.Plan.Nodes = append(req.Plan.Nodes, VerificationNodePlan{
		ID:        "dependent",
		Name:      "dependent",
		Kind:      "check",
		Required:  true,
		DependsOn: []string{"test"},
		Run:       CreateRunRequest{Command: "go vet ./..."},
	})

	normalized, err := NormalizeCreateVerificationSessionRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if got := normalized.Plan.Nodes[1].Condition; got != VerificationNodeConditionOnSuccess {
		t.Fatalf("dependent node condition = %q, want %q", got, VerificationNodeConditionOnSuccess)
	}
}

func TestNormalizeCreateVerificationSessionRequestRejectsCoverageGapAndCycle(t *testing.T) {
	req := validVerificationRequest()
	req.Coverage = VerificationCoverage{}
	if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil || !strings.Contains(err.Error(), "missing from coverage") {
		t.Fatalf("coverage error = %v", err)
	}
	req = validVerificationRequest()
	req.Plan.Nodes[0].DependsOn = []string{"test"}
	if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil || !strings.Contains(err.Error(), "depend on itself") {
		t.Fatalf("cycle error = %v", err)
	}
}

func TestNormalizeCreateVerificationSessionRequestRequiresHarnessGapDeclaration(t *testing.T) {
	req := validVerificationRequest()
	req.Plan.Nodes = nil
	if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil || !strings.Contains(err.Error(), "reported as uncovered") {
		t.Fatalf("missing harness gap error = %v", err)
	}
	req.Coverage = VerificationCoverage{UncoveredFiles: []string{"a.go"}}
	if _, err := NormalizeCreateVerificationSessionRequest(req); err != nil {
		t.Fatalf("declared harness gap: %v", err)
	}
}

func TestNormalizeCreateVerificationSessionRequestRejectsUnsafeChangedPath(t *testing.T) {
	for _, unsafe := range []string{"../outside", ".git/config", "nested/.GIT/hooks/pre-commit", "/absolute"} {
		req := validVerificationRequest()
		req.Snapshot.ChangedFiles = []string{unsafe}
		req.Coverage.MatchedFiles = []string{unsafe}
		if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil {
			t.Fatalf("accepted unsafe changed path %q", unsafe)
		}
	}
}

func TestNormalizeCreateVerificationSessionRequestBoundsPublicMetadata(t *testing.T) {
	req := validVerificationRequest()
	req.Goal = "unsafe\nobjective"
	if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil || !strings.Contains(err.Error(), "control") {
		t.Fatalf("control-character error = %v", err)
	}
	req = validVerificationRequest()
	req.Plan.Nodes = make([]VerificationNodePlan, 129)
	if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil || !strings.Contains(err.Error(), "128 nodes") {
		t.Fatalf("node limit error = %v", err)
	}
}

func TestExecutionPurposeIsSealedAndCannotClaimAuthority(t *testing.T) {
	req := validVerificationRequest()
	req.Recipe.Purpose = ExecutionPurpose
	normalized, err := NormalizeCreateVerificationSessionRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	normalized.Recipe.Purpose = ""
	if _, err := NormalizeCreateVerificationSessionRequest(normalized); err == nil {
		t.Fatal("purpose changed without invalidating recipe digest")
	}
	req.Plan.Authority = VerificationPlanAuthorityServer
	if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil {
		t.Fatal("execution claimed verification authority")
	}
	req.Plan.Authority = ""
	req.Plan.Nodes = nil
	if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil {
		t.Fatal("empty execution accepted")
	}
	req = validVerificationRequest()
	req.Recipe.Source.UploadBaselineSessionID = "other-job"
	if _, err := NormalizeCreateVerificationSessionRequest(req); err == nil {
		t.Fatal("verification accepted execution baseline hint")
	}
}

// A rerun rebuilds preparation from warm_checks, so a warm recipe must not
// request secrets even when its supplied plan contains no warm node.
func TestNormalizeCreateVerificationSessionRequestRejectsSecretWarmRecipe(t *testing.T) {
	secrets := true
	for _, test := range []struct {
		name          string
		recipeSecrets bool
		nodeSecrets   *bool
		wantRejection bool
	}{
		{name: "recipe requests secrets", recipeSecrets: true, wantRejection: true},
		{name: "node requests secrets", nodeSecrets: &secrets, wantRejection: true},
		{name: "no secrets"},
	} {
		req := validVerificationRequest()
		req.Recipe.Purpose = ExecutionPurpose
		req.Recipe.WarmChecks = []string{"test"}
		req.Recipe.RequestSecrets = test.recipeSecrets
		req.Plan.Nodes[0].Run.SecretsRequested = test.nodeSecrets
		_, err := NormalizeCreateVerificationSessionRequest(req)
		if rejected := err != nil && strings.Contains(err.Error(), SecretPreparationGuidance); rejected != test.wantRejection || (err != nil && !rejected) {
			t.Fatalf("%s: error = %v, want rejection %t", test.name, err, test.wantRejection)
		}
	}
}

func TestNormalizeCreateVerificationSessionRequestRejectsSecretsWithPreparation(t *testing.T) {
	secrets := true
	for _, test := range []struct {
		name          string
		recipeSecrets bool
		firstPhase    string
		firstSecrets  *bool
		secondSecrets *bool
		secondDepends []string
		wantRejection bool
	}{
		{name: "secret recipe with preparation", recipeSecrets: true, firstPhase: VerificationNodePhaseWarm, secondDepends: []string{"test"}, wantRejection: true},
		{name: "secret consumer of preparation", firstPhase: VerificationNodePhaseWarm, secondSecrets: &secrets, secondDepends: []string{"test"}, wantRejection: true},
		{name: "preparation node requests secrets", firstPhase: VerificationNodePhaseWarm, firstSecrets: &secrets, secondDepends: []string{"test"}, wantRejection: true},
		{name: "secret node beside unrelated preparation", firstPhase: VerificationNodePhaseWarm, secondSecrets: &secrets, wantRejection: true},
		{name: "ordinary consumer of preparation", firstPhase: VerificationNodePhaseWarm, secondDepends: []string{"test"}},
		{name: "secret consumer of a verify node", firstPhase: VerificationNodePhaseVerify, secondSecrets: &secrets, secondDepends: []string{"test"}},
		{name: "secret recipe without preparation", recipeSecrets: true, firstPhase: VerificationNodePhaseVerify},
	} {
		req := validVerificationRequest()
		req.Recipe.RequestSecrets = test.recipeSecrets
		req.Plan.Nodes[0].Phase = test.firstPhase
		req.Plan.Nodes[0].Run.SecretsRequested = test.firstSecrets
		req.Plan.Nodes = append(req.Plan.Nodes, VerificationNodePlan{
			ID: "integration", Name: "integration", Kind: "check", Required: true,
			SuccessDependsOn: test.secondDepends,
			Run:              CreateRunRequest{Command: "go test -tags integration ./...", SecretsRequested: test.secondSecrets},
		})
		_, err := NormalizeCreateVerificationSessionRequest(req)
		if rejected := err != nil && strings.Contains(err.Error(), SecretPreparationGuidance); rejected != test.wantRejection || (err != nil && !rejected) {
			t.Fatalf("%s: error = %v, want rejection %t", test.name, err, test.wantRejection)
		}
	}
}
