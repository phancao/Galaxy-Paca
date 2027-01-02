package plugindom

import (
	"fmt"
	"slices"
)

// Host config keys a manifest may meet. Only readable keys are ever given to a
// plugin; a key that is on neither list does not exist for plugins.
const (
	ConfigPublicURL     = "PUBLIC_URL"
	ConfigEncryptionKey = "ENCRYPTION_KEY"
)

var (
	readableConfigKeys = []string{ConfigPublicURL}
	secretConfigKeys   = []string{ConfigEncryptionKey}
)

// ConfigKeyReadable reports whether plugins may read key. The list is fixed
// here: a manifest asks for keys on it and cannot add any.
func ConfigKeyReadable(key string) bool { return slices.Contains(readableConfigKeys, key) }

// ConfigKeySecret reports whether key names a secret of the host. Its value is
// never returned, to a plugin or to a person; only whether it is set.
func ConfigKeySecret(key string) bool { return slices.Contains(secretConfigKeys, key) }

// ValidateConfigKeys refuses a manifest that asks for a host config key plugins
// may not read.
func (m PluginManifest) ValidateConfigKeys() error {
	if m.Backend == nil {
		return nil
	}
	for _, key := range m.Backend.AllowedConfigKeys {
		if !ConfigKeyReadable(key) {
			return fmt.Errorf("allowedConfigKeys: %q is not available to plugins (available: %v)", key, readableConfigKeys)
		}
	}
	return nil
}

// Public returns the part of the manifest anyone may see: what the web app and
// the MCP server need to show and load the plugin. How its backend is set up is
// for administrators. Listed field by field, so a new field starts out hidden.
func (m PluginManifest) Public() PluginManifest {
	return PluginManifest{
		ID:                m.ID,
		DisplayName:       m.DisplayName,
		Description:       m.Description,
		Version:           m.Version,
		Capabilities:      m.Capabilities,
		Frontend:          m.Frontend,
		MCP:               m.MCP,
		CustomPermissions: m.CustomPermissions,
	}
}
