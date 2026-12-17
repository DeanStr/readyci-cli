package verificationplan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

type dependencyWarmRuntimeGroup struct {
	requirements map[string]string
	targets      []string
}

// Group identical effective declarations so neither version selection nor cache
// identity depends on which other checks happen to be selected. Standalone warm
// sessions and later offline consumers must address the same dependency files.
func dependencyWarmRuntimeGroups(warm map[string]string, targets []CheckPlan) ([]dependencyWarmRuntimeGroup, error) {
	var pending []dependencyWarmRuntimeGroup
	for _, target := range targets {
		requirements, err := mergeDependencyWarmRequirements(warm, target.Run.RuntimeRequirements)
		if err != nil {
			return nil, fmt.Errorf("dependency warm runtime requirements for %s: %w", target.Name, err)
		}
		pending = append(pending, dependencyWarmRuntimeGroup{requirements: requirements, targets: []string{target.Name}})
	}
	sort.Slice(pending, func(i, j int) bool {
		if a, b := pending[i].key(), pending[j].key(); a != b {
			return a < b
		}
		return pending[i].targets[0] < pending[j].targets[0]
	})
	var groups []dependencyWarmRuntimeGroup
	for _, target := range pending {
		last := len(groups) - 1
		if last >= 0 && groups[last].key() == target.key() {
			groups[last].targets = append(groups[last].targets, target.targets...)
		} else {
			groups = append(groups, target)
		}
	}
	return groups, nil
}

func mergeDependencyWarmRequirements(left, right map[string]string) (map[string]string, error) {
	left, err := preflightapi.NormalizeRuntimeRequirements(left)
	if err != nil {
		return nil, err
	}
	right, err = preflightapi.NormalizeRuntimeRequirements(right)
	if err != nil {
		return nil, err
	}
	for _, side := range [][2]map[string]string{{left, right}, {right, left}} {
		declared, other := side[0], side[1]
		if declared["cargo"] == "installed" && declared["rust"] == "" && other["rust"] != "" && other["rust"] != "installed" {
			return nil, fmt.Errorf("standalone cargo: installed cannot share a dependency cache with numeric rust %q", other["rust"])
		}
	}
	// A Cargo declaration paired with Rust accepts the Cargo shipped in
	// that toolchain. A standalone installed Cargo selects the image default.
	bundledCargo := (left["cargo"] == "installed" && left["rust"] != "") || (right["cargo"] == "installed" && right["rust"] != "")
	// Repeated consumers must not exhaust the bounded comparator grammar.
	for name, value := range right {
		if previous := left[name]; previous != "" {
			// "installed" selects the image default. A numeric constraint can
			// select another release, and the planner has no image inventory
			// with which to prove the default satisfies that constraint.
			if previous != value && (previous == "installed" || value == "installed") && !(name == "cargo" && bundledCargo) {
				return nil, fmt.Errorf("cannot combine installed and numeric %s requirements across dependency preparation and its consumer", name)
			}
			if preflightapi.RuntimeRequirementImplies(previous, value) {
				delete(right, name)
			} else if preflightapi.RuntimeRequirementImplies(value, previous) {
				delete(left, name)
			}
		}
	}
	return preflightapi.MergeRuntimeRequirements(left, right)
}

// BindConsumerRuntimes selects the same compatible constraints for capability
// preview and execution. Only the installer needs its preparation-only SDKs.
func BindConsumerRuntimes(name string, declared, prepared map[string]string) (map[string]string, error) {
	for runtime, required := range declared {
		if !preflightapi.RuntimeRequirementImplies(prepared[runtime], required) {
			return nil, fmt.Errorf("dependency preparation for check %q does not satisfy runtime %s %s", name, runtime, required)
		}
	}
	return preparedConsumerRuntimes(declared, prepared), nil
}

// Consumer runtimes inherit the constraints used to prepare their cache. Rust
// and Cargo execute from one toolchain, so either declaration selects both
// constraints when preparation supplied them.
func preparedConsumerRuntimes(declared, prepared map[string]string) map[string]string {
	if len(declared) == 0 {
		return nil
	}
	usesRust := declared["rust"] != "" || declared["cargo"] != ""
	selected := make(map[string]string, len(declared))
	for name, required := range prepared {
		if declared[name] != "" || usesRust && (name == "rust" || name == "cargo") {
			selected[name] = required
		}
	}
	return selected
}

func (group dependencyWarmRuntimeGroup) key() string {
	encoded, _ := json.Marshal(group.requirements)
	return string(encoded)
}

func (group dependencyWarmRuntimeGroup) digest() string {
	digest := sha256.Sum256([]byte(group.key()))
	return hex.EncodeToString(digest[:12])
}

func (group dependencyWarmRuntimeGroup) description() string {
	var names []string
	for name := range group.requirements {
		names = append(names, name)
	}
	sort.Strings(names)
	var descriptions []string
	for _, name := range names {
		descriptions = append(descriptions, name+"="+group.requirements[name])
	}
	description := strings.Join(descriptions, "; ")
	if len(description) > 64 {
		description = description[:61] + "..."
	}
	return description
}
