// Package auth holds JWT claims and the auth service contract.
package auth

import "github.com/golang-jwt/jwt/v5"

// Claims is the payload embedded in every JWT issued by the service.
type Claims struct {
	jwt.RegisteredClaims
	Username string `json:"username"`
	Role     string `json:"role"`
	// Kind distinguishes "access" from "refresh" tokens.
	Kind string `json:"kind"`
	// FamilyID links all tokens that originate from the same login session.
	// Used for refresh-token rotation and reuse detection.
	FamilyID string `json:"fid"`
	// RememberMe is true when the user opted into a persistent session.
	// Propagated through refresh-token rotation to preserve the original
	// session lifetime preference.
	RememberMe bool `json:"rme"`
	// SignedInAt is when the session began. Carried unchanged through every
	// rotation of the refresh token, it bounds the whole session (SPA-18987).
	// It also tells which sessions began before their account's were all ended
	// (SPA-19262). Nil on tokens issued before it existed, and on those of a
	// caller that names no session.
	SignedInAt *jwt.NumericDate `json:"sia,omitempty"`
	// MustChangePassword is true when the user is required to change their
	// password before accessing any other endpoint (e.g. after admin creation
	// or admin password reset).
	MustChangePassword bool `json:"mcp,omitempty"`
	// AgentID is optionally set when authenticating via agent API key with
	// X-Agent-ID header to identify which agent is performing the action.
	AgentID *string `json:"agent_id,omitempty"`
	// Tenant names the workspace this session belongs to. One process serves
	// several tenants, each with its own database, so the claim is what tells
	// a request which one to go to.
	//
	// The signature covering it is checked before it picks a tenant, and that
	// tenant's own middleware checks it again and refuses a token naming
	// anyone else.
	//
	// Empty only in a deployment without SSO, whose single tenant has no name.
	// A named tenant refuses a token without it.
	Tenant string `json:"tenant,omitempty"`
}
