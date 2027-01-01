package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/Paca-AI/api/internal/platform/authz"
)

// ListAgentProjectPermissions returns the permissions of the agent's role in
// the project, as a current member.
func (s *AuthzPermissionStore) ListAgentProjectPermissions(ctx context.Context, agentID, projectID uuid.UUID) ([]authz.Permission, error) {
	perms, err := s.currentMemberPermissions(ctx, "agent_id", agentID, projectID)
	if err != nil {
		return nil, fmt.Errorf("authz store: list agent project permissions: %w", err)
	}
	return perms, nil
}
