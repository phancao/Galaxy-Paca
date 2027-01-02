package bootstrap

// SPA-18987: the directory's door shows closed accounts, closes people who left
// and gives a returning person their own account. Paca asks Identity itself each
// time; the caller's word is not enough.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	domainauth "github.com/Paca-AI/api/internal/domain/auth"
	userdom "github.com/Paca-AI/api/internal/domain/user"
)

type fixedGate struct {
	check    error
	reopened *userdom.User
	reopen   error
}

func (g fixedGate) Check(context.Context, *userdom.User) error { return g.check }
func (g fixedGate) Reopen(context.Context, string) (*userdom.User, error) {
	return g.reopened, g.reopen
}

func doorTo(t *testing.T, svc *memUserService, gate memberGate) *tenantMux {
	t.Helper()
	m := usersMux(t, testSecret, map[string]*memUserService{"tmo": svc})
	m.internal.byCode["tmo"].membership = gate
	return m
}

func TestListShowsClosedAccountsOnlyOnRequest(t *testing.T) {
	now := time.Now()
	svc := &memUserService{
		rows:   []*userdom.User{{ID: uuid.New(), Username: "open"}},
		closed: []*userdom.User{{ID: uuid.New(), Username: "gone", DeletedAt: &now, DeactivationReason: userdom.DeactivatedByAdmin}},
	}
	m := doorTo(t, svc, fixedGate{})
	for query, want := range map[string]int{"": 1, "&include_deactivated=true": 2} {
		w := do(t, m, http.MethodGet, "/internal/tenant-users?tenant=tmo"+query, testSecret, "")
		var body struct {
			Data struct {
				Items []map[string]any `json:"items"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Data.Items) != want {
			t.Fatalf("%q: %d items, want %d (%v)", query, len(body.Data.Items), want, err)
		}
		if want == 2 && (body.Data.Items[1]["deactivation_reason"] != "admin" || body.Data.Items[1]["deleted_at"] == nil) {
			t.Errorf("closed row: %v", body.Data.Items[1])
		}
	}
}

func TestClosingForIdentityAsksIdentityFirst(t *testing.T) {
	linked := &userdom.User{ID: uuid.New(), OIDCSub: "5d3c1f0e-7a52-4c38-9a53-0c1f5e2b7a10"}
	cases := []struct {
		name   string
		user   *userdom.User
		gate   memberGate
		status int
		code   string
	}{
		{"left", linked, fixedGate{check: domainauth.ErrNotMember}, http.StatusOK, ""},
		{"still a member", linked, fixedGate{}, http.StatusConflict, "STILL_A_MEMBER"},
		{"identity silent", linked, fixedGate{check: domainauth.ErrMembershipUnavailable}, http.StatusServiceUnavailable, "AUTH_MEMBERSHIP_UNAVAILABLE"},
		{"not linked", &userdom.User{ID: uuid.New()}, fixedGate{check: domainauth.ErrNotMember}, http.StatusConflict, "NOT_A_VORTEX_PERSON"},
		{"service account", &userdom.User{ID: uuid.New(), OIDCSub: "5d3c1f0e-7a52-4c38-9a53-0c1f5e2b7a10", IsService: true}, fixedGate{check: domainauth.ErrNotMember}, http.StatusConflict, "NOT_A_VORTEX_PERSON"},
		{"no Vortex here", linked, nil, http.StatusConflict, "MEMBERSHIP_NOT_CONFIGURED"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &memUserService{byID: tc.user}
			w := do(t, doorTo(t, svc, tc.gate), http.MethodDelete,
				"/internal/tenant-users?tenant=tmo&reason=identity&id="+tc.user.ID.String(), testSecret, "")
			if w.Code != tc.status || (tc.code != "" && errCode(t, w) != tc.code) {
				t.Errorf("got %d %s", w.Code, w.Body.String())
			}
			if closed := len(svc.departed) == 1; closed != (tc.status == http.StatusOK) || len(svc.deleted) != 0 {
				t.Errorf("closed for identity %v, as an admin %d", svc.departed, len(svc.deleted))
			}
		})
	}
}

func TestCreatingAReturningPersonReopensTheirAccount(t *testing.T) {
	const body = `{"tenant":"tmo","username":"a","password":"x","oidc_sub":"5d3c1f0e-7a52-4c38-9a53-0c1f5e2b7a10"}`
	old := &userdom.User{ID: uuid.New(), Username: "alice", OIDCSub: "5d3c1f0e-7a52-4c38-9a53-0c1f5e2b7a10"}

	svc := &memUserService{failNew: userdom.ErrDeactivated}
	w := do(t, doorTo(t, svc, fixedGate{reopened: old}), http.MethodPost, "/internal/tenant-users", testSecret, body)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), old.ID.String()) || !strings.Contains(w.Body.String(), `"reopened":true`) {
		t.Errorf("returning member: %d %s", w.Code, w.Body.String())
	}
	for name, c := range map[string]struct {
		gate   memberGate
		status int
		code   string
	}{
		"closed by an admin": {fixedGate{reopen: userdom.ErrDeactivated}, http.StatusConflict, "USER_DEACTIVATED"},
		"not a member":       {fixedGate{reopen: domainauth.ErrNotMember}, http.StatusConflict, "AUTH_NOT_MEMBER"},
		"identity silent":    {fixedGate{reopen: domainauth.ErrMembershipUnavailable}, http.StatusServiceUnavailable, "AUTH_MEMBERSHIP_UNAVAILABLE"},
		"no Vortex here":     {nil, http.StatusConflict, "USER_DEACTIVATED"},
	} {
		w := do(t, doorTo(t, svc, c.gate), http.MethodPost, "/internal/tenant-users", testSecret, body)
		if w.Code != c.status || errCode(t, w) != c.code {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
}
