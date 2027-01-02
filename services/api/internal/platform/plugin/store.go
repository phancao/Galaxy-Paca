package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	plugindom "github.com/Paca-AI/api/internal/domain/plugin"
)

// ErrFilesNotVerified means a plugin's files are not known to be the ones that
// were installed. Such a plugin is not loaded and its migrations do not run.
var ErrFilesNotVerified = errors.New("plugin files are not verified")

// StoreConfig parameterises where plugin WASM binaries are loaded from.
type StoreConfig struct {
	// Store selects the backend: "local" or "s3".
	Store string
	// WASMDir is the root directory for local WASM files.
	// Only used when Store == "local".
	WASMDir string
	// FrontendDir and MCPDir are the root directories of the web and MCP parts.
	// They are local for every Store.
	FrontendDir string
	MCPDir      string
	// S3Bucket is the bucket name used when Store == "s3".
	S3Bucket string
	// S3Prefix is the key prefix under which plugins are stored.
	// Binaries are fetched at {S3Prefix}/{pluginName}/backend.wasm.
	S3Prefix string
	// S3Region is the AWS region for S3 operations.
	S3Region string
	// Pins is the FileHashes.Digest the platform declares for a plugin that was
	// registered without the hashes of its files, by plugin name.
	Pins map[string]string
}

// Store reads the files of installed plugins.
type Store struct {
	cfg StoreConfig
	s3  *s3.Client // nil when Store == "local"
}

// NewStore creates a Store using the given configuration.
// When StoreConfig.Store is "s3", an AWS SDK S3 client is initialised using
// the default credential chain (environment, instance profile, etc.).
// Returns an error if Store is not "local" or "s3".
func NewStore(ctx context.Context, cfg StoreConfig) (*Store, error) {
	// Validate store type to prevent silent fallback to local disk.
	if cfg.Store != "local" && cfg.Store != "s3" {
		return nil, fmt.Errorf("plugin store: invalid Store value %q (must be \"local\" or \"s3\")", cfg.Store)
	}

	st := &Store{cfg: cfg}
	if cfg.Store == "s3" {
		awsCfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(cfg.S3Region))
		if err != nil {
			return nil, fmt.Errorf("plugin store: load AWS config: %w", err)
		}
		st.s3 = s3.NewFromConfig(awsCfg)
	}
	return st, nil
}

// MigrationFile holds a migration filename and its SQL content.
type MigrationFile struct {
	Name string // e.g. "0001_create_scenarios.sql"
	SQL  string
}

// Package is what the store holds for one plugin: the bytes to run, and the
// hash of every file, taken from those same bytes.
type Package struct {
	WASM       []byte // nil when there is none
	Manifest   []byte // plugin.json
	Migrations []MigrationFile
	Web        map[string][]byte // the web part, by path below the plugin's directory
	Hashes     plugindom.FileHashes
}

// Verified reads the plugin's files and returns them only when they are exactly
// the ones recorded at its installation, or, for a plugin registered without
// such a record, the ones the platform pinned. Callers run the returned bytes
// and do not read the files again.
func (s *Store) Verified(ctx context.Context, p plugindom.Plugin) (*Package, error) {
	refuse := func(format string, args ...any) (*Package, error) {
		return nil, fmt.Errorf("%w: %q: %s", ErrFilesNotVerified, p.Name, fmt.Sprintf(format, args...))
	}
	if err := ValidateName(p.Name); err != nil {
		return nil, err
	}
	pin := s.cfg.Pins[p.Name]
	if len(p.Files) == 0 && pin == "" {
		return refuse("no SHA-256 of its files is on record")
	}
	pkg, err := s.ReadPackage(ctx, p.Name)
	if err != nil {
		return refuse("%v", err)
	}
	if len(p.Files) > 0 {
		if changed := p.Files.Difference(pkg.Hashes); len(changed) > 0 {
			const shown = 5
			more := ""
			if len(changed) > shown {
				changed, more = changed[:shown], fmt.Sprintf(" and %d more", len(changed)-shown)
			}
			return refuse("not the files that were installed: %s%s", strings.Join(changed, ", "), more)
		}
	} else if got := pkg.Hashes.Digest(); got != pin {
		return refuse("the files have SHA-256 %s, the platform pinned %s", got, pin)
	}

	// The manifest in the database decides what the plugin may do; it must be
	// the one that came with these files.
	manifest, err := plugindom.UnmarshalManifest(pkg.Manifest)
	if err != nil {
		return refuse("plugin.json: %v", err)
	}
	if manifest.ID != p.Name {
		return refuse("plugin.json is of %q", manifest.ID)
	}
	if !manifest.SameAs(p.Manifest) {
		return refuse("the registered manifest is not the one in plugin.json")
	}
	for _, entry := range []func() (string, error){manifest.FrontendEntry, manifest.MCPEntry} {
		file, err := entry()
		if err != nil {
			return refuse("%v", err)
		}
		if _, there := pkg.Hashes[file]; file != "" && !there {
			return refuse("%s is missing", file)
		}
	}
	return pkg, nil
}

// ReadPackage reads every file of the plugin and hashes it. It does not judge
// them; see Verified. Backend files nothing ever reads are left out.
//
//   - local: {WASMDir}/{name}/backend.wasm, plugin.json, migrations/*.sql
//   - s3:    the same under s3://{S3Bucket}/{S3Prefix}/{name}/
//   - both:  {FrontendDir}/{name}/** and {MCPDir}/{name}/**
func (s *Store) ReadPackage(ctx context.Context, name string) (*Package, error) {
	pkg := &Package{Web: map[string][]byte{}, Hashes: plugindom.FileHashes{}}
	for _, f := range []struct {
		name, path string
		into       *[]byte
	}{
		{"backend.wasm", plugindom.FileWASM, &pkg.WASM},
		{"plugin.json", plugindom.FileManifest, &pkg.Manifest},
	} {
		data, err := s.readBackendFile(ctx, name, f.name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("plugin store: read %s of %q: %w", f.name, name, err)
		}
		*f.into = data
		pkg.Hashes[f.path] = hashOf(data)
	}

	migrations, err := s.listMigrations(ctx, name)
	if err != nil {
		return nil, err
	}
	for _, m := range migrations {
		pkg.Hashes[plugindom.FileMigrationsPrefix+m.Name] = hashOf([]byte(m.SQL))
	}
	pkg.Migrations = migrations

	for _, tree := range []struct {
		root, prefix string
		keep         map[string][]byte
	}{
		{s.cfg.FrontendDir, plugindom.FileFrontendPrefix, pkg.Web},
		{s.cfg.MCPDir, plugindom.FileMCPPrefix, nil},
	} {
		if strings.TrimSpace(tree.root) == "" {
			continue
		}
		if err := hashTree(filepath.Join(tree.root, name), tree.prefix, pkg.Hashes, tree.keep); err != nil {
			return nil, fmt.Errorf("plugin store: %q: %w", name, err)
		}
	}
	for file := range pkg.Hashes {
		if strings.ContainsAny(file, "\r\n") {
			return nil, fmt.Errorf("plugin store: %q has a file name with a line break", name)
		}
	}
	return pkg, nil
}

func hashOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// hashTree adds the hash of every file under root to hashes, and the bytes it
// hashed to keep unless that is nil. A root that does not exist has no files. Anything but plain files and directories is refused:
// what a link leads to can change without the link changing.
func hashTree(root, prefix string, hashes plugindom.FileHashes, keep map[string][]byte) error {
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", root)
	}
	return filepath.WalkDir(root, func(file string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a plain file", file)
		}
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(file) // #nosec G304 — path components from trusted config + DB
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		hashes[prefix+rel] = hashOf(data)
		if keep != nil {
			keep[rel] = data
		}
		return nil
	})
}

// readBackendFile reads one file of the plugin's backend part. A file that is
// not there gives an error that is fs.ErrNotExist.
func (s *Store) readBackendFile(ctx context.Context, name, file string) ([]byte, error) {
	if s.cfg.Store == "s3" {
		return s.readS3(ctx, s.cfg.S3Prefix+"/"+name+"/"+file)
	}
	return os.ReadFile(filepath.Join(s.cfg.WASMDir, name, file)) // #nosec G304 — path components from trusted config + DB
}

func (s *Store) readS3(ctx context.Context, key string) ([]byte, error) {
	out, err := s.s3.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.cfg.S3Bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		var missing *types.NoSuchKey
		if errors.As(err, &missing) {
			return nil, fmt.Errorf("s3 get %q: %w", key, fs.ErrNotExist)
		}
		return nil, fmt.Errorf("s3 get %q: %w", key, err)
	}
	defer func() { _ = out.Body.Close() }()
	data, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, fmt.Errorf("s3 read %q: %w", key, err)
	}
	return data, nil
}

// listMigrations returns the plugin's SQL migration files in lexicographic
// order; none when it has no migrations directory.
func (s *Store) listMigrations(ctx context.Context, name string) ([]MigrationFile, error) {
	var names []string
	if s.cfg.Store == "s3" {
		prefix := s.cfg.S3Prefix + "/" + name + "/migrations/"
		paginator := s3.NewListObjectsV2Paginator(s.s3, &s3.ListObjectsV2Input{
			Bucket: aws.String(s.cfg.S3Bucket),
			Prefix: aws.String(prefix),
		})
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				return nil, fmt.Errorf("plugin store: list s3 migrations for %q: %w", name, err)
			}
			for _, obj := range page.Contents {
				names = append(names, strings.TrimPrefix(aws.ToString(obj.Key), prefix))
			}
		}
	} else {
		entries, err := os.ReadDir(filepath.Join(s.cfg.WASMDir, name, "migrations"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("plugin store: list migrations for %q: %w", name, err)
		}
		for _, e := range entries {
			if !e.IsDir() {
				names = append(names, e.Name())
			}
		}
	}
	sort.Strings(names)

	var files []MigrationFile
	for _, file := range names {
		// A key with a slash is in a folder below, which a local store skips too.
		if path.Ext(file) != ".sql" || strings.Contains(file, "/") {
			continue
		}
		data, err := s.readBackendFile(ctx, name, "migrations/"+file)
		if err != nil {
			return nil, fmt.Errorf("plugin store: read migration %q of %q: %w", file, name, err)
		}
		files = append(files, MigrationFile{Name: file, SQL: string(data)})
	}
	return files, nil
}
