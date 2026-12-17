package verificationplan

import (
	"fmt"
	"sort"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/config"
	"github.com/DeanStr/readyci-cli/pkg/syncbundle"
)

// Preparation and consumption may declare different views of one canonical
// snapshot. Change selection still belongs to the session, not to each view.
func ValidateDependencySourceScope(warm, target CheckPlan) error {
	warmMode, err := syncbundle.NormalizeChangeMode(warm.Run.ChangeMode)
	if err != nil {
		return err
	}
	targetMode, err := syncbundle.NormalizeChangeMode(target.Run.ChangeMode)
	if err != nil {
		return err
	}
	if warmMode != targetMode {
		return fmt.Errorf("dependency check %q and consumer %q require different change modes; one session must use one exact workspace", warm.Name, target.Name)
	}
	return nil
}

// WarmNetworkPolicy keeps manual and automatic preparation on the same
// explicit profile. An empty override would inherit the installer's hosts.
func WarmNetworkPolicy(cfg config.ProjectConfig) (string, string, error) {
	mode := strings.TrimSpace(cfg.Network.WarmMode)
	if mode == "" {
		return "", "", fmt.Errorf("dependency warming requires an explicit network.warm_mode; use allowlist with network.warm_allowlist on public deployments, or default only on local/private deployments")
	}
	if mode == "allowlist" && len(cfg.Network.WarmAllowlist) == 0 {
		return "", "", fmt.Errorf("network.warm_mode=allowlist requires network.warm_allowlist")
	}
	return mode, strings.Join(cfg.Network.WarmAllowlist, ","), nil
}

// DependencyWarmPlansForChecks resolves each consumer's installer from trusted
// configuration. Callers cannot substitute a warm command, source scope or SDK.
func DependencyWarmPlansForChecks(cfg config.ProjectConfig, targets []CheckPlan, options ResolveOptions) ([]CheckPlan, error) {
	groups := map[string][]CheckPlan{}
	for _, target := range targets {
		name, err := config.DependencyCheckFor(cfg, target.Name)
		if err != nil {
			return nil, err
		}
		if name == "" || target.Run.CacheMode == "ephemeral" {
			continue
		}
		groups[name] = append(groups[name], target)
	}
	if len(groups) == 0 {
		return nil, nil
	}
	mode, hosts, err := WarmNetworkPolicy(cfg)
	if err != nil {
		return nil, err
	}
	options.NetworkMode = mode
	options.NetworkAllowlist = hosts
	names := make([]string, 0, len(groups))
	for name := range groups {
		names = append(names, name)
	}
	sort.Strings(names)
	var plans []CheckPlan
	for _, name := range names {
		warm, err := ResolveCheck(name, cfg, options)
		if err != nil {
			return nil, fmt.Errorf("dependency_check %q: %w", name, err)
		}
		secrets := false
		warm.Run.SecretsRequested = &secrets
		resolved, err := DependencyWarmPlansForTargets(warm, groups[name])
		if err != nil {
			return nil, err
		}
		plans = append(plans, resolved...)
	}
	return plans, nil
}
