package plugindom

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
)

// Where a plugin's files appear in FileHashes.
const (
	FileWASM             = "backend/backend.wasm"
	FileManifest         = "backend/plugin.json"
	FileMigrationsPrefix = "backend/migrations/"
	FileFrontendPrefix   = "frontend/"
	FileMCPPrefix        = "mcp/"
)

// FileHashes is the SHA-256 (hex) of every file of an installed plugin, by path:
// backend/…, frontend/… and mcp/…. It is recorded when the plugin is installed,
// and only a plugin with exactly these files is loaded.
type FileHashes map[string]string

// Digest is one SHA-256 over the whole list: of the lines "<hash>  <path>",
// sorted by path. scripts/plugin-files-sha256.sh prints the same.
func (h FileHashes) Digest() string {
	sum := sha256.New()
	for _, path := range slices.Sorted(maps.Keys(h)) {
		_, _ = fmt.Fprintf(sum, "%s  %s\n", h[path], path)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// Validate refuses a list that is not one of SHA-256 sums of plugin files.
func (h FileHashes) Validate() error {
	for path, sum := range h {
		if !IsSHA256(sum) {
			return fmt.Errorf("files_sha256: %q has no SHA-256 in lower-case hex", path)
		}
		if strings.ContainsAny(path, "\r\n") ||
			!slices.ContainsFunc([]string{"backend/", FileFrontendPrefix, FileMCPPrefix}, func(p string) bool {
				return strings.HasPrefix(path, p)
			}) {
			return fmt.Errorf("files_sha256: %q is not a path under backend/, frontend/ or mcp/", path)
		}
	}
	return nil
}

// Difference names the paths on which the two lists disagree, sorted.
func (h FileHashes) Difference(other FileHashes) []string {
	var paths []string
	for path, sum := range h {
		if other[path] != sum {
			paths = append(paths, path)
		}
	}
	for path := range other {
		if _, ok := h[path]; !ok {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths
}

// IsSHA256 reports whether s is a SHA-256 in lower-case hex.
func IsSHA256(s string) bool {
	raw, err := hex.DecodeString(s)
	return err == nil && len(raw) == sha256.Size && s == strings.ToLower(s)
}

// SameAs reports whether both manifests say the same.
func (m PluginManifest) SameAs(other PluginManifest) bool {
	a, errA := m.generic()
	b, errB := other.generic()
	return errA == nil && errB == nil && reflect.DeepEqual(a, b)
}

func (m PluginManifest) generic() (v any, err error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(raw, &v)
	return v, err
}

// FrontendEntry is the plugin's own file its web part starts from, "" without
// one. An entry anywhere else is refused: its hash would say nothing.
func (m PluginManifest) FrontendEntry() (string, error) {
	if m.Frontend == nil {
		return "", nil
	}
	return m.ownFile("frontend", m.Frontend.RemoteEntryURL, "/plugins/", FileFrontendPrefix)
}

// MCPEntry is FrontendEntry for the plugin's MCP part.
func (m PluginManifest) MCPEntry() (string, error) {
	if m.MCP == nil {
		return "", nil
	}
	return m.ownFile("mcp", m.MCP.RemoteEntryURL, "/plugins-mcp/", FileMCPPrefix)
}

func (m PluginManifest) ownFile(part, url, served, prefix string) (string, error) {
	if url == "" {
		return "", nil
	}
	served += m.ID + "/"
	file, ok := strings.CutPrefix(url, served)
	if !ok || file == "" {
		return "", fmt.Errorf("%s.remoteEntryUrl must be one of the plugin's own files, under %s", part, served)
	}
	return prefix + file, nil
}

// OutboundDomains lists the hosts the plugin declares it contacts.
func (m PluginManifest) OutboundDomains() []string {
	if m.Backend == nil {
		return nil
	}
	return m.Backend.AllowedOutboundDomains
}

// UnapprovedDomains lists the hosts the manifest declares that approved does not
// hold. "*" stands for every host, and only an approved "*" covers it.
func (m PluginManifest) UnapprovedDomains(approved []string) []string {
	var missing []string
	for _, domain := range m.OutboundDomains() {
		if !slices.ContainsFunc(approved, func(a string) bool {
			a = strings.TrimSpace(a)
			return a == "*" || strings.EqualFold(a, strings.TrimSpace(domain))
		}) {
			missing = append(missing, domain)
		}
	}
	return missing
}
