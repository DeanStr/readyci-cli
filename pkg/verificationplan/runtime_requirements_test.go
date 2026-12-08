package verificationplan

import (
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/config"
	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

func TestNodeSelectorCannotReplaceThePlannedRuntime(t *testing.T) {
	for _, tc := range []struct {
		requirement, selector string
		valid                 bool
	}{
		{"22", "24", false}, {"22", "v22.x", true}, {"22.23.1", "22", true},
		{"22.23.1", "22.23.1", true}, {">=22", "22", false}, {"installed", "24", false},
		{"22", "", false}, {"", "24", true},
	} {
		req := map[string]string{}
		if tc.requirement != "" {
			req["node"] = tc.requirement
		}
		env := map[string]string{"NODE_VERSION": tc.selector}
		for _, spec := range []RunSpec{
			{RuntimeRequirements: req, Command: "node --version", Env: env},
			{RuntimeRequirements: req, Steps: []preflightapi.RunStepSpec{{Name: "suite", Command: "node --version", Env: env}}},
		} {
			_, err := CommandForRunSpec(spec)
			if (err == nil) != tc.valid || err != nil && !strings.Contains(err.Error(), "NODE_VERSION") {
				t.Errorf("runtime %q, selector %q: %v", tc.requirement, tc.selector, err)
			}
		}
	}
	cfg, err := config.ParseProjectConfig([]byte("version: 1\nchecks:\n  test:\n    command: node --version\n    runtime_requirements: {node: '22'}\n    matrix:\n      axes: {NODE_VERSION: ['22', '24']}\n"), "runtimefixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveCheck("test", cfg, ResolveOptions{}); err == nil || !strings.Contains(err.Error(), "NODE_VERSION") {
		t.Fatalf("matrix changed a selected runtime: %v", err)
	}
}

func TestJavaHomeCannotReplaceThePlannedRuntime(t *testing.T) {
	for _, tc := range []struct {
		requirement, home string
		valid             bool
	}{
		{"17", "/usr/lib/jvm/java-21-openjdk-amd64", false},
		{"17", "/usr/lib/jvm/java-17-openjdk-amd64", true},
		{"17", "/custom/jdk", false},
		{"installed", "/usr/lib/jvm/java-17-openjdk-amd64", false},
		{"", "/custom/jdk", true},
	} {
		env := map[string]string{"JAVA_HOME": tc.home}
		req := map[string]string{"java": tc.requirement}
		for _, spec := range []RunSpec{
			{RuntimeRequirements: req, Command: "mvn verify", Env: env},
			{RuntimeRequirements: req, Steps: []preflightapi.RunStepSpec{{Name: "suite", Command: "mvn verify", Env: env}}},
		} {
			_, err := CommandForRunSpec(spec)
			if (err == nil) != tc.valid || err != nil && !strings.Contains(err.Error(), "JAVA_HOME") {
				t.Errorf("Java %q, home %q: %v", tc.requirement, tc.home, err)
			}
		}
	}
}

func TestManagedRuntimePreservesSearchPath(t *testing.T) {
	path := map[string]string{"PATH": "/usr/bin:/bin"}
	for _, requirements := range []map[string]string{nil, {"python": "3.11"}, {"cargo": "installed"}} {
		for _, spec := range []RunSpec{
			{RuntimeRequirements: requirements, Command: "make test", Env: path},
			{RuntimeRequirements: requirements, Steps: []preflightapi.RunStepSpec{{Name: "suite", Command: "make test", Env: path}}},
		} {
			_, err := CommandForRunSpec(spec)
			if (err != nil) != (len(requirements) > 0) || err != nil && !strings.Contains(err.Error(), "PATH") {
				t.Errorf("requirements %v with PATH: %v", requirements, err)
			}
		}
	}
}

func TestGoAndRustRuntimeSelectors(t *testing.T) {
	for _, tc := range []struct {
		family, requirement, variable, value string
		valid                                bool
	}{
		{"go", "1.25.13", "GOTOOLCHAIN", "go1.26.1", false},
		{"go", "1.25.13", "GOTOOLCHAIN", "go1.25.13", true},
		{"go", "1.25", "GOTOOLCHAIN", "go1.25.13", false},
		{"go", "installed", "GOTOOLCHAIN", "local", true},
		{"go", "1.25.13", "GOTOOLCHAIN", "auto", false},
		{"go", "1.25.13", "GOROOT", "/custom/go", false},
		{"rust", "installed", "RUSTUP_HOME", "/tmp/rustup", false},
		{"cargo", "installed", "RUSTUP_HOME", "/opt/rustup", false},
		{"python", "3.11", "RUSTUP_HOME", "/tmp/rustup", true},
		{"rust", "1.92.0", "RUSTC", "/opt/rust/bin/rustc", false},
		{"cargo", "installed", "CARGO_BUILD_RUSTC", "/opt/rust/bin/rustc", false},
		{"python", "3.11", "RUSTC", "/opt/rust/bin/rustc", true},
		{"rust", "1.95", "RUSTUP_TOOLCHAIN", "nightly", false},
		{"cargo", "1.95.0", "RUSTUP_TOOLCHAIN", "1.95.0", false},
		{"rust", "installed", "RUSTUP_AUTO_INSTALL", "1", false},
		{"cargo", "installed", "RUSTUP_AUTO_INSTALL", "0", true},
		{"java", "17", "RUSTUP_TOOLCHAIN", "nightly", true},
	} {
		env := map[string]string{tc.variable: tc.value}
		required := map[string]string{tc.family: tc.requirement}
		for _, spec := range []RunSpec{
			{RuntimeRequirements: required, Command: "make test", Env: env},
			{RuntimeRequirements: required, Steps: []preflightapi.RunStepSpec{{Name: "suite", Command: "make test", Env: env}}},
		} {
			_, err := CommandForRunSpec(spec)
			if (err == nil) != tc.valid || err != nil && !strings.Contains(err.Error(), tc.variable) {
				t.Errorf("%s %q with %s=%q: %v", tc.family, tc.requirement, tc.variable, tc.value, err)
			}
		}
	}
}

func TestRuntimeRequirementsSurviveResolutionNodesAndWarmPlacement(t *testing.T) {
	cfg, err := config.ParseProjectConfig([]byte("version: 1\nchecks:\n  test:\n    command: go test ./...\n    runtime_requirements:\n      go: '>=1.25'\n"), "runtimefixture")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := ResolveCheck("test", cfg, ResolveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	warm, err := DependencyWarmPlansForTargets(CheckPlan{Name: "dependencies", Run: RunSpec{Command: "go mod download"}}, []CheckPlan{plan})
	if err != nil || len(warm) != 1 {
		t.Fatalf("warm=%v err=%v", warm, err)
	}
	for _, run := range []RunSpec{plan.Run, warm[0].Run} {
		if run.RuntimeRequirements["go"] != ">=1.25" {
			t.Fatalf("runtime requirement disappeared %v", run.RuntimeRequirements)
		}
	}
	nodes, _, err := NodesForPlans(warm, []CheckPlan{plan}, BundleIdentity{}, ClientIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range nodes {
		if !reflect.DeepEqual(node.Run.RuntimeRequirements, map[string]string{"go": ">=1.25"}) {
			t.Fatalf("sealed node omitted runtime requirements %v", node.Run)
		}
	}
	nodes[0].Run.RuntimeRequirements["go"] = "1.26"
	if plan.Run.RuntimeRequirements["go"] != ">=1.25" {
		t.Fatal("mutable node requirements shared with resolved plan")
	}
}
func TestRuntimeRequirementsPartitionWarmTargetsAndBindConsumers(t *testing.T) {
	targets := []CheckPlan{
		{Name: "node22", Run: RunSpec{Command: "node --test", CommandAlias: "node22", RuntimeRequirements: map[string]string{"node": "22"}}},
		{Name: "node24", Run: RunSpec{Command: "node --test", CommandAlias: "node24", RuntimeRequirements: map[string]string{"node": "24"}}},
		{Name: "node24-compatible", Run: RunSpec{Command: "node --test", CommandAlias: "node24-compatible", RuntimeRequirements: map[string]string{"node": ">=24"}}},
	}
	warmPlan := CheckPlan{Name: "dependencies", Run: RunSpec{Command: "npm ci"}}
	warm, err := DependencyWarmPlansForTargets(warmPlan, targets)
	if err != nil || len(warm) != 3 {
		t.Fatalf("independent runtime preparation = %v error=%v", warm, err)
	}
	nodes, _, err := NodesForPlans(warm, targets, BundleIdentity{}, ClientIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range nodes {
		if node.Phase == preflightapi.VerificationNodePhaseWarm {
			if len(node.SuccessDependsOn) != 0 {
				t.Fatalf("independent runtimes share a prepared cache: %+v", node)
			}
			continue
		}
		if len(node.SuccessDependsOn) != 1 {
			t.Fatalf("consumer must bind its own preparation: %+v", node)
		}
		var prerequisite *preflightapi.VerificationNodePlan
		for i := range nodes {
			if nodes[i].ID == node.SuccessDependsOn[0] {
				prerequisite = &nodes[i]
			}
		}
		version := "24.18.0"
		if node.ID == "node22" {
			version = "22.23.1"
		}
		if prerequisite == nil || !preflightapi.RuntimeVersionSatisfies(version, prerequisite.Run.RuntimeRequirements["node"]) {
			t.Fatalf("consumer %s bound incompatible preparation: %+v", node.ID, prerequisite)
		}
	}
	reversed := []CheckPlan{targets[2], targets[1], targets[0]}
	again, err := DependencyWarmPlansForTargets(warmPlan, reversed)
	if err != nil || !reflect.DeepEqual(warm, again) {
		t.Fatalf("input order changed preparation graph: %v %v", again, err)
	}
}

func TestRuntimeRequirementsWarmGroupingKeepsExplicitConstraintsAndDeduplicates(t *testing.T) {
	warm := CheckPlan{Name: "dependencies", Run: RunSpec{Command: "npm ci", RuntimeRequirements: map[string]string{"node": ">=22"}}}
	var targets []CheckPlan
	for i := range 40 {
		targets = append(targets, CheckPlan{Name: "consumer" + strconv.Itoa(i), Run: RunSpec{RuntimeRequirements: map[string]string{"node": "24"}}})
	}
	plans, err := DependencyWarmPlansForTargets(warm, targets)
	if err != nil || len(plans) != 1 || !preflightapi.RuntimeVersionSatisfies("24.18.0", plans[0].Run.RuntimeRequirements["node"]) {
		t.Fatalf("repeated consumers exhausted constraint grammar: %+v err=%v", plans, err)
	}
	warm.Run.RuntimeRequirements["node"] = "22"
	if _, err := DependencyWarmPlansForTargets(warm, targets); err == nil {
		t.Fatal("consumer bypassed the dependency command's explicit runtime constraint")
	}
}

func TestRuntimePreparationAndConsumerSelectTheSameVersion(t *testing.T) {
	targets := []CheckPlan{
		{Name: "node22", Run: RunSpec{Command: "node --test", CommandAlias: "node22", RuntimeRequirements: map[string]string{"node": "22"}}},
		{Name: "compatible", Run: RunSpec{Command: "node --test", CommandAlias: "compatible", RuntimeRequirements: map[string]string{"node": ">=22"}}},
	}
	warm, err := DependencyWarmPlansForTargets(CheckPlan{Name: "dependencies", Run: RunSpec{Command: "npm ci"}}, targets)
	if err != nil || len(warm) != 2 {
		t.Fatalf("compatible preparation = %+v err=%v", warm, err)
	}
	nodes, _, err := NodesForPlans(warm, targets, BundleIdentity{}, ClientIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	inventory := preflightapi.RuntimeInventory{"node": {"22.23.1", "24.18.0"}}
	versions := map[string]string{}
	for _, node := range nodes {
		selected, err := preflightapi.ResolveRuntimePreparation(preflightapi.RunSpec{RuntimeRequirements: node.Run.RuntimeRequirements}, inventory, nil)
		if err != nil {
			t.Fatal(err)
		}
		versions[node.ID] = selected.Versions["node"]
		if node.Phase == preflightapi.VerificationNodePhaseVerify && (len(node.SuccessDependsOn) != 1 || versions[node.SuccessDependsOn[0]] != selected.Versions["node"]) {
			t.Fatalf("node %s selected a different runtime from its preparation: versions=%v err=%v", node.ID, selected.Versions, err)
		}
	}
	if versions["node22"] != "22.23.1" || versions["compatible"] != "24.18.0" {
		t.Fatalf("another consumer changed a check's selected runtime: %v", versions)
	}
	if targets[1].Run.RuntimeRequirements["node"] != ">=22" {
		t.Fatal("planner mutated the policy's declared runtime requirements")
	}
}

func TestRustAndCargoUseThePreparedToolchain(t *testing.T) {
	for _, tools := range [][2]string{{"rust", "cargo"}, {"cargo", "rust"}} {
		cfg, err := config.ParseProjectConfig([]byte("version: 1\ncache:\n  paths: [target]\nnetwork:\n  warm_mode: default\nchecks:\n  dependencies:\n    command: cargo fetch\n    runtime_requirements: {"+tools[0]+": '1.99.0'}\n  test:\n    command: cargo test\n    runtime_requirements: {"+tools[1]+": '>=1.99'}\n"), "rust")
		if err != nil {
			t.Fatal(err)
		}
		target, err := ResolveCheck("test", cfg, ResolveOptions{})
		if err != nil {
			t.Fatal(err)
		}
		warm, err := DependencyWarmPlansForChecks(cfg, []CheckPlan{target}, ResolveOptions{})
		if err != nil {
			t.Fatal(err)
		}
		nodes, _, err := NodesForPlans(warm, []CheckPlan{target}, BundleIdentity{}, ClientIdentity{})
		if err != nil || len(nodes) != 2 {
			t.Fatalf("plan = %v, %v", nodes, err)
		}
		if len(target.Run.RuntimeRequirements) != 2 || !reflect.DeepEqual(nodes[0].Run.RuntimeRequirements, nodes[1].Run.RuntimeRequirements) {
			t.Fatalf("prepared %v, resolved %v, sealed %v", nodes[0].Run.RuntimeRequirements, target.Run.RuntimeRequirements, nodes[1].Run.RuntimeRequirements)
		}
	}
}

func TestWarmPlansUseCargoBundledWithRust(t *testing.T) {
	bundled := "rust: '1.100.1', cargo: installed"
	exact := "cargo: '1.100.1'"
	for _, pair := range [][2]string{{bundled, exact}, {exact, bundled}} {
		cfg, err := config.ParseProjectConfig([]byte("cache: {paths: [target]}\nnetwork: {warm_mode: default}\nchecks:\n  dependencies:\n    command: cargo fetch\n    runtime_requirements: {"+pair[0]+"}\n  test:\n    command: cargo test\n    runtime_requirements: {"+pair[1]+"}\n"), "rust")
		if err != nil {
			t.Fatal(err)
		}
		target, err := ResolveCheck("test", cfg, ResolveOptions{})
		if err != nil {
			t.Fatal(err)
		}
		warm, err := DependencyWarmPlansForChecks(cfg, []CheckPlan{target}, ResolveOptions{})
		if err != nil {
			t.Fatal(err)
		}
		nodes, _, err := NodesForPlans(warm, []CheckPlan{target}, BundleIdentity{}, ClientIdentity{})
		if err != nil || len(nodes) != 2 {
			t.Fatalf("plan = %v, %v", nodes, err)
		}
		for _, node := range nodes {
			want := map[string]string{"rust": "1.100.1", "cargo": "1.100.1"}
			if !reflect.DeepEqual(node.Run.RuntimeRequirements, want) {
				t.Fatalf("sealed %s with %v, want %v", node.ID, node.Run.RuntimeRequirements, want)
			}
			installed := preflightapi.RuntimeInventory{"rust": {"1.100.1"}, "cargo": {"1.100.1"}}
			if _, err := preflightapi.ResolveRuntimePreparation(preflightapi.RunSpec{RuntimeRequirements: want}, installed, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestDependencyWarmRejectsDisjointRustAndCargoToolchains(t *testing.T) {
	for _, tools := range [][2]string{{"rust", "cargo"}, {"cargo", "rust"}} {
		cfg, err := config.ParseProjectConfig([]byte("cache: {paths: [target]}\nchecks:\n  dependencies:\n    command: cargo fetch\n    runtime_requirements: {"+tools[0]+": '1.99.0'}\n  test:\n    command: cargo test\n    runtime_requirements: {"+tools[1]+": '1.98.0'}\n"), "rust")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ResolveCheck("test", cfg, ResolveOptions{}); err == nil || !strings.Contains(err.Error(), "cargo") || !strings.Contains(err.Error(), "rust") {
			t.Errorf("resolved disjoint toolchain declarations %v: %v", tools, err)
		}
	}
}

func TestDependencyWarmPreservesInstalledRust(t *testing.T) {
	for _, pair := range [][2]string{{"installed", "1.94.0"}, {">=1.94", "installed"}} {
		cfg, err := config.ParseProjectConfig([]byte("cache: {paths: [target]}\nchecks:\n  dependencies:\n    command: cargo fetch\n    runtime_requirements: {rust: '"+pair[0]+"'}\n  test:\n    command: cargo test\n    runtime_requirements: {rust: '"+pair[1]+"'}\n"), "rust")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ResolveCheck("test", cfg, ResolveOptions{}); err == nil || !strings.Contains(err.Error(), "installed and numeric rust") {
			t.Errorf("resolved incompatible installed and numeric Rust requirements %v: %v", pair, err)
		}
		warm := CheckPlan{Name: "dependencies", Run: RunSpec{RuntimeRequirements: cfg.Checks["dependencies"].RuntimeRequirements}}
		target := CheckPlan{Name: "test", Run: RunSpec{RuntimeRequirements: cfg.Checks["test"].RuntimeRequirements}}
		if _, err := DependencyWarmPlansForTargets(warm, []CheckPlan{target}); err == nil || !strings.Contains(err.Error(), "installed and numeric rust") {
			t.Errorf("warm plan discarded installed Rust constraint %v: %v", pair, err)
		}
	}
	warm := CheckPlan{Name: "dependencies", Run: RunSpec{RuntimeRequirements: map[string]string{"rust": "installed"}}}
	target := CheckPlan{Name: "test", Run: RunSpec{RuntimeRequirements: map[string]string{"rust": "installed", "cargo": "1.94"}}}
	plans, err := DependencyWarmPlansForTargets(warm, []CheckPlan{target})
	if err != nil || len(plans) != 1 || !reflect.DeepEqual(plans[0].Run.RuntimeRequirements, target.Run.RuntimeRequirements) {
		t.Fatalf("representable installed Rust and Cargo constraint: %+v, %v", plans, err)
	}
}

func TestWarmPlansCannotReplaceAnInstalledDefault(t *testing.T) {
	for name, version := range map[string]string{"python": "3.11", "java": "17", "node": "24", "go": "1.25", "cargo": "1.94", "pnpm": "10"} {
		for _, pair := range [][2]string{{"installed", version}, {version, "installed"}} {
			cfg, err := config.ParseProjectConfig([]byte("cache: {paths: [vendor]}\nchecks:\n  dependencies:\n    command: make prepare\n    runtime_requirements: {"+name+": '"+pair[0]+"'}\n  test:\n    command: make test\n    runtime_requirements: {"+name+": '"+pair[1]+"'}\n"), "runtime")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ResolveCheck("test", cfg, ResolveOptions{}); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("resolved %s declarations %v: %v", name, pair, err)
			}
		}
	}
}

func TestWarmPlansPreserveStandaloneInstalledCargo(t *testing.T) {
	standalone := map[string]string{"cargo": "installed"}
	for _, rust := range []map[string]string{{"rust": "1.94"}, {"rust": "1.94", "cargo": "installed"}} {
		for _, pair := range [][2]map[string]string{{rust, standalone}, {standalone, rust}} {
			warm := CheckPlan{Name: "dependencies", Run: RunSpec{RuntimeRequirements: pair[0]}}
			consumer := CheckPlan{Name: "test", Run: RunSpec{RuntimeRequirements: pair[1]}}
			if _, err := DependencyWarmPlansForTargets(warm, []CheckPlan{consumer}); err == nil || !strings.Contains(err.Error(), "cargo") {
				t.Errorf("accepted preparation %v and consumer %v: %v", pair[0], pair[1], err)
			}
		}
	}
}

func TestWarmConsumerDoesNotRequirePreparationOnlySDK(t *testing.T) {
	targets := []CheckPlan{{Name: "node", Run: RunSpec{
		Command: "node --test", RuntimeRequirements: map[string]string{"node": "22"}, CachePaths: []string{"node_modules"},
	}}}
	warm, err := DependencyWarmPlansForTargets(CheckPlan{Name: "dependencies", Run: RunSpec{
		Command: "prepare-deps", RuntimeRequirements: map[string]string{"go": "1.27"},
	}}, targets)
	if err != nil {
		t.Fatal(err)
	}
	nodes, _, err := NodesForPlans(warm, targets, BundleIdentity{}, ClientIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	// Go can be provisioned only during the network-enabled preparation. The
	// offline Node consumer does not need that SDK to load its dependencies.
	consumer := nodes[len(nodes)-1].Run
	selected, err := preflightapi.ResolveRuntimePreparation(preflightapi.RunSpec{
		RuntimeRequirements: consumer.RuntimeRequirements, NetworkMode: "none",
	}, preflightapi.RuntimeInventory{"node": {"22.23.1"}}, nil)
	if err != nil || selected.Versions["node"] != "22.23.1" {
		t.Fatalf("consumer inherited a preparation-only SDK: requirements=%v err=%v", consumer.RuntimeRequirements, err)
	}
}
