package preflightapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
)

// Each disk is a separate release input derived from an approved Go tarball.
// Disk pins are reviewed independently of the upstream catalog refresh.
type GoSDKDisk struct {
	ArchiveSHA256 string `json:"archive_sha256"`
	SHA256        string `json:"sha256"`
	SizeBytes     int64  `json:"size_bytes"`
}

func GoSDKDisks() []GoSDKDisk { return slices.Clone(goSDKDisks) }

func GoSDKDiskForArchive(sha string) (GoSDKDisk, bool) {
	for _, disk := range goSDKDisks {
		if disk.ArchiveSHA256 == sha {
			return disk, true
		}
	}
	return GoSDKDisk{}, false
}

// ValidateGoSDKDisks also guards against a catalog refresh missing its disk
// review. The review tool can still generate new pins from that catalog.
func ValidateGoSDKDisks() error {
	if len(goSDKDisks) != len(goRuntimeCatalog) {
		return fmt.Errorf("Go SDK disk catalog is incomplete")
	}
	seen := map[string]bool{}
	for i, d := range goSDKDisks {
		if d.ArchiveSHA256 != goRuntimeCatalog[i].SHA256 || !runtimeArchiveSHA256.MatchString(d.SHA256) || seen[d.SHA256] || d.SizeBytes <= 0 || d.SizeBytes > 1<<30 || d.SizeBytes%4096 != 0 {
			return fmt.Errorf("invalid Go SDK disk for %s", goRuntimeCatalog[i].Version)
		}
		seen[d.SHA256] = true
	}
	return nil
}

// Every available version has its own capability under the approved release.
func (d GoSDKDisk) Capability() string {
	return "go_squashfs_v1:sha256:" + GoBundleCatalogDigest() + ":" + d.SHA256
}

func hasGoDisk(providers []string) bool {
	for _, d := range goSDKDisks {
		if runtimeProviderPresent(providers, d.Capability()) {
			return true
		}
	}
	return false
}

func GoBundleCatalogDigest() string { return goBundleCatalogDigest }

var goBundleCatalogDigest = func() string {
	payload, _ := json.Marshal(struct {
		Schema  string      `json:"schema"`
		Catalog string      `json:"catalog"`
		Disks   []GoSDKDisk `json:"disks"`
	}{"readyci.go_squashfs.v1", GoRuntimeCatalogDigest(), goSDKDisks})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}()
