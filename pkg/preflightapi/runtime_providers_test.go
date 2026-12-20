package preflightapi

import (
	"strings"
	"testing"
)

func TestGoRuntimeProviderRequiresServerCatalogAndExistingNetworkPolicy(t *testing.T) {
	cases := []struct {
		name, requirement, network string
		hosts                      []string
		inventory                  RuntimeInventory
		providers                  []string
		want                       string
		download                   bool
	}{
		{name: "installed remains preferred", requirement: ">=1.25", inventory: RuntimeInventory{"go": {"1.25.13"}}, want: "1.25.13"},
		{name: "explicit approved archive", requirement: "1.27.2", network: "allowlist", hosts: []string{"dl.google.com"}, providers: []string{GoRuntimeProviderCapability()}, want: "1.27.2", download: true},
		{name: "default authorized egress", requirement: "1.26.0", network: "default", providers: []string{GoRuntimeProviderCapability()}, want: "1.26.0", download: true},
		{name: "highest approved patch in series", requirement: "1.26", network: "default", providers: []string{GoRuntimeProviderCapability()}, want: newestCatalogVersion(t, GoRuntimeCatalog(), "1.26."), download: true},
		{name: "highest approved older series patch", requirement: "1.25", network: "default", providers: []string{GoRuntimeProviderCapability()}, want: newestCatalogVersion(t, GoRuntimeCatalog(), "1.25."), download: true},
		{name: "presence never downloads", requirement: "installed", network: "default", providers: []string{GoRuntimeProviderCapability()}},
		{name: "no provider", requirement: "1.27.2", network: "default"},
		{name: "offline stays offline", requirement: "1.27.2", network: "none", providers: []string{GoRuntimeProviderCapability()}},
		{name: "different allowed host", requirement: "1.27.2", network: "allowlist", hosts: []string{"go.dev"}, providers: []string{GoRuntimeProviderCapability()}},
		{name: "deceptive hostname", requirement: "1.27.2", network: "allowlist", hosts: []string{"dl.google.com.attacker.test"}, providers: []string{GoRuntimeProviderCapability()}},
		// The refresh policy never adds a release line the catalog lacks.
		{name: "uncatalogued version", requirement: "1.24.0", network: "default", providers: []string{GoRuntimeProviderCapability()}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			spec := RunSpec{RuntimeRequirements: map[string]string{"go": test.requirement}, NetworkMode: test.network, NetworkAllowlist: test.hosts}
			prepared, err := ResolveRuntimePreparation(spec, test.inventory, test.providers)
			if test.want == "" {
				if err == nil {
					t.Fatalf("missingruntimebecameavailable %+v", prepared)
				}
				return
			}
			if err != nil || prepared.Versions["go"] != test.want || (prepared.GoArchive != nil) != test.download {
				t.Fatalf("prepared%+v error%v", prepared, err)
			}
			if prepared.GoArchive != nil && (!strings.HasPrefix(prepared.GoArchive.URL, "https://dl.google.com/go/go"+test.want+".") || len(prepared.GoArchive.SHA256) != 64 || prepared.GoArchive.SizeBytes <= 0) {
				t.Fatalf("unbound artifact %+v", prepared.GoArchive)
			}
		})
	}
	if _, err := ResolveRuntimePreparation(RunSpec{RuntimeRequirements: map[string]string{"python": "3.13.0"}, NetworkMode: "default"}, nil, []string{GoRuntimeProviderCapability()}); err == nil {
		t.Fatal("Go provider provisioned unsupported language")
	}
}
func TestGoRuntimeCatalogIsImmutableAndExact(t *testing.T) {
	first := GoRuntimeCatalog()
	digest := GoRuntimeCatalogDigest()
	if len(digest) != 64 || len(first) == 0 {
		t.Fatalf("invalid catalog %v %s", first, digest)
	}
	first[0].SHA256 = strings.Repeat("a", 64)
	if GoRuntimeCatalogDigest() != digest {
		t.Fatal("caller can mutate approved runtimecatalog")
	}
	selected, err := ResolveRuntimePreparation(RunSpec{RuntimeRequirements: map[string]string{"go": ">=1.26"}, NetworkMode: "default"}, nil, []string{GoRuntimeProviderCapability()})
	if err != nil || selected.GoArchive.Version != newestCatalogVersion(t, first, "") {
		t.Fatalf("catalogselection not deterministic highest satisfying %+v %v", selected, err)
	}
}
func TestRuntimeProviderMetadataIsBoundedAndCloned(t *testing.T) {
	for _, metadata := range []map[string][]string{{"image": {"arbitrary_url"}}, {"image": {}}, {"image": {GoRuntimeProviderCapability(), GoRuntimeProviderCapability()}}, {"bad\nimage": {GoRuntimeProviderCapability()}}} {
		if _, err := NormalizeRuntimeProviders(metadata); err == nil {
			t.Fatalf("invalid provider metadata accepted %v", metadata)
		}
	}
	initial := map[string][]string{"image": {GoRuntimeProviderCapability()}}
	copied := CloneRuntimeProviders(initial)
	copied["image"][0] = "changed"
	if initial["image"][0] != GoRuntimeProviderCapability() {
		t.Fatal("provider metadata mutablethroughclone")
	}
}

func TestRuntimePreparationReportsIncompatibleRequirementsBeforeNetwork(t *testing.T) {
	providers := []string{GoRuntimeProviderCapability(), RustRuntimeProviderCapability(), NodeRuntimeProviderCapability(), PnpmRuntimeProviderCapability()}
	for _, tc := range []struct {
		name         string
		requirements map[string]string
		want         string
	}{
		{"go", map[string]string{"go": "1.24.0"}, "no reviewed go archive"},
		{"rust", map[string]string{"rust": "1.90.1"}, "no reviewed rust archive"},
		{"pnpm", map[string]string{"pnpm": "12.3.5"}, "no reviewed pnpm archive"},
		{"integrity", map[string]string{"pnpm": PnpmRuntimeCatalog()[0].Version + "+sha512." + strings.Repeat("0", 128)}, "no reviewed pnpm archive"},
		{"mixed", map[string]string{"go": "1.27.2", "rust": "1.90.1"}, "no reviewed rust archive"},
		{"missing node", map[string]string{"pnpm": "10"}, "requires a selected or installed Node.js"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ResolveRuntimePreparation(RunSpec{RuntimeRequirements: tc.requirements, NetworkMode: "none"}, nil, providers)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRuntimePreparationForPinnedLinuxJobs(t *testing.T) {
	providers := []string{GoRuntimeProviderCapability(), RustRuntimeProviderCapability(), PnpmRuntimeProviderCapability()}
	inventory := RuntimeInventory{"go": {"1.26.0"}, "rust": {"1.100.1"}, "cargo": {"1.100.1"}, "node": {"24.18.0"}, "pnpm": {"11.15.1"}}
	for _, tc := range []struct {
		name, tool, required, want, host string
		artifacts                        int
	}{
		{"Go matrix", "go", ">=1.17 <1.25", "1.24.13", GoRuntimeDownloadHost, 1},
		{"Go legacy matrix", "go", "1.18.x", "1.18.10", GoRuntimeDownloadHost, 1},
		{"Go 1.20", "go", "1.20", "1.20.14", GoRuntimeDownloadHost, 1},
		{"Go 1.21", "go", "1.21.x", "1.21.13", GoRuntimeDownloadHost, 1},
		{"Go exact older patch", "go", "1.23.9", "1.23.9", GoRuntimeDownloadHost, 1},
		{"Go series", "go", "1.23.x", "1.23.12", GoRuntimeDownloadHost, 1},
		{"Rust 1.88", "rust", "1.88.0", "1.88.0", RustRuntimeDownloadHost, 6},
		{"Rust 1.90", "rust", "1.90.0", "1.90.0", RustRuntimeDownloadHost, 6},
		{"pnpm integrity", "pnpm", "11.3.0+sha512.2c403d6594527287672b1f7056343a1f7c3634036a67ffabfcc2b3d7595d843768f8787148d1b57cf7956c90606bbd192857c363af19e96d2d0ec9ec5741d215", "11.3.0", PnpmRuntimeDownloadHost, 1},
		{"pnpm 11", "pnpm", "11.20.0", "11.20.0", PnpmRuntimeDownloadHost, 1},
		{"pnpm native", "pnpm", "12.3.4", "12.3.4", PnpmRuntimeDownloadHost, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := RunSpec{RuntimeRequirements: map[string]string{tc.tool: tc.required}, NetworkMode: "allowlist", NetworkAllowlist: []string{tc.host}}
			if tc.tool == "rust" {
				spec.RuntimeRequirements["cargo"] = "installed"
			}
			got, err := ResolveRuntimePreparation(spec, inventory, providers)
			if err != nil {
				t.Fatal(err)
			}
			if got.Versions[tc.tool] != tc.want || len(got.Artifacts()) != tc.artifacts || tc.tool == "rust" && got.Versions["cargo"] != tc.want {
				t.Fatalf("prepared %v with %d archives", got.Versions, len(got.Artifacts()))
			}
			spec.NetworkAllowlist = []string{"example.org"}
			if _, err := ResolveRuntimePreparation(spec, inventory, providers); err == nil || !strings.Contains(err.Error(), tc.host) {
				t.Fatalf("missing origin did not block %s: %v", tc.tool, err)
			}
		})
	}
}

func TestGoBundleOfflineResolution(t *testing.T) {
	providers := []string{GoSDKDisks()[0].Capability()}
	first := GoRuntimeCatalog()[0]
	spec := RunSpec{NetworkMode: "none", RuntimeRequirements: map[string]string{"go": first.Version}}
	for _, mode := range []string{"none", "allowlist", "default"} {
		spec.NetworkMode = mode
		prep, err := ResolveRuntimePreparation(spec, nil, providers)
		if err != nil || prep.GoSDKDiskSHA256() != GoSDKDisks()[0].SHA256 || prep.Versions["go"] != first.Version {
			t.Fatalf("mode %s: %+v %v", mode, prep, err)
		}
	}
	spec.NetworkMode = "none"
	p, err := ResolveRuntimePreparation(spec, RuntimeInventory{"go": {first.Version}}, providers)
	if err != nil || p.GoArchive != nil {
		t.Fatalf("installed selection: %+v %v", p, err)
	}
	spec.RuntimeRequirements["go"] = "installed"
	if _, err := ResolveRuntimePreparation(spec, nil, providers); err == nil {
		t.Fatal("bundle presented as installed")
	}
	spec.RuntimeRequirements = map[string]string{"go": first.Version, "node": NodeRuntimeCatalog()[0].Version}
	if _, err := ResolveRuntimePreparation(spec, nil, append(providers, NodeRuntimeProviderCapability())); err == nil || !strings.Contains(err.Error(), NodeRuntimeDownloadHost) {
		t.Fatalf("unrelated egress was widened: %v", err)
	}
	for _, invalid := range [][]string{{"go_squashfs_v1:sha256:" + strings.Repeat("0", 64)}, {GoSDKDisks()[0].Capability(), GoRuntimeProviderCapability()}} {
		if _, err := NormalizeRuntimeProviders(map[string][]string{DefaultImage: invalid}); err == nil {
			t.Fatalf("accepted %v", invalid)
		}
	}
}

func TestGoSDKDiskCatalogMatchesAllApprovedReleases(t *testing.T) {
	if err := ValidateGoSDKDisks(); err != nil {
		t.Fatal(err)
	}
	if GoBundleCatalogDigest() == GoRuntimeCatalogDigest() {
		t.Fatal("disk and download identities collide")
	}
	for _, a := range GoRuntimeCatalog() {
		d, ok := GoSDKDiskForArchive(a.SHA256)
		if !ok {
			t.Fatalf("missing disk for Go %s", a.Version)
		}
		spec := RunSpec{NetworkMode: "none", RuntimeRequirements: map[string]string{"go": a.Version}}
		p, err := ResolveRuntimePreparation(spec, nil, []string{d.Capability()})
		if err != nil || p.GoSDKDiskSHA256() != d.SHA256 || p.GoArchive.SHA256 != a.SHA256 {
			t.Fatalf("Go %s: %v, %v", a.Version, p, err)
		}
		if a.DiskSHA256 != "" {
			t.Fatal("disk selection mutated the download catalog")
		}
	}
}

func TestGoSDKPartialAvailability(t *testing.T) {
	disks := GoSDKDisks()
	older, newer := disks[len(disks)-2], disks[len(disks)-1]
	olderOnly := []string{older.Capability()}
	both := []string{older.Capability(), newer.Capability()}
	for _, values := range [][]string{olderOnly, both} {
		if _, err := NormalizeRuntimeProviders(map[string][]string{DefaultImage: values}); err != nil {
			t.Fatal(err)
		}
	}
	for _, values := range [][]string{{older.Capability(), older.Capability()}, {older.Capability(), GoRuntimeProviderCapability()}, {newer.Capability() + "0"}} {
		if _, err := NormalizeRuntimeProviders(map[string][]string{DefaultImage: values}); err == nil {
			t.Fatalf("accepted %v", values)
		}
	}
	catalog := GoRuntimeCatalog()
	spec := RunSpec{NetworkMode: "default", RuntimeRequirements: map[string]string{"go": catalog[len(catalog)-1].Version}}
	if _, err := ResolveRuntimePreparation(spec, nil, olderOnly); err == nil {
		t.Fatal("unavailable exact SDK allowed despite missing disk")
	}
	spec.NetworkMode = "none"
	spec.RuntimeRequirements["go"] = "1"
	for _, test := range []struct {
		providers []string
		want      string
	}{{olderOnly, older.SHA256}, {both, newer.SHA256}} {
		p, err := ResolveRuntimePreparation(spec, nil, test.providers)
		if err != nil || p.GoSDKDiskSHA256() != test.want {
			t.Fatalf("selection: %v %v", p, err)
		}
	}
}

func TestRuntimeRejectionListsWorkerVersions(t *testing.T) {
	inventory := RuntimeInventory{"node": {"18.12.0"}, "go": {"1.27.4"}}
	first := GoSDKDisks()[0]
	for _, tc := range []struct {
		name         string
		requirements map[string]string
		providers    []string
		want, omit   string
	}{
		{"installed only", map[string]string{"node": "16"}, nil, "installed node versions [18.12.0]", "24.15.0"},
		{"archive requires host", map[string]string{"node": "16"}, []string{NodeRuntimeProviderCapability()}, "node archives at nodejs.org [22.0.0 24.15.0 24.22.2]", RuntimeDownloadDenial},
		{"one healthy disk", map[string]string{"go": "1.19"}, []string{first.Capability()}, "Go SDK disks [" + GoRuntimeCatalog()[0].Version + "]", GoRuntimeCatalog()[1].Version},
		{"pnpm node prerequisite", map[string]string{"node": "18.12.0", "pnpm": "11"}, []string{PnpmRuntimeProviderCapability()}, "pnpm archives at registry.npmjs.org [10.33.4 10.34.9 12.", " 11.20.0 12."},
		{"rust release", map[string]string{"rust": "1.72"}, []string{RustRuntimeProviderCapability()}, "rust archives at static.rust-lang.org [1.88.0 1.90.0", "1.88.0 1.88.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := RunSpec{NetworkMode: "none", RuntimeRequirements: tc.requirements}
			reasons := RuntimePreparationMismatchReasons(spec, inventory, tc.providers)
			if len(reasons) != 1 || !strings.Contains(reasons[0], tc.want) || strings.Contains(reasons[0], tc.omit) {
				t.Fatalf("unexpected rejection: %v", reasons)
			}
		})
	}
}
