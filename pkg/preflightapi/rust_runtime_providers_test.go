package preflightapi

import (
	"reflect"
	"strings"
	"testing"
)

// The catalog holds each Rust release as the six component archives the runner
// image installs for its own toolchains, from one fixed host, by SHA-256 only.
func TestRustCatalogHoldsCompleteToolchainsFromTheReviewedOrigin(t *testing.T) {
	catalog := RustRuntimeCatalog()
	if len(catalog) == 0 || len(catalog)%len(RustRuntimeArchiveKinds) != 0 {
		t.Fatalf("catalog holds %d archives, not whole toolchains", len(catalog))
	}
	for index, archive := range catalog {
		kind := RustRuntimeArchiveKinds[index%len(RustRuntimeArchiveKinds)]
		want := "https://static.rust-lang.org/dist/" + kind + "-" + archive.Version + "-x86_64-unknown-linux-gnu.tar.xz"
		if archive.Runtime != kind || archive.URL != want || archive.SHA512 != "" || archive.SizeBytes > maxRuntimeArchiveBytes {
			t.Fatalf("archive %d = %+v", index, archive)
		}
		if toolchain := RustToolchainArchives(archive.Version); len(toolchain) != len(RustRuntimeArchiveKinds) || toolchain[index%len(RustRuntimeArchiveKinds)] != archive {
			t.Fatalf("toolchain %s = %+v", archive.Version, toolchain)
		}
	}
	if archives := RustToolchainArchives("1.0.0"); archives != nil {
		t.Fatalf("an unreviewed release has archives: %+v", archives)
	}
}

// A Rust version no installed toolchain satisfies is downloaded as one reviewed
// toolchain, under the same policy rules as the other providers. Rust and Cargo
// are one choice: a release's Cargo reports that release's version, so a Cargo
// requirement narrows which release is chosen and is never judged on its own.
func TestRustPreparationDownloadsOneReviewedToolchainAndItsCargo(t *testing.T) {
	catalog := RustRuntimeCatalog()
	oldest, newest := catalog[0].Version, catalog[len(catalog)-1].Version
	series := seriesOf(oldest)
	providers := []string{RustRuntimeProviderCapability()}
	// An image that installs no release the catalog also holds, so every catalog release is a download.
	inventory := RuntimeInventory{"rust": {"1.80.1"}, "cargo": {"1.80.1"}}
	allowed := []string{RustRuntimeDownloadHost}
	for _, test := range []struct {
		name         string
		requirements map[string]string
		network      string
		hosts        []string
		providers    []string
		want         string
		failure      string
	}{
		{name: "exact release", requirements: map[string]string{"rust": oldest}, network: "allowlist", hosts: allowed, providers: providers, want: oldest},
		{name: "series", requirements: map[string]string{"rust": series}, network: "default", providers: providers, want: latestOfSeries(catalog, series)},
		{name: "newer than the image", requirements: map[string]string{"rust": ">=" + oldest}, network: "default", providers: providers, want: newest},
		{name: "what setup writes for a pinned repository", requirements: map[string]string{"rust": oldest, "cargo": "installed"}, network: "default", providers: providers, want: oldest},
		{name: "cargo series", requirements: map[string]string{"rust": oldest, "cargo": series}, network: "default", providers: providers, want: oldest},
		{name: "cargo exact patch", requirements: map[string]string{"rust": oldest, "cargo": oldest}, network: "default", providers: providers, want: oldest},
		// A Cargo requirement narrows the choice of release instead of being checked against one already made.
		{name: "cargo narrows a rust range", requirements: map[string]string{"rust": ">=" + oldest, "cargo": series}, network: "default", providers: providers, want: latestOfSeries(catalog, series)},
		{name: "cargo alone", requirements: map[string]string{"cargo": series}, network: "default", providers: providers, want: latestOfSeries(catalog, series)},
		// The Cargo of a release reports that release's version, so excluding it excludes the release.
		{name: "cargo version the check excludes", requirements: map[string]string{"rust": oldest, "cargo": "!=" + oldest}, network: "default", providers: providers, failure: "no common toolchain version"},
		{name: "cargo of another series", requirements: map[string]string{"rust": oldest, "cargo": ">=99"}, network: "default", providers: providers, failure: "runtime rust requires " + oldest + " and runtime cargo requires >=99"},
		// "installed" for Rust is the image's own toolchain, never a download.
		{name: "installed rust with another cargo", requirements: map[string]string{"rust": "installed", "cargo": series}, network: "default", providers: providers, failure: "selected image advertises"},
		{name: "offline", requirements: map[string]string{"rust": oldest}, network: "none", providers: providers, failure: "network policy"},
		{name: "host not allowed", requirements: map[string]string{"rust": oldest}, network: "allowlist", hosts: []string{"static.rust-lang.org.attacker.test"}, providers: providers, failure: "network policy"},
		{name: "image without the provider", requirements: map[string]string{"rust": oldest}, network: "default", failure: "archive provider"},
		{name: "release the catalog lacks", requirements: map[string]string{"rust": "1.81.0"}, network: "default", providers: providers, failure: "no reviewed rust archive"},
	} {
		t.Run(test.name, func(t *testing.T) {
			preparation, err := ResolveRuntimePreparation(RunSpec{RuntimeRequirements: test.requirements, NetworkMode: test.network, NetworkAllowlist: test.hosts}, inventory, test.providers)
			if test.failure != "" {
				if err == nil || !strings.Contains(err.Error(), test.failure) {
					t.Fatalf("preparation=%+v error=%v, want %q", preparation.Versions, err, test.failure)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(preparation.RustArchives, RustToolchainArchives(test.want)) {
				t.Fatalf("preparation=%+v error=%v, want Rust %s", preparation, err, test.want)
			}
			// Each required name is given the release, and nothing is named that was not required.
			for _, name := range []string{"rust", "cargo"} {
				_, required := test.requirements[name]
				if version, named := preparation.Versions[name]; named != required || required && version != test.want {
					t.Fatalf("%s: versions = %v, want %s only when required", name, preparation.Versions, test.want)
				}
			}
			if !reflect.DeepEqual(preparation.Artifacts(), preparation.RustArchives) {
				t.Fatalf("artifacts = %+v", preparation.Artifacts())
			}
		})
	}
	// The installed toolchain stays preferred, and then nothing is downloaded: its Cargo is the image's own.
	installed := RuntimeInventory{"rust": {newest}, "cargo": {newest}}
	for _, requirement := range []string{newest, ">=" + oldest, "installed"} {
		preparation, err := ResolveRuntimePreparation(RunSpec{RuntimeRequirements: map[string]string{"rust": requirement, "cargo": "installed"}, NetworkMode: "default"}, installed, providers)
		if err != nil || preparation.Versions["rust"] != newest || preparation.Versions["cargo"] != newest || len(preparation.RustArchives) != 0 {
			t.Fatalf("rust %s prepared %+v (%v), want installed %s", requirement, preparation, err, newest)
		}
	}
	// A requirement the installed toolchain does not meet as a whole selects a release that does, even
	// when the installed Rust alone would have satisfied its own.
	for _, requirements := range []map[string]string{
		{"rust": oldest, "cargo": "installed"},
		{"rust": ">=" + oldest, "cargo": oldest},
	} {
		preparation, err := ResolveRuntimePreparation(RunSpec{RuntimeRequirements: requirements, NetworkMode: "default"}, installed, providers)
		if err != nil || preparation.Versions["rust"] != oldest || preparation.Versions["cargo"] != oldest || len(preparation.RustArchives) != len(RustRuntimeArchiveKinds) {
			t.Fatalf("%v prepared %+v (%v), want a download of %s", requirements, preparation, err, oldest)
		}
	}
}

func TestNumericRustAndCargoMustHaveACommonVersion(t *testing.T) {
	for _, row := range []struct {
		cargo string
		valid bool
	}{
		{">=1.98,<1.99 || 1.100.1", true},
		{">=1.98,<1.99 || 1.100.0", false},
		{"installed", true},
	} {
		_, err := NormalizeRuntimeRequirements(map[string]string{"rust": "1.97 || 1.100.1", "cargo": row.cargo})
		if (err == nil) != row.valid {
			t.Errorf("cargo %q: valid = %t, error = %v", row.cargo, row.valid, err)
		}
	}
}

func TestInstalledRustAndCargoSelectOneCommonRelease(t *testing.T) {
	inventory := RuntimeInventory{"rust": {"1.100.1", "1.94.1"}, "cargo": {"1.100.1", "1.94.1"}}
	spec := RunSpec{RuntimeRequirements: map[string]string{"rust": ">=1.92", "cargo": "1.94"}, NetworkMode: "none"}
	prepared, err := ResolveRuntimePreparation(spec, inventory, nil)
	if err != nil || prepared.Versions["rust"] != "1.94.1" || prepared.Versions["cargo"] != "1.94.1" || len(prepared.RustArchives) != 0 {
		t.Fatalf("mismatched installed toolchain: %v, %v", prepared, err)
	}
	fixed := RunSpec{RuntimeRequirements: map[string]string{"rust": "installed", "cargo": "1.94"}, NetworkMode: "default"}
	if _, err := ResolveRuntimePreparation(fixed, inventory, []string{RustRuntimeProviderCapability()}); err == nil {
		t.Fatal("a Cargo requirement replaced the explicitly selected image-default Rust")
	}
	fixed.RuntimeRequirements["cargo"] = ">=1.94"
	prepared, err = ResolveRuntimePreparation(fixed, inventory, nil)
	if err != nil || prepared.Versions["rust"] != inventory["rust"][0] || prepared.Versions["cargo"] != inventory["rust"][0] {
		t.Fatalf("compatible Cargo must use the image-default Rust: %v, %v", prepared, err)
	}
	inventory["rust"] = []string{"1.100.1"}
	if _, err := ResolveRuntimePreparation(spec, inventory, nil); err == nil {
		t.Fatal("accepted disjoint installed Rust and Cargo releases")
	}
}

func seriesOf(version string) string {
	parts := strings.SplitN(version, ".", 3)
	return parts[0] + "." + parts[1]
}

func latestOfSeries(catalog []RuntimeArchive, series string) string {
	latest := ""
	for _, archive := range catalog {
		if seriesOf(archive.Version) == series {
			latest = archive.Version
		}
	}
	return latest
}
