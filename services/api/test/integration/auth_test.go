package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	globalroledom "github.com/Paca-AI/api/internal/domain/globalrole"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/platform/authz"
	jwttoken "github.com/Paca-AI/api/internal/platform/token"
	authsvc "github.com/Paca-AI/api/internal/service/auth"
	"github.com/Paca-AI/api/internal/transport/http/handler"
	"github.com/Paca-AI/api/internal/transport/http/router"
)

// -- fakes -------------------------------------------------------------------

type fakeUserRepo struct {
	byUsername map[string]*userdom.User
	byID       map[uuid.UUID]*userdom.User
}

var (
	fakeRoleIDUser  = uuid.MustParse("11111111-1111-1111-1111-111111111111")
	fakeRoleIDAdmin = uuid.MustParse("22222222-2222-2222-2222-222222222222")
)

func newFakeUserRepo() *fakeUserRepo {
	return &fakeUserRepo{
		byUsername: make(map[string]*userdom.User),
		byID:       make(map[uuid.UUID]*userdom.User),
	}
}

func (r *fakeUserRepo) FindByID(_ context.Context, id uuid.UUID) (*userdom.User, error) {
	u, ok := r.byID[id]
	if !ok {
		return nil, userdom.ErrNotFound
	}
	return u, nil
}

func (r *fakeUserRepo) FindByUsername(_ context.Context, username string) (*userdom.User, error) {
	u, ok := r.byUsername[username]
	if !ok {
		return nil, userdom.ErrNotFound
	}
	return u, nil
}

func (r *fakeUserRepo) FindByUsernameIncludingDeleted(ctx context.Context, username string) (*userdom.User, error) {
	return r.FindByUsername(ctx, username)
}

func (r *fakeUserRepo) FindByName(_ context.Context, name string) (*globalroledom.GlobalRole, error) {
	switch name {
	case userdom.RoleUser:
		return &globalroledom.GlobalRole{ID: fakeRoleIDUser, Name: userdom.RoleUser}, nil
	case userdom.RoleAdmin:
		return &globalroledom.GlobalRole{ID: fakeRoleIDAdmin, Name: userdom.RoleAdmin}, nil
	default:
		return nil, globalroledom.ErrNotFound
	}
}

// ListGlobalPermissions mô phỏng đúng cái DB thật làm: quyền lấy từ HÀNG vai
// trong global_roles, không suy ra từ tên vai trong claims. `DefaultGlobalRoles`
// chính là bộ quyền mà seed ghi xuống cho ba vai dựng sẵn.
func (r *fakeUserRepo) ListGlobalPermissions(_ context.Context, id uuid.UUID) ([]authz.Permission, error) {
	u, ok := r.byID[id]
	if !ok {
		return nil, nil
	}
	for _, def := range authz.DefaultGlobalRoles() {
		if def.Name == u.Role {
			return append([]authz.Permission(nil), def.Permissions...), nil
		}
	}
	return nil, nil
}

func (r *fakeUserRepo) ListProjectPermissions(context.Context, uuid.UUID, uuid.UUID) ([]authz.Permission, error) {
	return nil, nil
}

func (r *fakeUserRepo) Create(_ context.Context, u *userdom.User) error {
	r.byUsername[u.Username] = u
	r.byID[u.ID] = u
	return nil
}

func (r *fakeUserRepo) Update(_ context.Context, u *userdom.User) error {
	r.byUsername[u.Username] = u
	r.byID[u.ID] = u
	return nil
}
func (r *fakeUserRepo) List(_ context.Context, offset, limit int) ([]*userdom.User, int64, error) {
	all := make([]*userdom.User, 0, len(r.byID))
	for _, u := range r.byID {
		all = append(all, u)
	}
	total := int64(len(all))
	if offset >= len(all) {
		return nil, total, nil
	}
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}
	return all[offset:end], total, nil
}
func (r *fakeUserRepo) Delete(_ context.Context, id uuid.UUID) error {
	u, ok := r.byID[id]
	if !ok {
		return userdom.ErrNotFound
	}
	delete(r.byUsername, u.Username)
	delete(r.byID, id)
	return nil
}

type fakeRefreshStore struct{}

func (f *fakeRefreshStore) RecordFirstUse(_ context.Context, _ string, _ time.Duration) (*time.Time, error) {
	return nil, nil // always first use
}
func (f *fakeRefreshStore) RevokeFamily(_ context.Context, _ string, _ time.Duration) error {
	return nil
}
func (f *fakeRefreshStore) IsFamilyRevoked(_ context.Context, _ string) (bool, error) {
	return false, nil
}

// -- helpers -----------------------------------------------------------------

const testSecret = "test-secret-that-is-at-least-32-chars"

var testCookieCfg = handler.CookieConfig{
	Secure:            false,
	AccessTTL:         15 * time.Minute,
	RefreshTTL:        168 * time.Hour,
	RefreshSessionTTL: 24 * time.Hour,
}

// decodeErrorCode decodes the response body and returns the error_code field.
func decodeErrorCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var env struct {
		ErrorCode string `json:"error_code"`
	}
	if err := json.NewDecoder(w.Body).Decode(&env); err != nil {
		t.Fatalf("decode error code: %v", err)
	}
	return env.ErrorCode
}

func buildTestRouter(repo *fakeUserRepo) http.Handler {
	tm := jwttoken.New(testSecret, 15*time.Minute, 168*time.Hour)
	store := &fakeRefreshStore{}
	authService := authsvc.New(repo, tm, store, 168*time.Hour, 24*time.Hour)
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))

	return router.New(router.Deps{
		ProjectObjects: allProjectObjects{},
		// ADR-058 D7: POST /auth/login chỉ được đăng ký khi cờ này bật
		// (router.go:78). Bỏ trống = false = tuyến không tồn tại = 404.
		LocalLoginEnabled: true,
		TokenManager:      tm,
		Authorizer:        authz.NewAuthorizer(nil),
		Health:            handler.NewHealthHandler(),
		Auth:              handler.NewAuthHandler(authService, testCookieCfg),
		User:              handler.NewUserHandler(nil),
		Log:               log,
	})
}

// -- tests -------------------------------------------------------------------

func TestLoginSuccess(t *testing.T) {
	repo := newFakeUserRepo()

	hash, _ := bcrypt.GenerateFromPassword([]byte("password123"), bcrypt.MinCost)
	u := &userdom.User{
		ID:           uuid.New(),
		Username:     "testuser",
		PasswordHash: string(hash),
		Role:         userdom.RoleUser,
	}
	_ = repo.Create(context.Background(), u)

	r := buildTestRouter(repo)

	body, _ := json.Marshal(map[string]string{"username": "testuser", "password": "password123"})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	// Verify tokens are delivered as cookies.
	var hasAccess, hasRefresh bool
	for _, c := range w.Result().Cookies() {
		if c.Name == "access_token" {
			hasAccess = true
		}
		if c.Name == "refresh_token" {
			hasRefresh = true
		}
	}
	if !hasAccess || !hasRefresh {
		t.Fatalf("expected access_token and refresh_token cookies")
	}
}

func TestLoginWrongPassword(t *testing.T) {
	repo := newFakeUserRepo()

	hash, _ := bcrypt.GenerateFromPassword([]byte("correct-password"), bcrypt.MinCost)
	u := &userdom.User{
		ID:           uuid.New(),
		Username:     "testuser",
		PasswordHash: string(hash),
		Role:         userdom.RoleUser,
	}
	_ = repo.Create(context.Background(), u)

	r := buildTestRouter(repo)

	body, _ := json.Marshal(map[string]string{"username": "testuser", "password": "wrong-password"})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", w.Code, w.Body.String())
	}
	if code := decodeErrorCode(t, w); code != "AUTH_INVALID_CREDENTIALS" {
		t.Errorf("expected error_code AUTH_INVALID_CREDENTIALS, got %q", code)
	}
}

// ---------------------------------------------------------------------------
// Remember Me — cookie MaxAge
// ---------------------------------------------------------------------------

// loginRequestBody returns a JSON-encoded login body with an optional remember_me field.
func loginBody(t *testing.T, username, password string, rememberMe bool) *bytes.Reader {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"username":    username,
		"password":    password,
		"remember_me": rememberMe,
	})
	if err != nil {
		t.Fatalf("failed to marshal login body: %v", err)
	}
	return bytes.NewReader(b)
}

func seedLoginUser(t *testing.T, repo *fakeUserRepo) *userdom.User {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte("password123"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("failed to generate password hash for seed login user: %v", err)
	}
	u := &userdom.User{
		ID:           uuid.New(),
		Username:     "loginuser",
		PasswordHash: string(hash),
		Role:         userdom.RoleUser,
	}
	if err := repo.Create(context.Background(), u); err != nil {
		t.Fatalf("failed to seed login user in repo: %v", err)
	}
	return u
}

func TestLogin_RememberMe_True_LongLivedCookie(t *testing.T) {
	repo := newFakeUserRepo()
	seedLoginUser(t, repo)
	r := buildTestRouter(repo)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/auth/login",
		loginBody(t, "loginuser", "password123", true))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	for _, c := range w.Result().Cookies() {
		if c.Name == "refresh_token" {
			wantMaxAge := int(testCookieCfg.RefreshTTL.Seconds()) // 168h
			if c.MaxAge != wantMaxAge {
				t.Errorf("refresh_token MaxAge: want %d (168h), got %d", wantMaxAge, c.MaxAge)
			}
			return
		}
	}
	t.Fatal("refresh_token cookie not found")
}

func TestLogin_RememberMe_False_ShortLivedCookie(t *testing.T) {
	repo := newFakeUserRepo()
	seedLoginUser(t, repo)
	r := buildTestRouter(repo)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/auth/login",
		loginBody(t, "loginuser", "password123", false))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	for _, c := range w.Result().Cookies() {
		if c.Name == "refresh_token" {
			wantMaxAge := int(testCookieCfg.RefreshSessionTTL.Seconds()) // 24h
			if c.MaxAge != wantMaxAge {
				t.Errorf("refresh_token MaxAge: want %d (24h), got %d", wantMaxAge, c.MaxAge)
			}
			return
		}
	}
	t.Fatal("refresh_token cookie not found")
}

func TestLogin_RememberMe_Omitted_DefaultsToFalse(t *testing.T) {
	repo := newFakeUserRepo()
	seedLoginUser(t, repo)
	r := buildTestRouter(repo)

	// No remember_me field — should default to false → session TTL.
	body, _ := json.Marshal(map[string]string{"username": "loginuser", "password": "password123"})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	for _, c := range w.Result().Cookies() {
		if c.Name == "refresh_token" {
			wantMaxAge := int(testCookieCfg.RefreshSessionTTL.Seconds()) // 24h
			if c.MaxAge != wantMaxAge {
				t.Errorf("refresh_token MaxAge: want %d (24h session), got %d", wantMaxAge, c.MaxAge)
			}
			return
		}
	}
	t.Fatal("refresh_token cookie not found")
}

// -- ADR-058 D7: cửa mật khẩu là cửa phá kính ----------------------------------

// buildTestRouterNoLocalLogin dựng đúng router như buildTestRouter nhưng ĐÓNG
// cửa đăng nhập bằng mật khẩu, tức deployment đã có SSO (ADR-058 D7).
func buildTestRouterNoLocalLogin(repo *fakeUserRepo) http.Handler {
	tm := jwttoken.New(testSecret, 15*time.Minute, 168*time.Hour)
	store := &fakeRefreshStore{}
	authService := authsvc.New(repo, tm, store, 168*time.Hour, 24*time.Hour)
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))

	return router.New(router.Deps{
		ProjectObjects:    allProjectObjects{},
		LocalLoginEnabled: false,
		TokenManager:      tm,
		Authorizer:        authz.NewAuthorizer(nil),
		Health:            handler.NewHealthHandler(),
		Auth:              handler.NewAuthHandler(authService, testCookieCfg),
		User:              handler.NewUserHandler(nil),
		Log:               log,
	})
}

// TestLogin_LocalLoginDisabled_RouteAbsent là cổng ĐỐI CHỨNG cho ADR-058 D7.
//
// Trước bản vá này KHÔNG có phép kiểm nào đo hành vi ấy: mọi bộ khung test bỏ
// trống LocalLoginEnabled, nên tất cả đều chạy ở nhánh "cửa đóng" một cách tình
// cờ và cùng đỏ ở bước đăng nhập. Nếu cờ bị nối sai và cửa mật khẩu mở toang
// trên một deployment có SSO, sẽ không cổng nào đỏ. Phép kiểm này đóng khe đó.
func TestLogin_LocalLoginDisabled_RouteAbsent(t *testing.T) {
	repo := newFakeUserRepo()

	hash, _ := bcrypt.GenerateFromPassword([]byte("password123"), bcrypt.MinCost)
	_ = repo.Create(context.Background(), &userdom.User{
		ID:           uuid.New(),
		Username:     "testuser",
		PasswordHash: string(hash),
		Role:         userdom.RoleUser,
	})

	r := buildTestRouterNoLocalLogin(repo)

	body, _ := json.Marshal(map[string]string{
		"username": "testuser",
		"password": "password123",
	})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	// 404, KHÔNG phải 401: tuyến không tồn tại, nên thông tin đăng nhập đúng
	// cũng không lọt qua được. Một 200 ở đây nghĩa là cửa phá kính đang mở.
	if w.Code != http.StatusNotFound {
		t.Fatalf("cửa mật khẩu phải vắng mặt: want 404, got %d: %s", w.Code, w.Body.String())
	}

	// Phần còn lại của router vẫn sống — chứng minh 404 ở trên là do CỜ, không
	// phải do router hỏng hay tiền tố đường dẫn sai.
	cfgReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/auth/config", nil)
	cfgW := httptest.NewRecorder()
	r.ServeHTTP(cfgW, cfgReq)
	if cfgW.Code != http.StatusOK {
		t.Fatalf("/auth/config phải còn sống: want 200, got %d: %s", cfgW.Code, cfgW.Body.String())
	}
}
