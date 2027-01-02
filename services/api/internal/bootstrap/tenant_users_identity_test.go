package bootstrap

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"

	userdom "github.com/Paca-AI/api/internal/domain/user"
)

// recordingUserService keeps what the sync door handed to the user service.
type recordingUserService struct {
	memUserService
	createIn  userdom.CreateInput
	updateIn  userdom.AdminUpdateInput
	updateErr error
}

func (s *recordingUserService) Create(ctx context.Context, in userdom.CreateInput) (*userdom.User, error) {
	s.createIn = in
	return s.memUserService.Create(ctx, in)
}

func (s *recordingUserService) AdminUpdate(ctx context.Context, id uuid.UUID, in userdom.AdminUpdateInput) (*userdom.User, error) {
	s.updateIn = in
	if s.updateErr != nil {
		return nil, s.updateErr
	}
	return s.memUserService.AdminUpdate(ctx, id, in)
}

func recordingMux(t *testing.T) (*tenantMux, *recordingUserService) {
	t.Helper()
	m := usersMux(t, testSecret, map[string]*memUserService{"tmo": {tenant: "tmo"}})
	svc := &recordingUserService{}
	m.internal.byCode["tmo"].userService = svc
	return m, svc
}

// SPA-18928: this door is how the directory sync writes email and oidc_sub, so
// it has to say it is the directory; without that the user service refuses.
func TestUserPlaneWritesAsTheDirectory(t *testing.T) {
	m, svc := recordingMux(t)

	w := do(t, m, http.MethodPost, "/internal/tenant-users", testSecret,
		`{"tenant":"tmo","username":"a","password":"x","email":"a@tmo.vn","oidc_sub":"sub-a"}`)
	if w.Code != http.StatusOK || !svc.createIn.FromDirectory {
		t.Fatalf("create: code %d, from directory %v", w.Code, svc.createIn.FromDirectory)
	}

	w = do(t, m, http.MethodPatch, "/internal/tenant-users", testSecret,
		`{"tenant":"tmo","id":"`+uuid.NewString()+`","email":"b@tmo.vn","oidc_sub":"sub-b"}`)
	if w.Code != http.StatusOK || !svc.updateIn.FromDirectory {
		t.Fatalf("update: code %d, from directory %v", w.Code, svc.updateIn.FromDirectory)
	}
	if *svc.updateIn.Email != "b@tmo.vn" || *svc.updateIn.OIDCSub != "sub-b" {
		t.Fatalf("identity not passed through: %+v", svc.updateIn)
	}
}

// The sync tries the next username on one conflict and skips the person on the
// other, so it must be able to tell them apart.
func TestUserPlaneNamesTheConflict(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{userdom.ErrUsernameTaken, "USER_USERNAME_TAKEN"},
		{userdom.ErrIdentityTaken, "USER_IDENTITY_TAKEN"},
		{userdom.ErrNotFound, "CREATE_FAILED"},
	} {
		m, svc := recordingMux(t)
		svc.failNew = c.err
		w := do(t, m, http.MethodPost, "/internal/tenant-users", testSecret,
			`{"tenant":"tmo","username":"a","password":"x"}`)
		if w.Code != http.StatusConflict || errCode(t, w) != c.want {
			t.Fatalf("%v: want 409 %s, got %d %s", c.err, c.want, w.Code, w.Body.String())
		}
	}

	m, svc := recordingMux(t)
	svc.updateErr = userdom.ErrIdentityTaken
	w := do(t, m, http.MethodPatch, "/internal/tenant-users", testSecret,
		`{"tenant":"tmo","id":"`+uuid.NewString()+`","email":"b@tmo.vn"}`)
	if w.Code != http.StatusConflict || errCode(t, w) != "USER_IDENTITY_TAKEN" {
		t.Fatalf("update: want 409 USER_IDENTITY_TAKEN, got %d %s", w.Code, w.Body.String())
	}
}
