package apikeysvc_test

// SPA-18987: a key is worth no more than its owner's account and membership.

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	apikeydom "github.com/Paca-AI/api/internal/domain/apikey"
	domainauth "github.com/Paca-AI/api/internal/domain/auth"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	apikeysvc "github.com/Paca-AI/api/internal/service/apikey"
)

type owner struct {
	err        error
	membership error
	asked      int
}

func (o *owner) FindByID(_ context.Context, id uuid.UUID) (*userdom.User, error) {
	return &userdom.User{ID: id, OIDCSub: "sub-1"}, o.err
}

func (o *owner) CheckOrRecall(context.Context, *userdom.User) error {
	o.asked++
	return o.membership
}

func TestAuthenticate_DependsOnTheOwner(t *testing.T) {
	dbDown := errors.New("database down")
	cases := []struct {
		name string
		own  owner
		want error
	}{
		{"member", owner{}, nil},
		{"account closed", owner{err: userdom.ErrNotFound}, apikeydom.ErrNotFound},
		{"account unreadable", owner{err: dbDown}, dbDown},
		{"left the company", owner{membership: domainauth.ErrNotMember}, domainauth.ErrNotMember},
		{"identity silent", owner{membership: domainauth.ErrMembershipUnavailable}, domainauth.ErrMembershipUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &stubRepo{findByHash: func(context.Context, string) (*apikeydom.APIKey, error) {
				return &apikeydom.APIKey{ID: uuid.New(), UserID: uuid.New()}, nil
			}}
			svc := apikeysvc.New(repo).WithOwners(&tc.own, &tc.own)
			if _, err := svc.Authenticate(context.Background(), "paca_key"); !errors.Is(err, tc.want) {
				t.Errorf("got %v, want %v", err, tc.want)
			}
		})
	}
}

// The shared agent key belongs to no person: there is no membership to ask about.
func TestAuthenticate_TheAgentKeyHasNoOwnerToCheck(t *testing.T) {
	own := &owner{err: userdom.ErrNotFound, membership: domainauth.ErrNotMember}
	svc := apikeysvc.New(&stubRepo{}).WithAgentKey("agent-key", uuid.New()).WithOwners(own, own)
	if _, err := svc.Authenticate(context.Background(), "agent-key"); err != nil || own.asked != 0 {
		t.Errorf("err %v, asked %d", err, own.asked)
	}
}
