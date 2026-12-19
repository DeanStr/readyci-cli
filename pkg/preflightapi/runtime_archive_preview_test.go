package preflightapi

import (
	"maps"
	"strings"
	"testing"
)

func TestBlockedRuntimeArchiveHosts(t *testing.T) {
	for _, tc := range []struct {
		name    string
		req     map[string]string
		allowed []string
		want    map[string]string
	}{
		{"offline", map[string]string{"ruby": "3.4.6", "go": "1.23", "node": "24", "pnpm": "12.3.4"}, nil,
			map[string]string{"go": "dl.google.com", "node": "nodejs.org", "pnpm": "registry.npmjs.org"}},
		{"allowlist", map[string]string{"go": "1.26", "rust": "1.90.0", "cargo": "installed"}, []string{"DL.GOOGLE.COM", "static.rust-lang.org.example.org"},
			map[string]string{"rust": "static.rust-lang.org"}},
		{"cargo alone", map[string]string{"cargo": "1.88"}, nil, map[string]string{"rust": "static.rust-lang.org"}},
		{"installed", map[string]string{"go": "installed", "rust": "installed", "cargo": "1.90.0", "pnpm": "installed"}, nil, nil},
		{"unavailable", map[string]string{"go": "99", "node": "99", "rust": ">=1.88", "cargo": "99"}, nil, nil},
		{"integrity", map[string]string{"pnpm": "11.3.0+sha512." + strings.Repeat("0", 128)}, nil, nil},
		{"incompatible node", map[string]string{"pnpm": "11.20.0", "node": "<22.13"}, nil, map[string]string{"node": "nodejs.org"}},
		{"possible installed node", map[string]string{"pnpm": "11.20.0", "node": "22"}, nil, map[string]string{"node": "nodejs.org", "pnpm": "registry.npmjs.org"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := RunSpec{NetworkMode: "none", RuntimeRequirements: tc.req}
			if tc.allowed != nil {
				spec.NetworkMode, spec.NetworkAllowlist = "allowlist", tc.allowed
			}
			if got := BlockedRuntimeArchiveHosts(spec); !maps.Equal(got, tc.want) {
				t.Errorf("blocked %v, want %v", got, tc.want)
			}
			spec.NetworkMode = "default"
			if got := BlockedRuntimeArchiveHosts(spec); len(got) != 0 {
				t.Errorf("unexpected blocked hosts under default policy: %v", got)
			}
		})
	}
}
