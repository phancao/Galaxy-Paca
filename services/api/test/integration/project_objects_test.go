package integration_test

import (
	"context"

	projectobjectdom "github.com/Paca-AI/api/internal/domain/projectobject"
)

// allProjectObjects answers "belongs" to every ownership question. The suites
// in this package run on in-memory services that have no shared store to ask;
// the real answers are covered against Postgres in test/e2e and the guard
// itself in internal/transport/http/middleware.
type allProjectObjects struct{}

func (allProjectObjects) AllBelong(context.Context, projectobjectdom.Query) (bool, error) {
	return true, nil
}
