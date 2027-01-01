package database

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// directMemberRead matches a query that reads the project_members table
// itself instead of CurrentProjectMembers.
var directMemberRead = regexp.MustCompile(`(?i)\b(FROM|JOIN)\s+project_members\b`)

// commentLine is dropped before matching: prose may name the table.
var commentLine = regexp.MustCompile(`(?m)^\s*//.*$`)

// TestProjectMembersAreReadThroughCurrentProjectMembers keeps permissions
// tied to current membership: a new query on project_members must use
// CurrentProjectMembers, or be listed here with the reason it may not.
func TestProjectMembersAreReadThroughCurrentProjectMembers(t *testing.T) {
	allowed := map[string]int{
		"platform/database/current_members.go":            1, // the definition
		"repository/postgres/task_activity_repository.go": 1, // author of an old activity
		"repository/postgres/notification_repository.go":  1, // author of an old notification
		"repository/postgres/project_repository.go":       1, // roles still referenced by a foreign key
	}
	root := filepath.Join("..", "..")
	found := map[string]int{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path) //nolint:gosec // walks this module's own sources
		if err != nil {
			return err
		}
		if n := len(directMemberRead.FindAll(commentLine.ReplaceAll(src, nil), -1)); n > 0 {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			found[filepath.ToSlash(rel)] = n
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk sources: %v", err)
	}
	for file, n := range found {
		if n != allowed[file] {
			t.Errorf("%s reads project_members directly %d time(s), want %d: use database.CurrentProjectMembers", file, n, allowed[file])
		}
	}
	for file := range allowed {
		if found[file] == 0 {
			t.Errorf("%s no longer reads project_members directly: drop it from the list", file)
		}
	}
}
