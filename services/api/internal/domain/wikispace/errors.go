package wikispacedom

import "errors"

// Sentinel domain errors for the wikispace aggregate.
var (
	ErrSpaceNotFound = errors.New("wikispace: project has no wiki space")
	ErrLinkNotFound  = errors.New("wikispace: task wiki link not found")
	// ErrPageNotFound indicates the page is not in the project's space.
	ErrPageNotFound = errors.New("wikispace: page not found in the project's space")
	// ErrDisabled indicates the Wiki integration is not configured
	// (missing WIKI_API_URL / WIKI_API_TOKEN).
	ErrDisabled = errors.New("wikispace: wiki integration disabled")
	// ErrVisibilityInvalid indicates an unknown space visibility value.
	ErrVisibilityInvalid = errors.New("wikispace: visibility must be private, team_read or team_write")
	// ErrActorUnidentified indicates the caller cannot be named to the Wiki, so
	// the Wiki is not called.
	ErrActorUnidentified = errors.New("wikispace: the caller has no Vortex identity the Wiki can act as")
)
