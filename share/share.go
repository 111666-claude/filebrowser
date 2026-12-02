package share

type CreateBody struct {
	Password string `json:"password"`
	Expires  string `json:"expires"`
	Unit     string `json:"unit"`
	// MaxDownloads is the maximum number of successful downloads allowed on
	// the link. Zero (the default) means unlimited.
	MaxDownloads int64 `json:"maxDownloads"`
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
	// MaxDownloads is the maximum number of successful downloads allowed. Zero
	// means unlimited. Records written before this field existed decode to zero,
	// so they keep behaving as unlimited shares.
	MaxDownloads int64 `json:"maxDownloads,omitempty"`
	// Downloads counts downloads that completed successfully. It is only
	// incremented once the transfer has finished, so failed transfers do not
	// consume a slot.
	Downloads int64 `json:"downloads,omitempty"`
}

// IsDownloadExhausted reports whether the share has no slots left, counting
// the given number of in-flight downloads.
func (l *Link) IsDownloadExhausted(inFlight int64) bool {
	return l.MaxDownloads > 0 && l.Downloads+inFlight >= l.MaxDownloads
}

// RemainingDownloads returns the number of slots that may still be claimed,
// counting the given number of in-flight downloads. It returns -1 for
// unlimited shares.
func (l *Link) RemainingDownloads(inFlight int64) int64 {
	if l.MaxDownloads <= 0 {
		return -1
	}

	remaining := l.MaxDownloads - l.Downloads - inFlight
	if remaining < 0 {
		return 0
	}
	return remaining
}
