// Package wikispace implements the ADR-042 Wiki-backed Documentation surface:
// one Galaxy AI Wiki Folder (space) per project, provisioned lazily via the
// platform act-as pattern, plus task↔page links. The Wiki owns all document
// content and permissions; this service only orchestrates and stores the
// Paca-side associations.
package wikispace

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	projectdom "github.com/Paca-AI/api/internal/domain/project"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	wikispacedom "github.com/Paca-AI/api/internal/domain/wikispace"
	"github.com/Paca-AI/api/internal/platform/wiki"
)

// Service implements wikispacedom.Service.
type Service struct {
	repo     wikispacedom.Repository
	wiki     *wiki.Client
	projects projectdom.Repository
	members  projectdom.MemberRepository
	users    userdom.Repository
	tenant   string
	log      *slog.Logger
}

// New returns a Service. A nil/disabled wiki client makes every method
// return wikispacedom.ErrDisabled.
//
// tenant is the code of the tenant this Service belongs to. Authentication
// admits only credentials of that tenant, so it is the one every caller is
// working in; nothing in a request can name another.
func New(
	repo wikispacedom.Repository,
	wikiClient *wiki.Client,
	projects projectdom.Repository,
	members projectdom.MemberRepository,
	users userdom.Repository,
	tenant string,
	log *slog.Logger,
) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{repo: repo, wiki: wikiClient, projects: projects, members: members, users: users, tenant: tenant, log: log}
}

// Enabled reports whether the Wiki integration is configured.
func (s *Service) Enabled() bool { return s.wiki.Enabled() }

// visibilityFromPermission maps a Wiki folder permission to the domain
// visibility value.
func visibilityFromPermission(permission *string) string {
	switch {
	case permission == nil:
		return wikispacedom.VisibilityPrivate
	case *permission == "read":
		return wikispacedom.VisibilityTeamRead
	case *permission == "read_write":
		return wikispacedom.VisibilityTeamWrite
	default:
		return ""
	}
}

// permissionFromVisibility maps a domain visibility value to the Wiki folder
// permission; ok=false for unknown values.
func permissionFromVisibility(visibility string) (perm *string, ok bool) {
	switch visibility {
	case wikispacedom.VisibilityPrivate:
		return nil, true
	case wikispacedom.VisibilityTeamRead:
		v := "read"
		return &v, true
	case wikispacedom.VisibilityTeamWrite:
		v := "read_write"
		return &v, true
	default:
		return nil, false
	}
}

// actorFor resolves a Paca user to the Wiki act-as actor. It returns
// ErrActorUnidentified when the caller cannot be named to the Wiki: nobody, an
// unknown user, or a user without an Identity id. An email alone is not
// enough: the Wiki switches user only on the Identity id and would run the
// call as the service account. The nameless tenant of a deployment without SSO
// has no one the Wiki could know either.
func (s *Service) actorFor(ctx context.Context, userID uuid.UUID) (wiki.Actor, error) {
	if userID == uuid.Nil || s.tenant == "" {
		return wiki.Actor{}, wikispacedom.ErrActorUnidentified
	}
	u, err := s.users.FindByID(ctx, userID)
	if errors.Is(err, userdom.ErrNotFound) || (err == nil && u == nil) {
		return wiki.Actor{}, wikispacedom.ErrActorUnidentified
	}
	if err != nil {
		return wiki.Actor{}, fmt.Errorf("wikispace: resolve caller: %w", err)
	}
	sub := strings.TrimSpace(u.OIDCSub)
	if sub == "" {
		return wiki.Actor{}, wikispacedom.ErrActorUnidentified
	}
	return wiki.Actor{Sub: sub, Email: u.Email, Tenant: s.tenant}, nil
}

// EnsureSpace returns the project's wiki space, provisioning on first use.
func (s *Service) EnsureSpace(ctx context.Context, projectID, actorUserID uuid.UUID) (*wikispacedom.SpaceInfo, error) {
	if !s.wiki.Enabled() {
		return nil, wikispacedom.ErrDisabled
	}
	actor, err := s.actorFor(ctx, actorUserID)
	if err != nil {
		return nil, err
	}
	if existing, err := s.repo.GetSpace(ctx, projectID); err == nil {
		info := &wikispacedom.SpaceInfo{
			ProjectID: projectID,
			FolderID:  existing.WikiFolderID,
			URL:       existing.WikiURL,
		}
		// Visibility is read live from the Wiki, best-effort: the surface
		// must keep working (URL from the mapping) when the Wiki hiccups.
		if folder, ferr := s.wiki.FolderInfo(ctx, actor, existing.WikiFolderID); ferr == nil {
			info.Visibility = visibilityFromPermission(folder.Permission)
		}
		return info, nil
	} else if err != wikispacedom.ErrSpaceNotFound {
		return nil, err
	}

	project, err := s.projects.FindByID(ctx, projectID)
	if err != nil {
		return nil, err
	}

	// Open (public) projects get a team-visible read_write space; private
	// projects get a membership-only folder mirrored from project members.
	folder, err := s.wiki.CreateFolder(ctx, actor,
		project.Name,
		fmt.Sprintf("Paca project documentation — %s", project.TaskIDPrefix),
		!project.IsPublic)
	if err != nil {
		return nil, fmt.Errorf("wikispace: provision folder: %w", err)
	}

	space := &wikispacedom.ProjectWikiSpace{
		ProjectID:    projectID,
		WikiFolderID: folder.ID,
		WikiURL:      s.wiki.PublicPageURL(folder.URL),
	}
	if actorUserID != uuid.Nil {
		space.CreatedBy = &actorUserID
	}
	if err := s.repo.SaveSpace(ctx, space); err != nil {
		return nil, err
	}

	// Membership mirroring is best-effort and asynchronous: a Wiki-side
	// failure must never fail the Documentation surface. Private folders
	// need explicit grants; open folders are team-visible already.
	if !project.IsPublic {
		s.syncMembersAsync(projectID, folder.ID, actor)
	}

	visibility := wikispacedom.VisibilityTeamWrite
	if !project.IsPublic {
		visibility = wikispacedom.VisibilityPrivate
	}
	return &wikispacedom.SpaceInfo{
		ProjectID:  projectID,
		FolderID:   folder.ID,
		URL:        space.WikiURL,
		Created:    true,
		Visibility: visibility,
	}, nil
}

// SetSpaceVisibility changes the space's team-wide access, acting as the
// requesting user (the Wiki enforces its own folder-admin authorization).
func (s *Service) SetSpaceVisibility(ctx context.Context, projectID, actorUserID uuid.UUID, visibility string) (*wikispacedom.SpaceInfo, error) {
	if !s.wiki.Enabled() {
		return nil, wikispacedom.ErrDisabled
	}
	perm, ok := permissionFromVisibility(visibility)
	if !ok {
		return nil, wikispacedom.ErrVisibilityInvalid
	}
	space, err := s.EnsureSpace(ctx, projectID, actorUserID)
	if err != nil {
		return nil, err
	}
	actor, err := s.actorFor(ctx, actorUserID)
	if err != nil {
		return nil, err
	}
	folder, err := s.wiki.UpdateFolderPermission(ctx, actor, space.FolderID, perm)
	if err != nil {
		return nil, fmt.Errorf("wikispace: set visibility: %w", err)
	}
	// Going private cuts off tenant-wide access — mirror the project's
	// members onto the folder so they keep theirs (best-effort, async).
	if visibility == wikispacedom.VisibilityPrivate {
		s.syncMembersAsync(projectID, space.FolderID, actor)
	}
	space.Visibility = visibilityFromPermission(folder.Permission)
	return space, nil
}

// syncMembersAsync mirrors current project members onto a private folder.
// Members who never signed in to the Wiki are skipped (they get access on
// the next sync after their first login).
func (s *Service) syncMembersAsync(projectID uuid.UUID, folderID string, actor wiki.Actor) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		members, err := s.members.ListMembers(ctx, projectID)
		if err != nil {
			s.log.Warn("wikispace: member sync: list members", "project_id", projectID, "error", err)
			return
		}
		for _, m := range members {
			if m.UserID == uuid.Nil { // agent members have no wiki identity
				continue
			}
			u, err := s.users.FindByID(ctx, m.UserID)
			if err != nil || u == nil || u.Email == "" {
				continue
			}
			wikiUserID, err := s.wiki.ResolveUserByEmail(ctx, u.Email)
			if err != nil || wikiUserID == "" {
				continue
			}
			if err := s.wiki.AddFolderUser(ctx, actor, folderID, wikiUserID, "read_write"); err != nil {
				s.log.Warn("wikispace: member sync: grant", "project_id", projectID, "email", u.Email, "error", err)
			}
		}
	}()
}

// Tree returns the space plus its page tree.
func (s *Service) Tree(ctx context.Context, projectID, actorUserID uuid.UUID) (*wikispacedom.SpaceInfo, []wikispacedom.PageNode, error) {
	space, err := s.EnsureSpace(ctx, projectID, actorUserID)
	if err != nil {
		return nil, nil, err
	}
	actor, err := s.actorFor(ctx, actorUserID)
	if err != nil {
		return nil, nil, err
	}
	nodes, err := s.wiki.FolderRecords(ctx, actor, space.FolderID)
	if err != nil {
		return nil, nil, fmt.Errorf("wikispace: page tree: %w", err)
	}
	return space, s.toPageNodes(nodes), nil
}

func (s *Service) toPageNodes(nodes []wiki.NavNode) []wikispacedom.PageNode {
	out := make([]wikispacedom.PageNode, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, wikispacedom.PageNode{
			ID:       n.ID,
			Title:    n.Title,
			URL:      s.wiki.PublicPageURL(n.URL),
			Children: s.toPageNodes(n.Children),
		})
	}
	return out
}

// Search full-text searches within the project's space.
func (s *Service) Search(ctx context.Context, projectID, actorUserID uuid.UUID, query string) ([]wikispacedom.SearchHit, error) {
	space, err := s.EnsureSpace(ctx, projectID, actorUserID)
	if err != nil {
		return nil, err
	}
	actor, err := s.actorFor(ctx, actorUserID)
	if err != nil {
		return nil, err
	}
	results, err := s.wiki.SearchRecords(ctx, actor, query, space.FolderID)
	if err != nil {
		return nil, fmt.Errorf("wikispace: search: %w", err)
	}
	hits := make([]wikispacedom.SearchHit, 0, len(results))
	for _, r := range results {
		hits = append(hits, wikispacedom.SearchHit{
			PageRef: wikispacedom.PageRef{
				ID:    r.Record.ID,
				Title: r.Record.Title,
				URL:   s.wiki.PublicPageURL(r.Record.URL),
			},
			Context: r.Context,
		})
	}
	return hits, nil
}

// CreatePage creates an empty published page in the project's space.
func (s *Service) CreatePage(ctx context.Context, projectID, actorUserID uuid.UUID, title string) (*wikispacedom.PageRef, error) {
	space, err := s.EnsureSpace(ctx, projectID, actorUserID)
	if err != nil {
		return nil, err
	}
	actor, err := s.actorFor(ctx, actorUserID)
	if err != nil {
		return nil, err
	}
	rec, err := s.wiki.CreateRecord(ctx, actor, space.FolderID, title, "")
	if err != nil {
		return nil, fmt.Errorf("wikispace: create page: %w", err)
	}
	return &wikispacedom.PageRef{
		ID:    rec.ID,
		Title: rec.Title,
		URL:   s.wiki.PublicPageURL(rec.URL),
	}, nil
}

// requirePageInSpace returns ErrPageNotFound unless recordID is a page of the
// project's own space (ADR-039 A2). It never provisions a space: a project
// without one has no pages.
func (s *Service) requirePageInSpace(ctx context.Context, projectID uuid.UUID, actor wiki.Actor, recordID string) error {
	space, err := s.repo.GetSpace(ctx, projectID)
	if errors.Is(err, wikispacedom.ErrSpaceNotFound) {
		return wikispacedom.ErrPageNotFound
	}
	if err != nil {
		return err
	}
	nodes, err := s.wiki.FolderRecords(ctx, actor, space.WikiFolderID)
	if err != nil {
		return fmt.Errorf("wikispace: page tree: %w", err)
	}
	if !containsPage(nodes, recordID) {
		return wikispacedom.ErrPageNotFound
	}
	return nil
}

func containsPage(nodes []wiki.NavNode, recordID string) bool {
	for _, n := range nodes {
		if n.ID == recordID || containsPage(n.Children, recordID) {
			return true
		}
	}
	return false
}

// RenamePage retitles a page in the project's space.
func (s *Service) RenamePage(ctx context.Context, projectID, actorUserID uuid.UUID, recordID, title string) (*wikispacedom.PageRef, error) {
	if !s.wiki.Enabled() {
		return nil, wikispacedom.ErrDisabled
	}
	actor, err := s.actorFor(ctx, actorUserID)
	if err != nil {
		return nil, err
	}
	if err := s.requirePageInSpace(ctx, projectID, actor, recordID); err != nil {
		return nil, err
	}
	rec, err := s.wiki.RenameRecord(ctx, actor, recordID, title)
	if err != nil {
		return nil, fmt.Errorf("wikispace: rename page: %w", err)
	}
	return &wikispacedom.PageRef{
		ID:    rec.ID,
		Title: rec.Title,
		URL:   s.wiki.PublicPageURL(rec.URL),
	}, nil
}

// DeletePage moves a page to the Wiki trash.
func (s *Service) DeletePage(ctx context.Context, projectID, actorUserID uuid.UUID, recordID string) error {
	if !s.wiki.Enabled() {
		return wikispacedom.ErrDisabled
	}
	actor, err := s.actorFor(ctx, actorUserID)
	if err != nil {
		return err
	}
	if err := s.requirePageInSpace(ctx, projectID, actor, recordID); err != nil {
		return err
	}
	if err := s.wiki.DeleteRecord(ctx, actor, recordID); err != nil {
		return fmt.Errorf("wikispace: delete page: %w", err)
	}
	return nil
}

// ListTaskLinks returns a task's linked wiki pages.
func (s *Service) ListTaskLinks(ctx context.Context, taskID uuid.UUID) ([]*wikispacedom.TaskWikiLink, error) {
	if !s.wiki.Enabled() {
		return nil, wikispacedom.ErrDisabled
	}
	return s.repo.ListTaskLinks(ctx, taskID)
}

// AddTaskLink links a wiki record to a task, resolving (and access-checking)
// it against the Wiki as the requesting user.
func (s *Service) AddTaskLink(ctx context.Context, taskID, actorUserID uuid.UUID, wikiRecordID string) (*wikispacedom.TaskWikiLink, error) {
	if !s.wiki.Enabled() {
		return nil, wikispacedom.ErrDisabled
	}
	actor, err := s.actorFor(ctx, actorUserID)
	if err != nil {
		return nil, err
	}
	rec, err := s.wiki.RecordInfo(ctx, actor, wikiRecordID)
	if err != nil {
		return nil, fmt.Errorf("wikispace: resolve record: %w", err)
	}
	link := &wikispacedom.TaskWikiLink{
		TaskID:       taskID,
		WikiRecordID: rec.ID,
		WikiURL:      s.wiki.PublicPageURL(rec.URL),
		Title:        rec.Title,
	}
	if actorUserID != uuid.Nil {
		link.CreatedBy = &actorUserID
	}
	if err := s.repo.AddTaskLink(ctx, link); err != nil {
		return nil, err
	}
	return link, nil
}

// RemoveTaskLink unlinks a wiki record from a task.
func (s *Service) RemoveTaskLink(ctx context.Context, taskID uuid.UUID, wikiRecordID string) error {
	if !s.wiki.Enabled() {
		return wikispacedom.ErrDisabled
	}
	return s.repo.RemoveTaskLink(ctx, taskID, wikiRecordID)
}
