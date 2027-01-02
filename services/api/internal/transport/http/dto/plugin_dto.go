package dto

import (
	"time"

	"github.com/google/uuid"

	plugindom "github.com/Paca-AI/api/internal/domain/plugin"
	pluginrt "github.com/Paca-AI/api/internal/platform/plugin"
)

// -------------------------------------------------------------------------
// Plugin responses
// -------------------------------------------------------------------------

// PluginResponse is the JSON representation of an installed plugin.
type PluginResponse struct {
	ID                uuid.UUID                        `json:"id"`
	Name              string                           `json:"name"`
	Version           string                           `json:"version"`
	Manifest          plugindom.PluginManifest         `json:"manifest"`
	ExtensionSettings []PluginExtensionSettingResponse `json:"extension_settings,omitempty"`
	Enabled           bool                             `json:"enabled"`
	// LoadError tells an administrator why an enabled plugin is off: its files
	// are not the ones that were installed.
	LoadError string `json:"load_error,omitempty"`
	// MCPSHA256 is the SHA-256 the file at manifest.mcp.remoteEntryUrl must have.
	MCPSHA256   string    `json:"mcp_sha256,omitempty"`
	InstalledAt time.Time `json:"installed_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// PluginResponseFromEntity maps a domain Plugin to its DTO.
func PluginResponseFromEntity(p *plugindom.Plugin) PluginResponse {
	return PluginResponseFromEntityWithSettings(p, nil)
}

// PluginResponseFromEntityWithSettings maps a domain Plugin and its extension
// settings to a DTO payload.
func PluginResponseFromEntityWithSettings(
	p *plugindom.Plugin,
	settings []*plugindom.PluginExtensionSetting,
) PluginResponse {
	settingDTOs := make([]PluginExtensionSettingResponse, 0, len(settings))
	for _, s := range settings {
		settingDTOs = append(settingDTOs, PluginExtensionSettingFromEntity(s))
	}

	return PluginResponse{
		ID:                p.ID,
		Name:              p.Name,
		Version:           p.Version,
		Manifest:          p.Manifest,
		ExtensionSettings: settingDTOs,
		Enabled:           p.Enabled,
		InstalledAt:       p.InstalledAt,
		UpdatedAt:         p.UpdatedAt,
	}
}

// PluginListResponse is the JSON wrapper for a list of plugins.
type PluginListResponse struct {
	Plugins []PluginResponse `json:"plugins"`
}

// PluginListResponseFromEntities maps a slice of plugins to the list DTO.
func PluginListResponseFromEntities(plugins []*plugindom.Plugin) PluginListResponse {
	items := make([]PluginResponse, len(plugins))
	for i, p := range plugins {
		items[i] = PluginResponseFromEntity(p)
	}
	return PluginListResponse{Plugins: items}
}

// PluginConfigKeyResponse is one host config key a plugin asks for. Value is
// left out for a secret, which shows only whether it is set.
type PluginConfigKeyResponse struct {
	Key      string `json:"key"`
	Readable bool   `json:"readable"`
	Secret   bool   `json:"secret"`
	Set      bool   `json:"set"`
	Value    string `json:"value,omitempty"`
}

// PluginConfigResponse is the body of GET /admin/plugins/:pluginId/config.
type PluginConfigResponse struct {
	Keys []PluginConfigKeyResponse `json:"keys"`
}

// PluginConfigResponseFromStatus maps the runtime's view to the DTO.
func PluginConfigResponseFromStatus(status []pluginrt.ConfigKeyStatus) PluginConfigResponse {
	keys := make([]PluginConfigKeyResponse, 0, len(status))
	for _, s := range status {
		keys = append(keys, PluginConfigKeyResponse(s))
	}
	return PluginConfigResponse{Keys: keys}
}

// -------------------------------------------------------------------------
// Plugin install request (POST /admin/plugins)
// -------------------------------------------------------------------------

// InstallPluginRequest is the JSON body for installing a plugin.
type InstallPluginRequest struct {
	// Name is the reverse-DNS plugin identifier, e.g. "com.paca.checklist".
	Name string `json:"name" binding:"required"`
	// Version is the semver version string, e.g. "1.0.0".
	Version string `json:"version" binding:"required"`
	// Manifest is the full plugin.json content.
	Manifest plugindom.PluginManifest `json:"manifest" binding:"required"`
	// Files is the SHA-256 of every file of the plugin, taken where it was built
	// (scripts/plugin-files-sha256.sh), not from the files on the server. A
	// plugin is not loaded without it.
	Files plugindom.FileHashes `json:"files_sha256"`
	// ApprovedOutboundDomains names the hosts from the manifest's
	// allowedOutboundDomains the caller agrees to.
	ApprovedOutboundDomains []string `json:"approved_outbound_domains"`
	// Enabled controls whether the plugin is active immediately after install.
	Enabled bool `json:"enabled"`
}

// -------------------------------------------------------------------------
// Plugin update request (PATCH /admin/plugins/:pluginId)
// -------------------------------------------------------------------------

// UpdatePluginRequest is the JSON body for patching a plugin.
// All fields are optional; omitted fields leave the existing value unchanged.
type UpdatePluginRequest struct {
	Version  *string                   `json:"version"`
	Manifest *plugindom.PluginManifest `json:"manifest"`
	Files    *plugindom.FileHashes     `json:"files_sha256"`
	Enabled  *bool                     `json:"enabled"`
	// ApprovedOutboundDomains names the hosts the caller agrees to, needed for
	// those the registered manifest does not declare.
	ApprovedOutboundDomains []string `json:"approved_outbound_domains"`
}

// -------------------------------------------------------------------------
// Plugin preference
// -------------------------------------------------------------------------

// PluginExtensionSettingResponse is the JSON shape of a plugin_extension_settings row.
type PluginExtensionSettingResponse struct {
	ID             uuid.UUID                      `json:"id"`
	PluginID       uuid.UUID                      `json:"plugin_id"`
	ExtensionPoint string                         `json:"extension_point"`
	Settings       plugindom.ExtensionSettingData `json:"settings"`
	UpdatedAt      time.Time                      `json:"updated_at"`
}

// PluginExtensionSettingFromEntity maps a domain PluginExtensionSetting to its DTO.
func PluginExtensionSettingFromEntity(s *plugindom.PluginExtensionSetting) PluginExtensionSettingResponse {
	return PluginExtensionSettingResponse{
		ID:             s.ID,
		PluginID:       s.PluginID,
		ExtensionPoint: s.ExtensionPoint,
		Settings:       s.Settings,
		UpdatedAt:      s.UpdatedAt,
	}
}

// UpdatePluginExtensionSettingRequest is the JSON body for
// PATCH /admin/plugin-extension-settings.
type UpdatePluginExtensionSettingRequest struct {
	PluginID       uuid.UUID                      `json:"plugin_id" binding:"required"`
	ExtensionPoint string                         `json:"extension_point" binding:"required"`
	Settings       plugindom.ExtensionSettingData `json:"settings"`
}

// -------------------------------------------------------------------------
// Marketplace
// -------------------------------------------------------------------------

// MarketplacePluginResponse is one plugin listing item from the marketplace catalog.
type MarketplacePluginResponse struct {
	Name          string                            `json:"name"`
	DisplayName   string                            `json:"display_name"`
	Description   string                            `json:"description"`
	Version       string                            `json:"version"`
	AvatarURL     string                            `json:"avatar_url,omitempty"`
	RepositoryURL string                            `json:"repository_url,omitempty"`
	Artifacts     MarketplacePluginArtifactResponse `json:"artifacts"`
}

// MarketplacePluginArtifactResponse contains downloadable tar.gz URLs.
type MarketplacePluginArtifactResponse struct {
	BackendTarGzURL    string `json:"backend_tar_gz_url,omitempty"`
	FrontendTarGzURL   string `json:"frontend_tar_gz_url,omitempty"`
	MigrationsTarGzURL string `json:"migrations_tar_gz_url,omitempty"`
	ManifestTarGzURL   string `json:"manifest_tar_gz_url"`
	MCPTarGzURL        string `json:"mcp_tar_gz_url,omitempty"`
}

// MarketplacePluginListResponse wraps marketplace plugin list payload.
type MarketplacePluginListResponse struct {
	Plugins []MarketplacePluginResponse `json:"plugins"`
}

// MarketplacePluginListResponseFromCatalog maps the marketplace catalog model to DTO.
func MarketplacePluginListResponseFromCatalog(catalog *pluginrt.MarketplaceCatalog) MarketplacePluginListResponse {
	items := make([]MarketplacePluginResponse, 0, len(catalog.Plugins))
	for _, p := range catalog.Plugins {
		items = append(items, MarketplacePluginResponse{
			Name:          p.Name,
			DisplayName:   p.DisplayName,
			Description:   p.Description,
			Version:       p.Version,
			AvatarURL:     p.AvatarURL,
			RepositoryURL: p.RepositoryURL,
			Artifacts: MarketplacePluginArtifactResponse{
				BackendTarGzURL:    p.Artifacts.BackendTarGzURL,
				FrontendTarGzURL:   p.Artifacts.FrontendTarGzURL,
				MigrationsTarGzURL: p.Artifacts.MigrationsTarGzURL,
				ManifestTarGzURL:   p.Artifacts.ManifestTarGzURL,
				MCPTarGzURL:        p.Artifacts.MCPTarGzURL,
			},
		})
	}
	return MarketplacePluginListResponse{Plugins: items}
}

// InstallMarketplacePluginRequest is the JSON body for marketplace installation.
type InstallMarketplacePluginRequest struct {
	Name    string `json:"name" binding:"required"`
	Enabled *bool  `json:"enabled,omitempty"`
	// ApprovedOutboundDomains names the hosts the plugin declares that the
	// caller agrees to.
	ApprovedOutboundDomains []string `json:"approved_outbound_domains"`
}

// UpgradeMarketplacePluginRequest is the optional JSON body for an upgrade.
type UpgradeMarketplacePluginRequest struct {
	// ApprovedOutboundDomains names the hosts the new version declares and the
	// installed one does not, that the caller agrees to.
	ApprovedOutboundDomains []string `json:"approved_outbound_domains"`
}
