package preflightapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// RuntimeDownloadDenial precedes the provider host in worker capability reasons.
const RuntimeDownloadDenial = "approved SDK preparation needs existing network policy to allow "

const GoArchiveRuntimeProvider = "go_archive_v1"
const GoRuntimeDownloadHost = "dl.google.com"

// RuntimeArchive is a release-reviewed immutable provider input. Callers may
// request runtime constraints, but may not choose URLs, checksums or archives.
// The approved archives live in runtime_catalog.json; Go entries come from
// https://go.dev/dl/?mode=json and its signed dl.google.com archives.
type RuntimeArchive struct {
	// DiskSHA256 identifies the selected read-only SDK. Only set during resolution.
	DiskSHA256 string `json:"disk_sha256,omitempty"`
	Version    string `json:"version"`
	OS         string `json:"os"`
	Arch       string `json:"arch"`
	URL        string `json:"url"`
	SHA256     string `json:"sha256"`
	SizeBytes  int64  `json:"size_bytes"`
	Runtime    string `json:"runtime,omitempty"`
	SHA512     string `json:"sha512,omitempty"`
}

func GoRuntimeProviderCapability() string {
	return GoArchiveRuntimeProvider + ":sha256:" + GoRuntimeCatalogDigest()
}

func (p RuntimePreparation) GoSDKDiskSHA256() string {
	if p.GoArchive != nil {
		return p.GoArchive.DiskSHA256
	}
	return ""
}

func GoRuntimeCatalog() []RuntimeArchive {
	return append([]RuntimeArchive(nil), goRuntimeCatalog...)
}
func GoRuntimeCatalogDigest() string {
	payload := struct {
		Schema   string           `json:"schema"`
		Provider string           `json:"provider"`
		Archives []RuntimeArchive `json:"archives"`
	}{Schema: "readyci.go_runtime_catalog.v1", Provider: GoArchiveRuntimeProvider, Archives: GoRuntimeCatalog()}
	encoded, _ := json.Marshal(payload)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// RustArchives, when set, are the component archives of the one Rust toolchain
// to download, in catalog order. Its Cargo is part of it and reports the same
// version, so Versions names that release for whichever of Rust and Cargo the
// run requires.
type RuntimePreparation struct {
	Versions          map[string]string
	GoArchive         *RuntimeArchive
	NodeArchive       *RuntimeArchive
	PnpmArchive       *RuntimeArchive
	PnpmNativeArchive *RuntimeArchive
	RustArchives      []RuntimeArchive
}

func (preparation RuntimePreparation) Artifacts() []RuntimeArchive {
	var archives []RuntimeArchive
	for _, archive := range []*RuntimeArchive{preparation.GoArchive, preparation.NodeArchive, preparation.PnpmArchive, preparation.PnpmNativeArchive} {
		if archive != nil {
			archives = append(archives, *archive)
		}
	}
	return append(archives, preparation.RustArchives...)
}

// RuntimePreparationDownloadAllowed is deliberately the same fixed origin the
// provider uses. A declaration never adds egress to the sealed run policy.
func RuntimePreparationDownloadAllowed(spec RunSpec) bool {
	return RuntimePreparationHostAllowed(spec, GoRuntimeDownloadHost)
}

// RuntimePreparationHostAllowed only inspects the sealed network policy. A
// provider must never add its download origin to that policy itself.
func RuntimePreparationHostAllowed(spec RunSpec, origin string) bool {
	switch strings.TrimSpace(spec.NetworkMode) {
	case "default":
		return true
	case "allowlist":
		for _, host := range spec.NetworkAllowlist {
			if strings.EqualFold(strings.TrimSpace(host), origin) {
				return true
			}
		}
	}
	return false
}

func NormalizeRuntimeProviders(providers map[string][]string) (map[string][]string, error) {
	if len(providers) > 64 {
		return nil, fmt.Errorf("too many image runtime providers")
	}
	result := make(map[string][]string, len(providers))
	for image, values := range providers {
		if image == "" || len(image) > 256 || strings.TrimSpace(image) != image || strings.ContainsAny(image, "\x00\r\n") {
			return nil, fmt.Errorf("invalid runtime provider image")
		}
		known := map[string]bool{GoRuntimeProviderCapability(): true, NodeRuntimeProviderCapability(): true, PnpmRuntimeProviderCapability(): true, RustRuntimeProviderCapability(): true}
		for _, d := range goSDKDisks {
			known[d.Capability()] = true
		}
		if len(values) == 0 || len(values) > len(known) {
			return nil, fmt.Errorf("invalid runtime providers for image %s", image)
		}
		seen := map[string]bool{}
		for _, provider := range values {
			if seen[provider] || !known[provider] {
				return nil, fmt.Errorf("unsupported runtime provider %q", provider)
			}
			seen[provider] = true
		}
		if seen[GoRuntimeProviderCapability()] && hasGoDisk(values) {
			return nil, fmt.Errorf("multiple Go archive sources for image %s", image)
		}
		result[image] = append([]string(nil), values...)
		sort.Strings(result[image])
	}
	if len(result) == 0 {
		return nil, nil
	}
	return result, nil
}
func CloneRuntimeProviders(providers map[string][]string) map[string][]string {
	if providers == nil {
		return nil
	}
	result := make(map[string][]string, len(providers))
	for image, values := range providers {
		result[image] = append([]string(nil), values...)
	}
	return result
}

// ResolveRuntimePreparation first uses installed versions. A missing numeric
// constraint may select the highest approved satisfying archive, deterministically.
// The installed keyword never turns into a download or selects a moving default.
func ResolveRuntimePreparation(spec RunSpec, inventory RuntimeInventory, providers []string) (RuntimePreparation, error) {
	requirements, err := NormalizeRuntimeRequirements(spec.RuntimeRequirements)
	if err != nil {
		return RuntimePreparation{}, err
	}
	result := RuntimePreparation{Versions: map[string]string{}}
	var names []string
	for name := range requirements {
		names = append(names, name)
	}
	sort.Strings(names)
	// A broader allowlist cannot fix an unsatisfiable version, integrity pin
	// or Node prerequisite. Resolve them all before suggesting a policy change.
	var networkErr error
	for _, name := range names {
		requirement := requirements[name]
		if name == "rust" || name == "cargo" {
			continue // One toolchain; resolved together below.
		}
		installed, err := SelectRuntimeVersions(map[string]string{name: requirement}, inventory)
		if err == nil {
			result.Versions[name] = installed[name]
			continue
		}
		if requirement == "installed" {
			return RuntimePreparation{}, err
		}
		var capability, origin, catalogDigest string
		var catalog []RuntimeArchive
		bundled := name == "go" && hasGoDisk(providers)
		switch name {
		case "go":
			capability, origin, catalogDigest, catalog = GoRuntimeProviderCapability(), GoRuntimeDownloadHost, GoRuntimeCatalogDigest(), GoRuntimeCatalog()
		case "node":
			capability, origin, catalogDigest, catalog = NodeRuntimeProviderCapability(), NodeRuntimeDownloadHost, NodeRuntimeCatalogDigest(), NodeRuntimeCatalog()
		case "pnpm":
			capability, origin, catalogDigest, catalog = PnpmRuntimeProviderCapability(), PnpmRuntimeDownloadHost, PnpmRuntimeCatalogDigest(), PnpmRuntimeCatalog()
		default:
			return RuntimePreparation{}, err
		}
		if !bundled && !runtimeProviderPresent(providers, capability) {
			return RuntimePreparation{}, fmt.Errorf("runtime %s requires %s; selected image has no matching installed toolchain or approved %s archive provider; installed %s versions %v", name, requirement, name, name, inventory[name])
		}
		if !bundled && networkErr == nil && !RuntimePreparationHostAllowed(spec, origin) {
			networkErr = fmt.Errorf("runtime %s requires %s; "+RuntimeDownloadDenial+"%s", name, requirement, origin)
		}
		// Sorted requirements resolve Node before pnpm. With no Node
		// selection, the launcher uses the image default.
		if name == "pnpm" && result.Versions["node"] == "" && len(inventory["node"]) > 0 {
			result.Versions["node"] = inventory["node"][0]
		}
		var chosen *RuntimeArchive
		var prerequisiteErr error
		for _, artifact := range catalog {
			if !artifact.matchesRuntime(name, requirement) {
				continue
			}
			if bundled {
				disk, ok := GoSDKDiskForArchive(artifact.SHA256)
				if !ok || !runtimeProviderPresent(providers, disk.Capability()) {
					continue
				}
				artifact.DiskSHA256 = disk.SHA256
			}
			if name == "pnpm" {
				if err := checkPnpmArchiveNode(artifact.Version, result.Versions["node"]); err != nil {
					prerequisiteErr = err
					continue
				}
			}
			candidate, _ := parseRuntimeVersion(artifact.Version)
			if chosen != nil {
				current, _ := parseRuntimeVersion(chosen.Version)
				if compareRuntimeVersions(candidate, current) <= 0 {
					continue
				}
			}
			selected := artifact
			chosen = &selected
			result.Versions[name] = artifact.Version
		}
		if chosen == nil {
			options := runtimeVersionOptions(name, inventory[name], catalog, origin, providers, result.Versions["node"])
			if prerequisiteErr != nil {
				return RuntimePreparation{}, fmt.Errorf("%w; %s", prerequisiteErr, options)
			}
			if bundled {
				return RuntimePreparation{}, fmt.Errorf("no available approved Go SDK disk satisfies %s; %s", requirement, options)
			}
			return RuntimePreparation{}, fmt.Errorf("runtime %s requires %s; no reviewed %s archive in catalog %s satisfies its version and integrity; %s", name, requirement, name, catalogDigest, options)
		}
		switch name {
		case "go":
			result.GoArchive = chosen
		case "node":
			result.NodeArchive = chosen
		case "pnpm":
			result.PnpmArchive = chosen
			for _, artifact := range catalog {
				if artifact.Runtime == "pnpm-native" && artifact.Version == chosen.Version {
					selected := artifact
					result.PnpmNativeArchive = &selected
				}
			}
		}
	}
	if err := resolveRustToolchain(spec, requirements, inventory, providers, &result); err != nil {
		return RuntimePreparation{}, err
	}
	if networkErr != nil {
		return RuntimePreparation{}, networkErr
	}
	return result, nil
}

// runtimeVersionOptions describes sources on this worker, not a policy change.
// Downloads still require the named host. Only advertised disks work offline.
func runtimeVersionOptions(name string, installed []string, catalog []RuntimeArchive, host string, providers []string, node string) string {
	source := name + " archives at " + host
	disks := name == "go" && hasGoDisk(providers)
	if disks {
		source = "Go SDK disks"
	}
	var versions []string
	for _, a := range catalog {
		switch {
		case disks:
			disk, ok := GoSDKDiskForArchive(a.SHA256)
			if !ok || !runtimeProviderPresent(providers, disk.Capability()) {
				continue
			}
		case name == "pnpm":
			if a.Runtime != "pnpm" || checkPnpmArchiveNode(a.Version, node) != nil {
				continue
			}
		case name == "rust" && a.Runtime != RustRuntimeArchiveKinds[0]:
			continue
		}
		versions = append(versions, a.Version)
	}
	return fmt.Sprintf("installed %s versions %v; %s %v", name, installed, source, versions)
}

func (a RuntimeArchive) matchesRuntime(name, requirement string) bool {
	if a.Runtime != "" && a.Runtime != name {
		return false
	}
	if version, digest, pinned := PackageManagerIntegrityRequirement(requirement); pinned {
		return a.Version == version && a.SHA512 == digest
	}
	return RuntimeVersionSatisfies(a.Version, requirement)
}

func pnpmNodeRequirement(version string) string {
	// pnpm 11 runs as JavaScript. Version 12 uses its native companion
	// and only needs Node for the launcher.
	major, _, _ := strings.Cut(version, ".")
	switch major {
	case "10":
		return ">=18.12"
	case "11":
		return ">=22.13"
	case "12":
		return ">=18"
	default:
		return ""
	}
}

func checkPnpmArchiveNode(version, node string) error {
	required := pnpmNodeRequirement(version)
	if required == "" {
		return fmt.Errorf("unrecognized pnpm archive version %s", version)
	}
	if !RuntimeVersionSatisfies(node, required) {
		return fmt.Errorf("approved pnpm %s preparation requires a selected or installed Node.js version %s", version, required)
	}
	return nil
}

func runtimeProviderPresent(providers []string, required string) bool {
	for _, provider := range providers {
		if provider == required {
			return true
		}
	}
	return false
}
func RuntimePreparationMismatchReasons(spec RunSpec, inventory RuntimeInventory, providers []string) []string {
	if _, err := ResolveRuntimePreparation(spec, inventory, providers); err != nil {
		return []string{err.Error()}
	}
	return nil
}
