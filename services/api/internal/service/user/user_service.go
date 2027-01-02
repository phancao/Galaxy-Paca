// Package usersvc implements the user use-case service.
package usersvc

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	globalroledom "github.com/Paca-AI/api/internal/domain/globalrole"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/platform/authz"
)

// GlobalPermissionReader resolves global permissions for a user.
type GlobalPermissionReader interface {
	ListGlobalPermissions(ctx context.Context, userID uuid.UUID) ([]authz.Permission, error)
}

// RoleByNameFinder looks up a global role by its unique name.
type RoleByNameFinder interface {
	FindByName(ctx context.Context, name string) (*globalroledom.GlobalRole, error)
}

// OIDCIdentitySetter is the optional repository capability for writing the
// Galaxy identity-link columns (ADR-038). The postgres UserRepository
// implements it; test stubs without it simply cannot service identity updates.
type OIDCIdentitySetter interface {
	SetOIDCIdentity(ctx context.Context, userID uuid.UUID, email, sub string) error
}

// DirectoryOwnsIdentity is the option that says who may write users.email and
// users.oidc_sub. True on a deployment where people sign in through Vortex:
// the two columns then come only from the directory sync and from the identity
// a person signs in with, never from an admin's input (SPA-18928). False, the
// default, keeps the behavior of a deployment without Vortex.
type DirectoryOwnsIdentity bool

// Service is the concrete implementation of domain/user.Service.
type Service struct {
	repo                   userdom.Repository
	globalPermissionReader GlobalPermissionReader
	roleRepo               RoleByNameFinder
	// directoryOwnsIdentity: see DirectoryOwnsIdentity.
	directoryOwnsIdentity bool
}

// ErrRoleResolverRequired indicates a missing role resolver dependency when a
// mutating path requires Role -> RoleID resolution.
var ErrRoleResolverRequired = errors.New("user svc: role resolver required")

// New returns a configured user Service.
// Pass optional GlobalPermissionReader, RoleByNameFinder and
// DirectoryOwnsIdentity as variadic args.
func New(repo userdom.Repository, opts ...any) *Service {
	s := &Service{repo: repo}
	// Mỗi tuỳ chọn được thử với TỪNG vai nó có thể đảm nhiệm. Dùng `switch`
	// ở đây thì một giá trị thoả cả hai giao diện chỉ điền được ô đầu tiên,
	// ô còn lại im lặng bỏ trống — hỏng lúc chạy chứ không lúc biên dịch.
	for _, opt := range opts {
		if v, ok := opt.(GlobalPermissionReader); ok {
			s.globalPermissionReader = v
		}
		if v, ok := opt.(RoleByNameFinder); ok {
			s.roleRepo = v
		}
		if v, ok := opt.(DirectoryOwnsIdentity); ok {
			s.directoryOwnsIdentity = bool(v)
		}
	}
	return s
}

// GetByID returns a user by primary key.
func (s *Service) GetByID(ctx context.Context, id uuid.UUID) (*userdom.User, error) {
	return s.repo.FindByID(ctx, id)
}

// List returns a page of users and the total count.
func (s *Service) List(ctx context.Context, page, pageSize int) ([]*userdom.User, int64, error) {
	offset, limit := pageBounds(page, pageSize)
	return s.repo.List(ctx, offset, limit)
}

// pageBounds turns a page request into offset and limit, clamped.
func pageBounds(page, pageSize int) (offset, limit int) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	return (page - 1) * pageSize, pageSize
}

// ListGlobalPermissions returns effective global permissions for the user.
func (s *Service) ListGlobalPermissions(ctx context.Context, id uuid.UUID) ([]string, error) {
	// Đọc để xác nhận người dùng có thật (trả 404 cho id lạ) — quyền thì chỉ
	// đến từ bảng, không còn suy ra từ `u.Role`.
	if _, err := s.repo.FindByID(ctx, id); err != nil {
		return nil, err
	}

	seen := map[string]struct{}{}

	if s.globalPermissionReader != nil {
		perms, err := s.globalPermissionReader.ListGlobalPermissions(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, p := range perms {
			seen[string(p)] = struct{}{}
		}
	}

	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)

	return out, nil
}

// Create registers a new user with a hashed password.
// If Role is provided, it is resolved to a RoleID via roleRepo.
func (s *Service) Create(ctx context.Context, in userdom.CreateInput) (*userdom.User, error) {
	if s.directoryOwnsIdentity && !in.FromDirectory && (in.Email != "" || in.OIDCSub != "") {
		return nil, userdom.ErrIdentityManagedByDirectory
	}

	// A person whose account here is closed gets that one back or none, never a
	// second one (SPA-18987).
	if store, ok := s.repo.(userdom.DeactivationStore); ok && in.OIDCSub != "" {
		known, err := store.FindByOIDCSubIncludingDeleted(ctx, in.OIDCSub)
		if err == nil && known.DeletedAt != nil {
			return nil, userdom.ErrDeactivated
		}
		if err != nil && !errors.Is(err, userdom.ErrNotFound) {
			return nil, err
		}
	}

	// Check username uniqueness among active users only; a soft-deleted
	// user's username is freed up for reuse.
	_, err := s.repo.FindByUsername(ctx, in.Username)
	if err == nil {
		return nil, userdom.ErrUsernameTaken
	}
	if !errors.Is(err, userdom.ErrNotFound) {
		return nil, err
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(in.Password), bcrypt.DefaultCost)
	if err != nil {
		return nil, fmt.Errorf("user svc: hash password: %w", err)
	}

	roleName := in.Role
	if roleName == "" {
		roleName = userdom.RoleUser
	}
	if s.roleRepo == nil {
		return nil, ErrRoleResolverRequired
	}

	r, err := s.roleRepo.FindByName(ctx, roleName)
	if err != nil {
		if errors.Is(err, globalroledom.ErrNotFound) {
			return nil, globalroledom.ErrNotFound
		}
		return nil, fmt.Errorf("user svc: create: lookup role: %w", err)
	}
	roleID := r.ID

	now := time.Now()
	u := &userdom.User{
		ID:                 uuid.New(),
		Username:           in.Username,
		PasswordHash:       string(hash),
		FullName:           in.FullName,
		RoleID:             roleID,
		Role:               roleName,
		MustChangePassword: in.MustChangePassword,
		// Galaxy (ADR-038): optional pre-linked Vortex identity; written in
		// the same INSERT so creation stays atomic.
		Email:     in.Email,
		OIDCSub:   in.OIDCSub,
		IsService: in.IsService,
		CreatedAt: now,
		UpdatedAt: now,
	}

	if err := s.repo.Create(ctx, u); err != nil {
		return nil, err
	}
	return u, nil
}

// UpdateProfile applies self-service profile changes (e.g. display name).
func (s *Service) UpdateProfile(ctx context.Context, id uuid.UUID, in userdom.UpdateProfileInput) (*userdom.User, error) {
	u, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}

	u.FullName = in.FullName
	u.UpdatedAt = time.Now()

	if err := s.repo.Update(ctx, u); err != nil {
		return nil, err
	}
	return u, nil
}

// AdminUpdate applies admin-level changes to any user account.
// If Role is provided, it is resolved to a RoleID via roleRepo.
func (s *Service) AdminUpdate(ctx context.Context, id uuid.UUID, in userdom.AdminUpdateInput) (*userdom.User, error) {
	// A request that so much as names one of the two fields is refused whole,
	// before any write: dropping the field and saving the rest would tell the
	// admin a change was made that was not.
	if s.directoryOwnsIdentity && !in.FromDirectory && (in.Email != nil || in.OIDCSub != nil) {
		return nil, userdom.ErrIdentityManagedByDirectory
	}

	u, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}

	// Galaxy (ADR-038): identity-link update goes FIRST, through the dedicated
	// setter (not the generic Update, which deliberately never writes these
	// columns) — a conflicting email/subject then fails the whole PATCH before
	// any other field is touched. Empty input = leave unchanged.
	email, sub := valueOr(in.Email), valueOr(in.OIDCSub)
	if email != "" || sub != "" {
		setter, ok := s.repo.(OIDCIdentitySetter)
		if !ok {
			return nil, errors.New("user svc: admin update: repository cannot set oidc identity")
		}
		if err := setter.SetOIDCIdentity(ctx, id, email, sub); err != nil {
			return nil, err
		}
		if email != "" {
			u.Email = email
		}
		if sub != "" {
			u.OIDCSub = sub
			u.DropPassword()
		}
	}

	if in.FullName != "" {
		u.FullName = in.FullName
	}
	if in.IsService != nil {
		u.IsService = *in.IsService
	}
	if in.Role != "" {
		if s.roleRepo == nil {
			return nil, ErrRoleResolverRequired
		}

		r, err := s.roleRepo.FindByName(ctx, in.Role)
		if err != nil {
			if errors.Is(err, globalroledom.ErrNotFound) {
				// propagate domain-typed not-found error so presenter can map to a 4xx
				return nil, globalroledom.ErrNotFound
			}
			return nil, fmt.Errorf("user svc: admin update: lookup role: %w", err)
		}
		u.RoleID = r.ID
		u.Role = in.Role
	}
	u.UpdatedAt = time.Now()

	if err := s.repo.Update(ctx, u); err != nil {
		return nil, err
	}
	return u, nil
}

// valueOr returns the pointed-to string, or "" for a field that was not sent.
func valueOr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ResetPassword replaces a user's password with a new bcrypt hash.
func (s *Service) ResetPassword(ctx context.Context, id uuid.UUID, newPassword string) error {
	u, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return err
	}
	if u.SignsInWithVortex() {
		return userdom.ErrSignsInWithVortex
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("user svc: reset password: hash: %w", err)
	}

	u.PasswordHash = string(hash)
	u.MustChangePassword = true // admin reset — force the user to set a new password
	u.UpdatedAt = time.Now()

	return s.repo.Update(ctx, u)
}

// ChangeMyPassword lets a user change their own password. It verifies
// currentPassword, replaces the hash, and clears MustChangePassword.
func (s *Service) ChangeMyPassword(ctx context.Context, id uuid.UUID, currentPassword, newPassword string) error {
	u, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return err
	}
	if u.SignsInWithVortex() {
		return userdom.ErrSignsInWithVortex
	}

	if err := bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(currentPassword)); err != nil {
		return userdom.ErrInvalidCurrentPassword
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("user svc: change password: hash: %w", err)
	}

	u.PasswordHash = string(hash)
	u.MustChangePassword = false
	u.UpdatedAt = time.Now()

	return s.repo.Update(ctx, u)
}

// Delete soft-deletes a user on a person's decision.
func (s *Service) Delete(ctx context.Context, id uuid.UUID) error {
	return s.repo.Delete(ctx, id)
}

// errNoDeactivationStore means the repository cannot tell why an account is
// closed. Only test stubs lack the capability.
var errNoDeactivationStore = errors.New("user svc: repository cannot close or reopen accounts by reason")

// DeactivateByIdentity closes an account because Identity no longer lists the
// person here.
func (s *Service) DeactivateByIdentity(ctx context.Context, id uuid.UUID) (bool, error) {
	store, ok := s.repo.(userdom.DeactivationStore)
	if !ok {
		return false, errNoDeactivationStore
	}
	return store.CloseByIdentity(ctx, id, "")
}

// Reactivate reopens a closed account on a person's decision.
func (s *Service) Reactivate(ctx context.Context, id uuid.UUID) (*userdom.User, error) {
	store, ok := s.repo.(userdom.DeactivationStore)
	if !ok {
		return nil, errNoDeactivationStore
	}
	if err := store.Reactivate(ctx, id); err != nil {
		return nil, err
	}
	return s.repo.FindByID(ctx, id)
}

// ListIncludingDeactivated returns a page of users, closed accounts included.
func (s *Service) ListIncludingDeactivated(ctx context.Context, page, pageSize int) ([]*userdom.User, int64, error) {
	store, ok := s.repo.(userdom.DeactivationStore)
	if !ok {
		return nil, 0, errNoDeactivationStore
	}
	offset, limit := pageBounds(page, pageSize)
	return store.ListIncludingDeactivated(ctx, offset, limit)
}
