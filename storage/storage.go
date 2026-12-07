package storage

import (
	"github.com/filebrowser/filebrowser/v2/auth"
	"github.com/filebrowser/filebrowser/v2/rulepolicy"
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

	// RuleDrafts holds the in-memory rule preview tickets shared by every
	// HTTP handler in the process. RulePublisher serializes version-checked
	// publishes against Settings. Both are wired by the bolt constructor and
	// lazily initialized by the HTTP layer for alternative/test storages.
	RuleDrafts    *rulepolicy.DraftStore
	RulePublisher *rulepolicy.Publisher
}
