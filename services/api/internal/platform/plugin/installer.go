package plugin

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	plugindom "github.com/Paca-AI/api/internal/domain/plugin"
)

// Installer downloads and installs marketplace plugin artifacts into local stores.
type Installer struct {
	backendDir  string
	frontendDir string
	mcpDir      string
	httpClient  *http.Client
	log         *slog.Logger
}

// NewInstaller creates a marketplace installer.
func NewInstaller(backendDir, frontendDir, mcpDir string, httpClient *http.Client, log *slog.Logger) *Installer {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 5 * time.Minute}
	}
	return &Installer{
		backendDir:  backendDir,
		frontendDir: frontendDir,
		mcpDir:      mcpDir,
		httpClient:  httpClient,
		log:         log,
	}
}

// Install downloads, validates, and installs artifacts for one plugin.
// It returns the parsed plugin manifest and the hash of every installed file,
// both for the DB registration.
//
// The files are first laid out in a temporary directory. approve, when given,
// sees the manifest before anything in the stores changes and can refuse; its
// error is returned as it is. The stores then hold this version's files only.
func (i *Installer) Install(
	ctx context.Context, item MarketplacePlugin, approve func(plugindom.PluginManifest) error,
) (plugindom.PluginManifest, plugindom.FileHashes, error) {
	fail := func(what string, err error) (plugindom.PluginManifest, plugindom.FileHashes, error) {
		return plugindom.PluginManifest{}, nil, fmt.Errorf("%s: %w", what, err)
	}
	artifacts := item.Artifacts
	given := func(url string) bool { return strings.TrimSpace(url) != "" }
	if strings.TrimSpace(i.backendDir) == "" {
		return fail("install", errors.New("plugin backend directory is not configured"))
	}
	if strings.TrimSpace(i.frontendDir) == "" {
		return fail("install", errors.New("plugin frontend directory is not configured"))
	}
	if given(artifacts.MCPTarGzURL) && strings.TrimSpace(i.mcpDir) == "" {
		return fail("install", errors.New("plugin MCP directory is not configured (PLUGINS_MCP_DIR)"))
	}

	tmpRoot, err := os.MkdirTemp("", "paca-plugin-install-*")
	if err != nil {
		return fail("create temp dir", err)
	}
	defer func() { _ = os.RemoveAll(tmpRoot) }()

	// Every download is checked before the first file is put in place.
	extracted := func(part string) string { return filepath.Join(tmpRoot, "extracted", part) }
	for _, a := range []struct{ part, url, sum string }{
		{"manifest", artifacts.ManifestTarGzURL, artifacts.ManifestTarGzSHA256},
		{"backend", artifacts.BackendTarGzURL, artifacts.BackendTarGzSHA256},
		{"frontend", artifacts.FrontendTarGzURL, artifacts.FrontendTarGzSHA256},
		{"migrations", artifacts.MigrationsTarGzURL, artifacts.MigrationsTarGzSHA256},
		{"mcp", artifacts.MCPTarGzURL, artifacts.MCPTarGzSHA256},
	} {
		if a.part != "manifest" && !given(a.url) {
			continue
		}
		if err := i.downloadAndExtractTarGz(ctx, a.url, a.sum, extracted(a.part)); err != nil {
			return fail("download "+a.part, err)
		}
	}

	manifestPath, err := findFirstFile(extracted("manifest"), func(path string) bool {
		return filepath.Base(path) == "plugin.json"
	})
	if err != nil {
		return fail("resolve plugin.json", err)
	}

	// Lay the files out as the stores will hold them.
	staged := StoreConfig{
		Store:       "local",
		WASMDir:     filepath.Join(tmpRoot, "staged", "backend"),
		FrontendDir: filepath.Join(tmpRoot, "staged", "frontend"),
		MCPDir:      filepath.Join(tmpRoot, "staged", "mcp"),
	}
	backend := filepath.Join(staged.WASMDir, item.Name)
	if err := copyFile(manifestPath, filepath.Join(backend, "plugin.json")); err != nil {
		return fail("stage plugin.json", err)
	}
	if given(artifacts.BackendTarGzURL) {
		wasm, err := findFirstFile(extracted("backend"), func(path string) bool {
			return strings.HasSuffix(strings.ToLower(filepath.Base(path)), ".wasm")
		})
		if err != nil {
			return fail("resolve .wasm file", err)
		}
		if err := copyFile(wasm, filepath.Join(backend, "backend.wasm")); err != nil {
			return fail("stage backend.wasm", err)
		}
	}
	if given(artifacts.MigrationsTarGzURL) {
		files, err := findAllFiles(extracted("migrations"), func(path string) bool {
			return strings.HasSuffix(strings.ToLower(path), ".sql")
		})
		if err != nil {
			return fail("list migration files", err)
		}
		for _, file := range files {
			if err := copyFile(file, filepath.Join(backend, "migrations", filepath.Base(file))); err != nil {
				return fail("stage migration "+filepath.Base(file), err)
			}
		}
	}
	for _, t := range []struct{ part, url, root string }{
		{"frontend", artifacts.FrontendTarGzURL, staged.FrontendDir},
		{"mcp", artifacts.MCPTarGzURL, staged.MCPDir},
	} {
		if !given(t.url) {
			continue
		}
		content, err := resolveSingleRootDir(extracted(t.part))
		if err != nil {
			return fail("resolve "+t.part+" content root", err)
		}
		if err := copyDir(content, filepath.Join(t.root, item.Name)); err != nil {
			return fail("stage "+t.part, err)
		}
	}

	pkg, err := (&Store{cfg: staged}).ReadPackage(ctx, item.Name)
	if err != nil {
		return fail("hash the files", err)
	}
	manifest, err := plugindom.UnmarshalManifest(pkg.Manifest)
	if err != nil {
		return fail("parse plugin.json", err)
	}
	if manifest.ID != item.Name {
		return fail("plugin.json", fmt.Errorf("manifest id %q does not match catalog name %q", manifest.ID, item.Name))
	}
	if approve != nil {
		if err := approve(manifest); err != nil {
			return plugindom.PluginManifest{}, nil, err
		}
	}

	for _, t := range []struct{ part, from, to string }{
		{"backend", staged.WASMDir, i.backendDir},
		{"frontend", staged.FrontendDir, i.frontendDir},
		{"mcp", staged.MCPDir, i.mcpDir},
	} {
		if strings.TrimSpace(t.to) == "" {
			continue
		}
		from, to := filepath.Join(t.from, item.Name), filepath.Join(t.to, item.Name)
		if err := os.RemoveAll(to); err != nil {
			return fail("clear the "+t.part+" store", err)
		}
		if _, err := os.Stat(from); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := copyDir(from, to); err != nil {
			return fail("install "+t.part, err)
		}
	}
	if i.log != nil {
		i.log.Info("plugin artifacts installed", "name", item.Name, "files_sha256", pkg.Hashes.Digest())
	}
	return manifest, pkg.Hashes, nil
}

// Uninstall removes all installed files for a plugin from the backend,
// frontend, and MCP stores. It does NOT touch the database.
func (i *Installer) Uninstall(name string) error {
	backendPluginDir := filepath.Join(i.backendDir, name)
	frontendPluginDir := filepath.Join(i.frontendDir, name)
	mcpPluginDir := filepath.Join(i.mcpDir, name)

	var errs []error
	if err := os.RemoveAll(backendPluginDir); err != nil {
		errs = append(errs, fmt.Errorf("remove backend dir: %w", err))
	}
	if err := os.RemoveAll(frontendPluginDir); err != nil {
		errs = append(errs, fmt.Errorf("remove frontend dir: %w", err))
	}
	if strings.TrimSpace(i.mcpDir) != "" {
		if err := os.RemoveAll(mcpPluginDir); err != nil {
			errs = append(errs, fmt.Errorf("remove mcp dir: %w", err))
		}
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	if i.log != nil {
		i.log.Info("plugin files removed", "name", name)
	}
	return nil
}

// downloadAndExtractTarGz fetches url and unpacks it into dest. When wantSHA256
// is given the whole file must match it before anything is unpacked.
func (i *Installer) downloadAndExtractTarGz(ctx context.Context, url, wantSHA256, dest string) error {
	if strings.TrimSpace(url) == "" {
		return fmt.Errorf("artifact URL is empty")
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return fmt.Errorf("mkdir extract destination: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}

	resp, err := i.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("download artifact: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code %d", resp.StatusCode)
	}

	// Limit download size to 100MB
	const maxDownloadSize = 100 * 1024 * 1024
	archive, err := os.CreateTemp(filepath.Dir(dest), "artifact-*.tar.gz")
	if err != nil {
		return fmt.Errorf("create artifact file: %w", err)
	}
	defer func() {
		_ = archive.Close()
		_ = os.Remove(archive.Name())
	}()
	sum := sha256.New()
	if _, err := io.Copy(io.MultiWriter(archive, sum), io.LimitReader(resp.Body, maxDownloadSize)); err != nil {
		return fmt.Errorf("download artifact: %w", err)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); wantSHA256 != "" && !strings.EqualFold(got, strings.TrimSpace(wantSHA256)) {
		return fmt.Errorf("artifact SHA-256 is %s, the catalog says %s", got, wantSHA256)
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("read artifact: %w", err)
	}

	if err := untarGz(archive, dest, maxDownloadSize); err != nil {
		return fmt.Errorf("extract artifact: %w", err)
	}
	return nil
}

func untarGz(r io.Reader, dest string, maxExtractedSize int64) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	destClean := filepath.Clean(dest)

	const maxFiles = 10000
	var fileCount int
	var totalExtracted int64

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		fileCount++
		if fileCount > maxFiles {
			return fmt.Errorf("archive contains too many files (max %d)", maxFiles)
		}

		name := filepath.Clean(hdr.Name)
		if name == "." || strings.HasPrefix(name, "..") {
			continue
		}
		target := filepath.Join(dest, name)
		targetClean := filepath.Clean(target)
		if !strings.HasPrefix(targetClean, destClean+string(os.PathSeparator)) && targetClean != destClean {
			return fmt.Errorf("illegal archive path %q", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(targetClean, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			// Check individual file size
			const maxFileSize = 50 * 1024 * 1024 // 50MB per file
			if hdr.Size > maxFileSize {
				return fmt.Errorf("file %q exceeds maximum size of %d bytes", hdr.Name, maxFileSize)
			}

			if err := os.MkdirAll(filepath.Dir(targetClean), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(targetClean, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}

			// Limit bytes written per file
			fileLimitReader := io.LimitReader(tr, hdr.Size)
			written, err := io.Copy(f, fileLimitReader)
			if err != nil {
				_ = f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}

			totalExtracted += written
			if totalExtracted > maxExtractedSize {
				return fmt.Errorf("total extracted size exceeds maximum of %d bytes", maxExtractedSize)
			}
		}
	}

	return nil
}

func findFirstFile(root string, predicate func(path string) bool) (string, error) {
	var found string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if predicate(path) {
			found = path
			return io.EOF
		}
		return nil
	})
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if found == "" {
		return "", fmt.Errorf("file not found in %s", root)
	}
	return found, nil
}

func findAllFiles(root string, predicate func(path string) bool) ([]string, error) {
	items := make([]string, 0)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if predicate(path) {
			items = append(items, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

func resolveSingleRootDir(root string) (string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", err
	}
	if len(entries) != 1 || !entries[0].IsDir() {
		return root, nil
	}
	return filepath.Join(root, entries[0].Name()), nil
}

func copyDir(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyFile(path, target)
	})
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()

	if _, err := io.Copy(out, in); err != nil {
		return err
	}

	return out.Sync()
}
