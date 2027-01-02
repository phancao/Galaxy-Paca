package plugin

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const catalogPluginName = "com.paca.pinned"

func tarGz(t *testing.T, name, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sumOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// catalogClient serves body as the catalog, under an address that passes the
// public-address check without a lookup or a connection.
func catalogClient(body string) *MarketplaceClient {
	c := NewMarketplaceClient("https://1.1.1.1/catalog.json", 0)
	c.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return c
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMarketplace_CatalogPin(t *testing.T) {
	entry := func(extra string) string {
		return `{"plugins":[{"name":"` + catalogPluginName + `","version":"1.0.0","artifacts":{` +
			`"manifest_tar_gz_url":"https://1.1.1.1/m.tar.gz"` + extra + `}}]}`
	}
	sum := strings.Repeat("ab", 32)
	hashed := entry(`,"manifest_tar_gz_sha256":"` + sum + `"`)
	bare := entry("")
	oneMissing := entry(`,"manifest_tar_gz_sha256":"` + sum + `","backend_tar_gz_url":"https://1.1.1.1/b.tar.gz"`)

	for _, c := range []struct {
		name, body, pin string
		required, ok    bool
	}{
		{"pinned catalog", hashed, sumOf([]byte(hashed)), true, true},
		{"pin written in capitals", hashed, strings.ToUpper(sumOf([]byte(hashed))), true, true},
		{"another catalog than the pinned one", hashed + " ", sumOf([]byte(hashed)), true, false},
		{"pinned catalog without hashes", bare, sumOf([]byte(bare)), true, false},
		{"pinned catalog with one hash missing", oneMissing, sumOf([]byte(oneMissing)), true, false},
		{"pin required, none given", hashed, "", true, false},
		{"no pin, none required", bare, "", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, err := catalogClient(c.body).WithPin(c.pin, c.required).FindPlugin(context.Background(), catalogPluginName)
			if (err == nil) != c.ok {
				t.Fatalf("err = %v, want ok = %v", err, c.ok)
			}
			if c.ok && p.Name != catalogPluginName {
				t.Fatalf("found %q", p.Name)
			}
		})
	}
}

func TestInstaller_ArtifactHash(t *testing.T) {
	files := map[string][]byte{
		"/manifest": tarGz(t, "plugin.json", `{"id":"`+catalogPluginName+`","version":"1.0.0"}`),
		"/backend":  tarGz(t, "backend.wasm", "wasm"),
		"/mcp":      tarGz(t, "mcp.js", "mcp"),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(files[r.URL.Path])
	}))
	defer srv.Close()
	good := MarketplacePluginArtifact{
		ManifestTarGzURL: srv.URL + "/manifest", ManifestTarGzSHA256: sumOf(files["/manifest"]),
		BackendTarGzURL: srv.URL + "/backend", BackendTarGzSHA256: strings.ToUpper(sumOf(files["/backend"])),
		MCPTarGzURL: srv.URL + "/mcp", MCPTarGzSHA256: sumOf(files["/mcp"]),
	}
	other := sumOf([]byte("another file"))

	for _, c := range []struct {
		name   string
		change func(*MarketplacePluginArtifact)
		ok     bool
	}{
		{"every file as listed", func(*MarketplacePluginArtifact) {}, true},
		{"manifest differs", func(a *MarketplacePluginArtifact) { a.ManifestTarGzSHA256 = other }, false},
		{"backend differs", func(a *MarketplacePluginArtifact) { a.BackendTarGzSHA256 = other }, false},
		{"mcp differs", func(a *MarketplacePluginArtifact) { a.MCPTarGzSHA256 = other }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			backend := filepath.Join(dir, "backend")
			inst := NewInstaller(backend, filepath.Join(dir, "frontend"), filepath.Join(dir, "mcp"), srv.Client(),
				slog.New(slog.NewTextHandler(io.Discard, nil)))
			artifacts := good
			c.change(&artifacts)
			_, _, err := inst.Install(context.Background(), MarketplacePlugin{
				Name: catalogPluginName, Version: "1.0.0", Artifacts: artifacts,
			}, nil)
			if (err == nil) != c.ok {
				t.Fatalf("err = %v, want ok = %v", err, c.ok)
			}
			_, statErr := os.Stat(filepath.Join(backend, catalogPluginName, "backend.wasm"))
			if installed := statErr == nil; installed != c.ok {
				t.Errorf("files put in place = %v, want %v", installed, c.ok)
			}
		})
	}
}
