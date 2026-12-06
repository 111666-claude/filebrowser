package share

// CreateBody is the payload accepted when creating a share link.
type CreateBody struct {
	Password string `json:"password"`
	Expires  string `json:"expires"`
	Unit     string `json:"unit"`

	// DropOnly turns the link into an upload-only ("drop-off") share: visitors
	// holding the link can create new files inside the shared directory but can
	// never list, read, overwrite or delete anything. It defaults to false, so
	// existing links keep their read/download semantics.
	DropOnly bool `json:"dropOnly"`
	// MaxFileSize is the per-file upload limit in bytes. Zero means no limit.
	// Only meaningful when DropOnly is true.
	MaxFileSize int64 `json:"maxFileSize"`
	// AllowExtensions is an allowlist of lower-cased suffixes (each including
	// the leading dot, e.g. ".pdf") accepted by a drop-off link. An empty list
	// accepts every suffix. Only meaningful when DropOnly is true.
	AllowExtensions []string `json:"allowExtensions"`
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

	// DropOnly marks an upload-only share (see CreateBody.DropOnly). It is a
	// plain bool so the zero value — a classic read/download share — remains
	// the default for every link created before this field existed.
	DropOnly bool `json:"drop_only"`
	// MaxFileSize and AllowExtensions constrain uploads on a drop-off share and
	// are ignored for regular shares.
	MaxFileSize     int64    `json:"max_file_size,omitempty"`
	AllowExtensions []string `json:"allow_extensions,omitempty"`
}
