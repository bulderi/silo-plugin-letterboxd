// Package catalogindex builds the plugin repository index (index.json) that a
// Silo server reads when an administrator adds this repository under
// Plugins > Catalog. Silo then downloads the binary for its platform, checks
// its SHA-256, and offers new versions as updates.
package catalogindex

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	publicmanifest "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

// The index mirrors Silo's RepositoryIndex, CatalogPackage, and PlatformBinary
// (internal/plugins/catalog_service.go). Silo decodes it with encoding/json
// straight into the protobuf manifest type, so the manifest is written the
// same way: snake_case field names and numeric enum values. A manifest copied
// from manifest.json, with enum names as strings, would not decode.

// Index is a plugin repository index.
type Index struct {
	Plugins []Package `json:"plugins"`
}

// Package is one plugin release in the index.
type Package struct {
	Manifest     *pluginv1.PluginManifest `json:"manifest"`
	RepoURL      string                   `json:"repo_url,omitempty"`
	ChecksumsURL string                   `json:"checksums_url,omitempty"`
	BundleURL    string                   `json:"bundle_url,omitempty"`
	Binaries     map[string]Binary        `json:"binaries,omitempty"`
}

// Binary is one platform's release asset.
type Binary struct {
	URL      string `json:"url"`
	Checksum string `json:"checksum"`
}

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// Options describes one release.
type Options struct {
	// ManifestJSON is the repository's manifest.json.
	ManifestJSON []byte
	// Repository is the GitHub repository in owner/name form.
	Repository string
	// Tag is the release tag, which must be "v" plus the manifest version.
	Tag string
	// DistDir holds plugin-<os>-<arch> binaries and plugin.sigstore.json.
	DistDir string
}

// Build creates the index for one release. It refuses a release whose tag does
// not match the manifest or that lacks a binary or the signature bundle. The
// release workflow has checked the binaries against the signed checksums.
func Build(opts Options) (*Index, error) {
	if !repoPattern.MatchString(opts.Repository) || strings.Contains(opts.Repository, "..") {
		return nil, fmt.Errorf("repository %q must be in owner/name form", opts.Repository)
	}
	manifest, err := publicmanifest.Load(opts.ManifestJSON)
	if err != nil {
		return nil, fmt.Errorf("load manifest: %w", err)
	}
	if want := "v" + manifest.GetVersion(); opts.Tag != want {
		return nil, fmt.Errorf("tag %q does not match manifest version %q", opts.Tag, manifest.GetVersion())
	}
	root, err := os.OpenRoot(opts.DistDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	base := "https://github.com/" + opts.Repository + "/releases/download/" + url.PathEscape(opts.Tag) + "/"
	binaries := map[string]Binary{}
	for _, platform := range manifest.GetSupportedPlatforms() {
		key := platform.GetOs() + "/" + platform.GetArch()
		if _, dup := binaries[key]; dup {
			return nil, fmt.Errorf("manifest declares platform %s twice", key)
		}
		name := "plugin-" + platform.GetOs() + "-" + platform.GetArch()
		checksum, err := fileSHA256(root, name)
		if err != nil {
			return nil, err
		}
		binaries[key] = Binary{URL: base + name, Checksum: checksum}
	}
	if len(binaries) == 0 {
		return nil, fmt.Errorf("manifest declares no supported platforms")
	}
	bundleInfo, err := root.Stat("plugin.sigstore.json")
	if err != nil {
		return nil, err
	}
	if bundleInfo.IsDir() || bundleInfo.Size() == 0 {
		return nil, fmt.Errorf("plugin.sigstore.json must be a non-empty file")
	}

	// The checksum belongs to each platform binary; the manifest's own field
	// is a build-time placeholder.
	manifest.Checksum = ""
	return &Index{Plugins: []Package{{
		Manifest:     manifest,
		RepoURL:      "https://github.com/" + opts.Repository,
		ChecksumsURL: base + "checksums.txt",
		BundleURL:    base + "plugin.sigstore.json",
		Binaries:     binaries,
	}}}, nil
}

// Marshal writes the index as indented JSON with a trailing newline.
func (i *Index) Marshal() ([]byte, error) {
	data, err := json.MarshalIndent(i, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func fileSHA256(root *os.Root, name string) (string, error) {
	file, err := root.Open(name)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
