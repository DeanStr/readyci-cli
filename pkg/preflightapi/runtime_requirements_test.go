package preflightapi

import (
	"reflect"
	"strings"
	"testing"
)

func TestRuntimeRequirementVersionSemantics(t *testing.T) {
	cases := []struct {
		requirement, version string
		match                bool
	}{
		{"24", "24.18.0", true}, {"v24.x", "24.18.0", true}, {"24.18", "24.18.1", true}, {"24.18.0", "24.18.1", false},
		{">=20.19.0 || >=22.12.0", "24.18.0", true}, {">=20.19.0 <21 || >=22.12.0", "22.11.0", false},
		{">=3.9, <4", "3.12.3", true}, {">=3.9, <4", "4.0.0", false}, {"^0.2.3", "0.3.0", false}, {"^0.2.3", "0.2.9", true},
		{"^0.0.3", "0.0.4", false}, {"~1.25", "1.25.13", true}, {"~1.25", "1.26.0", false},
		{"==3.12", "3.12.0", true}, {"==3.12", "3.12.3", false}, {"==3.12.*", "3.12.3", true}, {"!=3.12.0", "3.12.3", true},
	}
	for _, test := range cases {
		t.Run(test.requirement+"/"+test.version, func(t *testing.T) {
			normalized, err := NormalizeRuntimeRequirements(map[string]string{"node": test.requirement})
			if err != nil {
				t.Fatal(err)
			}
			if got := RuntimeVersionSatisfies(test.version, normalized["node"]); got != test.match {
				t.Fatalf("%s normalized %s matches %s=%v,want %v", test.requirement, normalized["node"], test.version, got, test.match)
			}
			twice, err := NormalizeRuntimeRequirements(normalized)
			if err != nil || !reflect.DeepEqual(twice, normalized) {
				t.Fatalf("nonidempotent normalization %v %v", twice, err)
			}
		})
	}
}
func TestRuntimeRequirementsRejectUnsupportedAndUnsafeValues(t *testing.T) {
	for _, value := range []string{"", "*", "latest", "lts/*", "stable", "nightly-2026-10-19", "1.95.0-nightly", "24.18.0; touch /tmp/owned", "$(echo 24)", ">=3.9,", ">=3.9,,<4", "24.1.2.3", "01.2.3", "24 ||", "!=3.12.*", strings.Repeat("1", 513)} {
		if _, err := NormalizeRuntimeRequirements(map[string]string{"node": value}); err == nil {
			t.Errorf("accepted unsupported %q", value)
		}
	}
	if _, err := NormalizeRuntimeRequirements(map[string]string{"unknown": "1.2.3"}); err == nil {
		t.Fatal("accepted unknown runtime")
	}
	for _, inventory := range []RuntimeInventory{{"node": {"24"}}, {"node": {"v24.18.0"}}, {"node": {"24.18.0", "24.18.0"}}, {"rust": {"1.95.0-nightly"}}, {"python": {}}, {"unknown": {"1.2.3"}}} {
		if _, err := NormalizeRuntimeInventory(inventory); err == nil {
			t.Errorf("accepted invalid inventory %v", inventory)
		}
	}
}
func TestRuntimeRequirementMergingAndSelection(t *testing.T) {
	merged, err := MergeRuntimeRequirements(map[string]string{"node": "20 || 24"}, map[string]string{"node": ">=22"})
	if err != nil {
		t.Fatal(err)
	}
	selected, err := SelectRuntimeVersions(merged, RuntimeInventory{"node": {"20.19.0", "24.18.0", "26.5.0"}})
	if err != nil || selected["node"] != "24.18.0" {
		t.Fatalf("selection=%v error=%v", selected, err)
	}
	for _, inventory := range []RuntimeInventory{nil, {"go": {"1.25.13"}}, {"node": {"20.19.0"}}} {
		if _, err := SelectRuntimeVersions(merged, inventory); err == nil {
			t.Fatalf("incompatible inventory accepted %v", inventory)
		}
	}
	if reasons := RuntimeRequirementMismatchReasons(map[string]string{"python": ">=3.9", "node": "24"}, nil); len(reasons) != 2 || !strings.Contains(reasons[0], "node") {
		t.Fatalf("reasons=%v", reasons)
	}
	if _, err := SelectRuntimeVersions(nil, nil); err != nil {
		t.Fatalf("unrequested runtimes require inventory: %v", err)
	}
}

func TestRuntimeRequirementMergingDeduplicatesRepeatedBounds(t *testing.T) {
	for _, test := range []struct{ left, right, want string }{
		{"9.15.0", "9.15.0", "9.15.0"},
		{"24,>=24", ">=24", "24,>=24"},
		{">=20", "24 || >=20", ">=20,24 || >=20"},
		{"20 || 24", "20 || 24", "20 || 20,24 || 24,20 || 24"},
	} {
		merged, err := MergeRuntimeRequirements(map[string]string{"node": test.left}, map[string]string{"node": test.right})
		if err != nil || merged["node"] != test.want {
			t.Fatalf("merge %q with %q = %q, %v; want %q", test.left, test.right, merged["node"], err, test.want)
		}
	}
}

func TestRuntimeInventoryCopiesAreIndependent(t *testing.T) {
	original := map[string]RuntimeInventory{"image": {"node": {"24.18.0"}}}
	copy := CloneImageRuntimeInventory(original)
	copy["image"]["node"][0] = "26.5.0"
	if original["image"]["node"][0] != "24.18.0" {
		t.Fatal("mutable worker metadata shared")
	}
}
func TestRunnerExecutionDigestBindsRuntimeRequirements(t *testing.T) {
	enabled := false
	spec := RunSpec{RunID: "r", SecretsRequested: &enabled, RuntimeRequirements: map[string]string{"node": "24"}}
	before, err := RunnerExecutionDigest(spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.RuntimeRequirements["node"] = "26"
	after, err := RunnerExecutionDigest(spec)
	if err != nil {
		t.Fatal(err)
	}
	if before == after {
		t.Fatal("runtime requirements missing from runner evidence digest")
	}
}

func TestNodeSourceRangesPreserveNpmPartialComparatorSemantics(t *testing.T) {
	cases := []struct {
		requirement, version string
		match                bool
	}{{">20.19", "20.19.1", false}, {">20.19", "20.20.0", true}, {"=20", "20.19.1", true}, {"<=20", "20.19.1", true}, {"<=20", "21.0.0", false}, {">=20.19 <21 || >=22.12", "22.12.1", true}}
	for _, test := range cases {
		canonical, err := NormalizeNodeRuntimeRequirement(test.requirement)
		if err != nil {
			t.Fatal(err)
		}
		if got := RuntimeVersionSatisfies(test.version, canonical); got != test.match {
			t.Errorf("npm %s canonical %s matches%s=%v", test.requirement, canonical, test.version, got)
		}
	}
	if _, err := NormalizeNodeRuntimeRequirement("!=20.1.0"); err == nil {
		t.Fatal("accepted invalid npm != comparator")
	}
}
func TestRuntimeRequirementContradictionsFailBeforeAdmission(t *testing.T) {
	for _, value := range []string{"24,26", ">=24,<24", ">24.18.0,<=24.18.0", "24.18.0,!=24.18.0"} {
		if _, err := NormalizeRuntimeRequirements(map[string]string{"node": value}); err == nil {
			t.Fatalf("accepted impossible version requirement %s", value)
		}
	}
}

func TestRuntimeRequirementImplicationPreservesStrongerConfiguration(t *testing.T) {
	for _, test := range []struct {
		configured, source string
		want               bool
	}{{"3.12.3", ">=3.9,<4", true}, {">=3.8", ">=3.9", false}, {"", ">=3.9", false}, {"24.18.0", ">=22", true}, {"24.18.0", "26", false}, {">=3.9,<4", ">=3.9,!=3.12.0", false}} {
		if got := RuntimeRequirementImplies(test.configured, test.source); got != test.want {
			t.Fatalf("%s implies%s=%v want%v", test.configured, test.source, got, test.want)
		}
	}
}

func TestRuntimePresenceUsesInstalledImageDefaultAndRequiresInventory(t *testing.T) {
	inventory, err := NormalizeRuntimeInventory(RuntimeInventory{"node": {"24.18.0", "26.5.0", "22.23.1"}})
	if err != nil {
		t.Fatal(err)
	}
	versions, err := SelectRuntimeVersions(map[string]string{"node": "installed"}, inventory)
	if err != nil || versions["node"] != "24.18.0" {
		t.Fatalf("presence switched image default: %v %v", versions, err)
	}
	if _, err := SelectRuntimeVersions(map[string]string{"python": "installed"}, nil); err == nil {
		t.Fatal("presence accepted missing runtime inventory")
	}
	merged, err := MergeRuntimeRequirements(map[string]string{"python": "installed"}, map[string]string{"python": ">=3.9"})
	if err != nil || merged["python"] != ">=3.9" {
		t.Fatalf("presence erased source version constraint: %v %v", merged, err)
	}
}

// Python and Java keep the image default whenever it satisfies the
// requirement, so installing another version in an image cannot move a
// requirement the default already met. Only a requirement the default cannot
// satisfy selects another installed version, and Node keeps its existing rule.
func TestSelectRuntimeVersionsPrefersTheImageDefaultForPythonAndJava(t *testing.T) {
	inventory := RuntimeInventory{
		"python": {"3.12.3", "3.11.18", "3.13.18", "3.14.10", "3.15.2"},
		"java":   {"21.0.13", "17.0.21", "25.0.5"},
		"node":   {"24.18.0", "22.23.1", "26.5.0"},
	}
	for _, tc := range []struct {
		runtime, requirement, want string
	}{
		{"python", ">=3.9", "3.12.3"},
		{"python", ">=3.9,<4", "3.12.3"},
		{"python", "3.12", "3.12.3"},
		{"python", "installed", "3.12.3"},
		{"python", ">=3.13", "3.15.2"},
		{"python", ">=3.13,<3.15", "3.14.10"},
		{"python", "3.11", "3.11.18"},
		{"python", "<3.12", "3.11.18"},
		{"python", "3.14.10", "3.14.10"},
		{"java", ">=17", "21.0.13"},
		{"java", "21", "21.0.13"},
		{"java", "17", "17.0.21"},
		{"java", ">=22", "25.0.5"},
		{"java", "<21", "17.0.21"},
		{"node", ">=20", "26.5.0"},
		{"node", "installed", "24.18.0"},
	} {
		selected, err := SelectRuntimeVersions(map[string]string{tc.runtime: tc.requirement}, inventory)
		if err != nil || selected[tc.runtime] != tc.want {
			t.Fatalf("%s %s selected %q (%v), want %s", tc.runtime, tc.requirement, selected[tc.runtime], err, tc.want)
		}
	}
	for runtime, requirement := range map[string]string{"python": "3.10", "java": "11"} {
		if selected, err := SelectRuntimeVersions(map[string]string{runtime: requirement}, inventory); err == nil {
			t.Fatalf("%s %s selected %v from an image that does not install it", runtime, requirement, selected)
		}
	}
	// One installed version behaves exactly as before the rule existed.
	single := RuntimeInventory{"python": {"3.12.3"}, "java": {"21.0.13"}}
	if selected, err := SelectRuntimeVersions(map[string]string{"python": ">=3.9", "java": "21"}, single); err != nil ||
		selected["python"] != "3.12.3" || selected["java"] != "21.0.13" {
		t.Fatalf("single-version image selected %v (%v)", selected, err)
	}
	if _, err := SelectRuntimeVersions(map[string]string{"java": "17"}, single); err == nil {
		t.Fatal("single-version image satisfied a Java series it does not install")
	}
}

func TestRubyRuntimeSelection(t *testing.T) {
	for requirement, want := range map[string]string{"installed": "3.4.13", "3.4": "3.4.13", "3.4.6": "3.4.6", "3.3": ""} {
		requirements := map[string]string{"ruby": requirement}
		if _, err := SelectRuntimeVersions(requirements, nil); err == nil {
			t.Fatal("an image without Ruby satisfied the requirement")
		}
		got, err := SelectRuntimeVersions(requirements, RuntimeInventory{"ruby": {"3.4.13", "3.4.6", "3.4.14"}})
		if (err != nil) != (want == "") || got["ruby"] != want {
			t.Fatalf("Ruby %s: got %v, %v, want %s", requirement, got, err, want)
		}
	}
}

func TestRustChannelErrorExplainsProvisioning(t *testing.T) {
	for _, name := range []string{"rust", "cargo"} {
		for _, channel := range []string{"stable", "nightly", "beta"} {
			_, err := CanonicalRuntimeRequirements(map[string]string{name: channel})
			if err == nil || !strings.Contains(err.Error(), "installed") || !strings.Contains(err.Error(), "rustup") {
				t.Fatalf("%s %s: %v", name, channel, err)
			}
		}
	}
}
