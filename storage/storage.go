package storage

import (
	"github.com/filebrowser/filebrowser/v2/audit"
	"github.com/filebrowser/filebrowser/v2/auth"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/share"
	"github.com/filebrowser/filebrowser/v2/users"
)

// Storage is a storage powered by a Backend which makes the necessary
// verifications when fetching and saving data to ensure consistency.
type Storage struct {
	Users    users.Store
	Share    *share.Storage
	Auth     *auth.Storage
	Settings *settings.Storage

	// Audit is the bounded in-memory audit log of successful mutating
	// requests. It is not persisted and is shared by every HTTP handler
	// through the same Storage instance. A nil value is lazily replaced with
	// a default-capacity store by the HTTP layer, which keeps direct
	// handler-level tests working without explicit wiring.
	Audit *audit.Store
}
