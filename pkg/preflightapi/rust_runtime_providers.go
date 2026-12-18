package preflightapi

import (
	"fmt"
	"strings"
)

const RustArchiveRuntimeProvider = "rust_archive_v1"
const RustRuntimeDownloadHost = "static.rust-lang.org"

// RustRuntimeArchiveKinds are the component archives of one Rust toolchain, in
// catalog order. They match what the runner image installs for its own
// toolchains: the compiler, the standard library, Cargo, Clippy, rustfmt and
// the LLVM tools that coverage needs. A toolchain is the six archives of one
// Rust release; no installer runs, the worker assembles them.
var RustRuntimeArchiveKinds = []string{"rustc", "rust-std", "cargo", "clippy", "rustfmt", "llvm-tools"}

// Rust archives live in runtime_catalog.json. Each entry's SHA-256 is the one
// in the release's channel manifest, which Rust signs. A toolchain's Cargo is
// built with it and reports the release's own version, patch included, so a
// requirement on Cargo is a requirement on which release is chosen.

func RustRuntimeCatalog() []RuntimeArchive {
	return append([]RuntimeArchive(nil), rustRuntimeCatalog...)
}

func RustRuntimeCatalogDigest() string {
	return runtimeArchiveCatalogDigest(RustArchiveRuntimeProvider, RustRuntimeCatalog())
}

func RustRuntimeProviderCapability() string {
	return RustArchiveRuntimeProvider + ":sha256:" + RustRuntimeCatalogDigest()
}

// RustToolchainArchives returns the archives of one reviewed Rust release in
// kind order, or nil when the catalog does not hold that release.
func RustToolchainArchives(version string) []RuntimeArchive {
	var archives []RuntimeArchive
	for _, archive := range rustRuntimeCatalog {
		if archive.Version == version {
			archives = append(archives, archive)
		}
	}
	return archives
}

// resolveRustToolchain resolves the Rust and Cargo requirements as one choice
// of toolchain, because that is what they are: the installed toolchain when it
// satisfies both, otherwise the newest reviewed release that does. Judging
// Cargo apart from the Rust it comes with can accept a Cargo version the check
// excludes, or reject a pair the catalog holds.
func resolveRustToolchain(spec RunSpec, requirements map[string]string, inventory RuntimeInventory, providers []string, result *RuntimePreparation) error {
	required := map[string]string{}
	for _, name := range []string{"rust", "cargo"} {
		if requirement, ok := requirements[name]; ok {
			required[name] = requirement
		}
	}
	if len(required) == 0 {
		return nil
	}
	installed, installedErr := SelectRuntimeVersions(required, inventory)
	if installedErr == nil {
		for name, version := range installed {
			result.Versions[name] = version
		}
		return nil
	}
	if !rustArchiveRequested(required) {
		return installedErr
	}
	describe := func() string {
		var parts []string
		for _, name := range []string{"rust", "cargo"} {
			if requirement, ok := required[name]; ok {
				parts = append(parts, "runtime "+name+" requires "+requirement)
			}
		}
		return strings.Join(parts, " and ")
	}
	if !runtimeProviderPresent(providers, RustRuntimeProviderCapability()) {
		return fmt.Errorf("%s; selected image has no matching installed toolchain or approved rust archive provider; installed rust versions %v", describe(), inventory["rust"])
	}
	chosen := selectRustArchiveVersion(required)
	if chosen == "" {
		options := runtimeVersionOptions("rust", inventory["rust"], rustRuntimeCatalog, RustRuntimeDownloadHost, providers, "")
		return fmt.Errorf("%s; no reviewed rust archive in catalog %s satisfies it; %s", describe(), RustRuntimeCatalogDigest(), options)
	}
	if !RuntimePreparationHostAllowed(spec, RustRuntimeDownloadHost) {
		return fmt.Errorf("%s; "+RuntimeDownloadDenial+"%s", describe(), RustRuntimeDownloadHost)
	}
	result.RustArchives = RustToolchainArchives(chosen)
	for name := range required {
		result.Versions[name] = chosen
	}
	return nil
}

// An installed Cargo follows the requested Rust toolchain. On its own it
// selects the image default, as does an installed Rust selector.
func rustArchiveRequested(required map[string]string) bool {
	rust, cargo := required["rust"], required["cargo"]
	return rust != "installed" && (rust != "" || cargo != "" && cargo != "installed")
}

func selectRustArchiveVersion(required map[string]string) string {
	chosen := ""
	for _, archive := range rustRuntimeCatalog {
		if archive.Runtime != RustRuntimeArchiveKinds[0] {
			continue
		}
		rust, cargo := required["rust"], required["cargo"]
		if rust != "" && !RuntimeVersionSatisfies(archive.Version, rust) ||
			cargo != "" && !RuntimeVersionSatisfies(archive.Version, cargo) {
			continue
		}
		candidate, _ := parseRuntimeVersion(archive.Version)
		current, _ := parseRuntimeVersion(chosen)
		if chosen == "" || compareRuntimeVersions(candidate, current) > 0 {
			chosen = archive.Version
		}
	}
	return chosen
}
