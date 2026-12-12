package cvat

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const manifestFile = "manifest.json"

type archive struct {
	Image  string `json:"image_id"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}
type manifest struct {
	Version  int                `json:"version"`
	Project  string             `json:"project"`
	Archives map[string]archive `json:"archives"`
}

// readManifest loads a version-one manifest and checks it against the target service images.
func readManifest(b *storage, p *project) (manifest, error) {
	var m manifest
	f, err := b.open(manifestFile)
	if err != nil {
		return m, err
	}
	defer f.Close()
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return m, err
	}
	if len(data) > limit {
		return m, errors.New("manifest exceeds 64 KiB")
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, err
	}
	if m.Version != 1 || len(m.Archives) != len(volumes) {
		return m, errors.New("unsupported or incomplete cvatctl backup manifest")
	}
	for _, v := range volumes {
		a := m.Archives[v.file]
		if a.Image != p.targets[v.file].image {
			return m, fmt.Errorf("image mismatch for %s: backup %q, target %q", v.service, a.Image, p.targets[v.file].image)
		}
		digest, err := hex.DecodeString(a.SHA256)
		if err != nil || len(digest) != sha256.Size || a.Size <= 0 {
			return m, fmt.Errorf("invalid checksum or size for %s", v.file)
		}
	}
	return m, nil
}
