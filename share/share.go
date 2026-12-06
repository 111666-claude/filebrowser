package share

type CreateBody struct {
	Password string `json:"password"`
	Expires  string `json:"expires"`
	Unit     string `json:"unit"`
	// PinVersion requests an immutable single-file share. When set, the share
	// records the file's content identity (size + SHA-256) at creation time and
	// every later download only serves the exact bytes captured then. It is
	// rejected for directories.
	PinVersion bool `json:"pinVersion"`
}

// Link is the information needed to build a shareable link.
type Link struct {
	Hash         string `json:"hash" storm:"id,index"`
	Path         string `json:"path" storm:"index"`
	UserID       uint   `json:"userID"`
	Expire       int64  `json:"expire"`
	PasswordHash string `json:"password_hash,omitempty"`
	// Token is a random value that will only be set when PasswordHash is set. It is
	// URL-Safe and is used to download links in password-protected shares via a
	// query arg.
	Token string `json:"token,omitempty"`
	// Pinned marks a single-file share whose content is frozen to the version
	// identified by PinnedSize/PinnedHash. A pinned share is invalidated instead
	// of following the path when the source file is replaced, moved or deleted.
	Pinned bool `json:"pinned,omitempty"`
	// PinnedSize is the size in bytes of the pinned file content, recorded at
	// creation time. It lets a same-name replacement of a different length be
	// rejected without reading the whole file. Zero for unpinned shares.
	PinnedSize int64 `json:"pinnedSize,omitempty"`
	// PinnedHash is the lowercase hex SHA-256 digest of the pinned file content,
	// recorded at creation time. A share is only served when the current content
	// has exactly this digest. Empty for unpinned shares.
	PinnedHash string `json:"pinnedHash,omitempty"`
}
