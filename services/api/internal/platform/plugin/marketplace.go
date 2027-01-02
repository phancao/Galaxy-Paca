package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var (
	// ErrMarketplacePluginNotFound indicates the plugin name was not found in the catalog.
	ErrMarketplacePluginNotFound = errors.New("marketplace plugin not found")
	// ErrMarketplaceNotPinned indicates this deployment only installs from a
	// catalog the platform has pinned, and none is.
	ErrMarketplaceNotPinned = errors.New("marketplace catalog is not pinned (PLUGINS_MARKETPLACE_CATALOG_SHA256)")
)

// maxCatalogSize bounds the catalog document read into memory.
const maxCatalogSize = 8 * 1024 * 1024

// MarketplaceCatalog is the root payload served by the marketplace repository.
type MarketplaceCatalog struct {
	SchemaVersion int                 `json:"schema_version"`
	Source        string              `json:"source,omitempty"`
	GeneratedAt   string              `json:"generated_at,omitempty"`
	Plugins       []MarketplacePlugin `json:"plugins"`
}

// MarketplacePlugin is one installable plugin entry from the catalog.
type MarketplacePlugin struct {
	Name          string                    `json:"name"`
	DisplayName   string                    `json:"display_name"`
	Description   string                    `json:"description"`
	Version       string                    `json:"version"`
	AvatarURL     string                    `json:"avatar_url,omitempty"`
	RepositoryURL string                    `json:"repository_url,omitempty"`
	Artifacts     MarketplacePluginArtifact `json:"artifacts"`
}

// MarketplacePluginArtifact contains downloadable plugin package URLs.
// All fields are optional; the installer only processes artifacts whose URL is non-empty.
//
// Each URL has the SHA-256 (hex) of the file it names beside it. A hash that is
// given is always checked; a pinned catalog must give one for every URL.
type MarketplacePluginArtifact struct {
	BackendTarGzURL       string `json:"backend_tar_gz_url,omitempty"`
	BackendTarGzSHA256    string `json:"backend_tar_gz_sha256,omitempty"`
	FrontendTarGzURL      string `json:"frontend_tar_gz_url,omitempty"`
	FrontendTarGzSHA256   string `json:"frontend_tar_gz_sha256,omitempty"`
	MigrationsTarGzURL    string `json:"migrations_tar_gz_url,omitempty"`
	MigrationsTarGzSHA256 string `json:"migrations_tar_gz_sha256,omitempty"`
	ManifestTarGzURL      string `json:"manifest_tar_gz_url"`
	ManifestTarGzSHA256   string `json:"manifest_tar_gz_sha256,omitempty"`
	MCPTarGzURL           string `json:"mcp_tar_gz_url,omitempty"`
	MCPTarGzSHA256        string `json:"mcp_tar_gz_sha256,omitempty"`
}

// requireHashes reports the first artifact that has a URL but no usable hash.
func (a MarketplacePluginArtifact) requireHashes() error {
	for _, f := range []struct{ name, url, sum string }{
		{"manifest", a.ManifestTarGzURL, a.ManifestTarGzSHA256},
		{"backend", a.BackendTarGzURL, a.BackendTarGzSHA256},
		{"migrations", a.MigrationsTarGzURL, a.MigrationsTarGzSHA256},
		{"frontend", a.FrontendTarGzURL, a.FrontendTarGzSHA256},
		{"mcp", a.MCPTarGzURL, a.MCPTarGzSHA256},
	} {
		if strings.TrimSpace(f.url) == "" {
			continue
		}
		if sum, err := hex.DecodeString(f.sum); err != nil || len(sum) != sha256.Size {
			return fmt.Errorf("artifacts.%s_tar_gz_sha256 must be the file's SHA-256", f.name)
		}
	}
	return nil
}

// MarketplaceClient fetches the plugin catalog from a public URL.
type MarketplaceClient struct {
	catalogURL string
	httpClient *http.Client
	// catalogSHA256 is the one catalog document accepted; "" accepts any.
	catalogSHA256 string
	requirePin    bool
}

// NewMarketplaceClient constructs a client for the given catalog URL.
func NewMarketplaceClient(catalogURL string, timeout time.Duration) *MarketplaceClient {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &MarketplaceClient{
		catalogURL: catalogURL,
		httpClient: &http.Client{Timeout: timeout},
	}
}

// WithPin accepts only the catalog document whose SHA-256 (hex) is sum, which
// fixes the version and the files of every plugin in it. With required set and
// no sum, nothing can be installed from the catalog.
func (c *MarketplaceClient) WithPin(sum string, required bool) *MarketplaceClient {
	c.catalogSHA256 = strings.ToLower(strings.TrimSpace(sum))
	c.requirePin = required
	return c
}

// List returns the catalog with basic validation.
func (c *MarketplaceClient) List(ctx context.Context) (*MarketplaceCatalog, error) {
	if strings.TrimSpace(c.catalogURL) == "" {
		return nil, fmt.Errorf("marketplace catalog URL is not configured")
	}

	if err := validateMarketplaceURL(ctx, c.catalogURL); err != nil {
		return nil, fmt.Errorf("marketplace: invalid catalog URL: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.catalogURL, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("marketplace: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("marketplace: fetch catalog: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("marketplace: catalog HTTP status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogSize+1))
	if err != nil {
		return nil, fmt.Errorf("marketplace: read catalog: %w", err)
	}
	if len(body) > maxCatalogSize {
		return nil, fmt.Errorf("marketplace: catalog is larger than %d bytes", maxCatalogSize)
	}
	if c.catalogSHA256 != "" {
		if got := sha256.Sum256(body); hex.EncodeToString(got[:]) != c.catalogSHA256 {
			return nil, fmt.Errorf("marketplace: catalog SHA-256 is %x, the platform pinned %s", got, c.catalogSHA256)
		}
	}

	var catalog MarketplaceCatalog
	if err := json.Unmarshal(body, &catalog); err != nil {
		return nil, fmt.Errorf("marketplace: decode catalog: %w", err)
	}

	for i := range catalog.Plugins {
		if err := validateMarketplacePlugin(ctx, catalog.Plugins[i]); err != nil {
			return nil, fmt.Errorf("marketplace: invalid plugin entry %q: %w", catalog.Plugins[i].Name, err)
		}
	}

	return &catalog, nil
}

// FindPlugin returns a single plugin, ready to install, by reverse-DNS name.
func (c *MarketplaceClient) FindPlugin(ctx context.Context, name string) (*MarketplacePlugin, error) {
	if c.requirePin && c.catalogSHA256 == "" {
		return nil, ErrMarketplaceNotPinned
	}
	catalog, err := c.List(ctx)
	if err != nil {
		return nil, err
	}
	for i := range catalog.Plugins {
		if catalog.Plugins[i].Name == name {
			p := catalog.Plugins[i]
			if c.catalogSHA256 != "" {
				if err := p.Artifacts.requireHashes(); err != nil {
					return nil, fmt.Errorf("marketplace: pinned plugin %q: %w", name, err)
				}
			}
			return &p, nil
		}
	}
	return nil, ErrMarketplacePluginNotFound
}

func validateMarketplacePlugin(ctx context.Context, p MarketplacePlugin) error {
	if strings.TrimSpace(p.Name) == "" {
		return fmt.Errorf("name is required")
	}
	if err := ValidateName(p.Name); err != nil {
		return err
	}
	if strings.TrimSpace(p.Version) == "" {
		return fmt.Errorf("version is required")
	}
	if strings.TrimSpace(p.Artifacts.BackendTarGzURL) != "" {
		if err := validateMarketplaceURL(ctx, p.Artifacts.BackendTarGzURL); err != nil {
			return fmt.Errorf("artifacts.backend_tar_gz_url: %w", err)
		}
	}
	if strings.TrimSpace(p.Artifacts.FrontendTarGzURL) != "" {
		if err := validateMarketplaceURL(ctx, p.Artifacts.FrontendTarGzURL); err != nil {
			return fmt.Errorf("artifacts.frontend_tar_gz_url: %w", err)
		}
	}
	if strings.TrimSpace(p.Artifacts.MigrationsTarGzURL) != "" {
		if err := validateMarketplaceURL(ctx, p.Artifacts.MigrationsTarGzURL); err != nil {
			return fmt.Errorf("artifacts.migrations_tar_gz_url: %w", err)
		}
	}
	if strings.TrimSpace(p.Artifacts.ManifestTarGzURL) == "" {
		return fmt.Errorf("artifacts.manifest_tar_gz_url is required")
	}
	if err := validateMarketplaceURL(ctx, p.Artifacts.ManifestTarGzURL); err != nil {
		return fmt.Errorf("artifacts.manifest_tar_gz_url: %w", err)
	}
	if strings.TrimSpace(p.Artifacts.MCPTarGzURL) != "" {
		if err := validateMarketplaceURL(ctx, p.Artifacts.MCPTarGzURL); err != nil {
			return fmt.Errorf("artifacts.mcp_tar_gz_url: %w", err)
		}
	}
	return nil
}

// validateMarketplaceURL validates that a URL is safe for marketplace operations.
// It enforces HTTPS and blocks private/internal IP ranges to prevent SSRF attacks.
//
// Note: This validation is susceptible to DNS rebinding attacks where a hostname
// could resolve to a public IP during validation but to a private IP during the
// actual request. For production deployments, consider implementing DNS pinning
// or using a dedicated egress proxy with allowlist-based filtering.
func validateMarketplaceURL(ctx context.Context, rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}

	// Require HTTPS
	if u.Scheme != "https" {
		return fmt.Errorf("only HTTPS URLs are allowed, got %q", u.Scheme)
	}

	// Extract hostname for IP validation
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("URL has no hostname")
	}

	// Resolve hostname to IP addresses
	resolver := &net.Resolver{}
	ips, err := resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("failed to resolve hostname: %w", err)
	}

	// Check each resolved IP against private/internal ranges
	for _, ipAddr := range ips {
		if isPrivateOrInternalIP(ipAddr.IP) {
			return fmt.Errorf("URL resolves to private/internal IP address: %s", ipAddr.IP.String())
		}
	}

	return nil
}

// isPrivateOrInternalIP checks if an IP is in a private or internal range.
func isPrivateOrInternalIP(ip net.IP) bool {
	// Check for loopback
	if ip.IsLoopback() {
		return true
	}

	// Check for link-local
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}

	// Check for private IPv4 ranges
	privateIPv4Ranges := []string{
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"169.254.0.0/16", // link-local
	}

	for _, cidr := range privateIPv4Ranges {
		_, ipNet, _ := net.ParseCIDR(cidr)
		if ipNet.Contains(ip) {
			return true
		}
	}

	// Check for private IPv6 ranges
	if ip.To4() == nil { // IPv6
		// Unique local addresses (fc00::/7)
		if len(ip) == 16 && (ip[0]&0xfe) == 0xfc {
			return true
		}
	}

	return false
}
