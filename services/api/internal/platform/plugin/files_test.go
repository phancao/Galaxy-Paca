package plugin

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	plugindom "github.com/Paca-AI/api/internal/domain/plugin"
)

// TestInstaller_RecordsAndApproves: an installation returns the hashes its files
// have in the stores, leaves no file of an earlier version, and changes nothing
// when it is not approved.
func TestInstaller_RecordsAndApproves(t *testing.T) {
	files := map[string][]byte{
		"/manifest":   tarGz(t, "plugin.json", `{"id":"`+catalogPluginName+`","version":"2.0.0"}`),
		"/backend":    tarGz(t, "backend.wasm", "wasm 2"),
		"/migrations": tarGz(t, "000001.sql", "SELECT 1"),
		"/frontend":   tarGz(t, "dist/assets/remoteEntry.js", "web 2"),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(files[r.URL.Path])
	}))
	defer srv.Close()

	dir := t.TempDir()
	store := &Store{cfg: StoreConfig{
		Store: "local", WASMDir: filepath.Join(dir, "backend"),
		FrontendDir: filepath.Join(dir, "frontend"), MCPDir: filepath.Join(dir, "mcp"),
	}}
	for _, old := range []string{"backend/%/backend.wasm", "backend/%/migrations/000000.sql", "frontend/%/old.js", "mcp/%/mcp.js"} {
		path := filepath.Join(dir, strings.ReplaceAll(old, "%", catalogPluginName))
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte("old"), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	inStores := func() plugindom.FileHashes {
		t.Helper()
		pkg, err := store.ReadPackage(context.Background(), catalogPluginName)
		if err != nil {
			t.Fatal(err)
		}
		return pkg.Hashes
	}
	before := inStores()

	inst := NewInstaller(store.cfg.WASMDir, store.cfg.FrontendDir, store.cfg.MCPDir, srv.Client(),
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	item := MarketplacePlugin{Name: catalogPluginName, Version: "2.0.0", Artifacts: MarketplacePluginArtifact{
		ManifestTarGzURL: srv.URL + "/manifest", BackendTarGzURL: srv.URL + "/backend",
		MigrationsTarGzURL: srv.URL + "/migrations", FrontendTarGzURL: srv.URL + "/frontend",
	}}

	no := errors.New("no")
	if _, _, err := inst.Install(context.Background(), item, func(m plugindom.PluginManifest) error {
		if m.Version != "2.0.0" {
			t.Errorf("asked about %q", m.Version)
		}
		return no
	}); !errors.Is(err, no) {
		t.Fatalf("not approved: %v", err)
	}
	if !maps.Equal(inStores(), before) {
		t.Error("files changed without approval")
	}

	_, recorded, err := inst.Install(context.Background(), item, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := plugindom.FileHashes{
		"backend/backend.wasm":           sumOf([]byte("wasm 2")),
		"backend/plugin.json":            sumOf([]byte(`{"id":"` + catalogPluginName + `","version":"2.0.0"}`)),
		"backend/migrations/000001.sql":  sumOf([]byte("SELECT 1")),
		"frontend/assets/remoteEntry.js": sumOf([]byte("web 2")),
	}
	if !maps.Equal(recorded, want) {
		t.Errorf("recorded %v, want %v", recorded, want)
	}
	if got := inStores(); !maps.Equal(got, recorded) {
		t.Errorf("the stores hold %v, recorded %v", got, recorded)
	}
}
