package preflightapi

// BlockedRuntimeArchiveHosts lists reviewed download origins excluded by a
// resolved check's policy. Local plans have no worker inventory. Only hosted
// preparation can say whether any of these downloads will actually be needed.
func BlockedRuntimeArchiveHosts(spec RunSpec) map[string]string {
	req := spec.RuntimeRequirements
	if len(req) == 0 || spec.NetworkMode == "default" {
		return nil
	}
	blocked := make(map[string]string)
	for _, provider := range []struct {
		name, host string
		catalog    []RuntimeArchive
	}{
		{"go", GoRuntimeDownloadHost, goRuntimeCatalog},
		{"node", NodeRuntimeDownloadHost, nodeRuntimeCatalog},
		{"pnpm", PnpmRuntimeDownloadHost, pnpmRuntimeCatalog},
	} {
		constraint := req[provider.name]
		if constraint == "" || constraint == "installed" || RuntimePreparationHostAllowed(spec, provider.host) {
			continue
		}
		for _, archive := range provider.catalog {
			if !archive.matchesRuntime(provider.name, constraint) {
				continue
			}
			if provider.name == "pnpm" && !pnpmNodePossible(archive.Version, req["node"]) {
				continue
			}
			blocked[provider.name] = provider.host
			break
		}
	}
	if rustArchiveRequested(req) && !RuntimePreparationHostAllowed(spec, RustRuntimeDownloadHost) && selectRustArchiveVersion(req) != "" {
		blocked["rust"] = RustRuntimeDownloadHost
	}
	return blocked
}

func pnpmNodePossible(version, node string) bool {
	required, _, err := parseRuntimeRequirement(pnpmNodeRequirement(version))
	if err != nil {
		return false
	}
	if node == "" || node == "installed" {
		return true
	}
	declared, _, err := parseRuntimeRequirement(node)
	return err == nil && runtimeRequirementsOverlap(declared, required)
}
