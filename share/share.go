package share

import "encoding/json"

// CreateBody is the request body for creating a share link.
type CreateBody struct {
	Password string `json:"password"`
	Expires  string `json:"expires"`
	Unit     string `json:"unit"`
	// Recipients is the optional allow-list of registered user IDs. When the
	// field is absent or JSON null the share stays open to anyone who can
	// satisfy the link password (the historical behavior). When the field is
	// present (including an empty array) the share becomes recipient-restricted:
	// only logged-in users whose ID is in the validated list may read it, and an
	// empty list denies every account. The raw message is kept so the handler
	// can distinguish "not provided" from an explicit empty list.
	Recipients json.RawMessage `json:"recipients,omitempty"`
}

// UpdateBody is the request body for replacing a share's recipient list.
type UpdateBody struct {
	// Recipients is required. A JSON array (including []) replaces the list and
	// keeps the share recipient-restricted; JSON null removes the restriction
	// and reverts the share to the legacy open/password-only behavior.
	Recipients json.RawMessage `json:"recipients"`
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
	// Recipients is the optional allow-list of registered user IDs. It is only
	// consulted when RecipientRestricted is true (i.e. the list was explicitly
	// configured). Revoking a user by removing their ID from this slice takes
	// effect on the next request because every public request reloads the link.
	// No omitempty: an explicitly configured empty list (deny-all) must survive
	// a JSON/storm round-trip as an empty array rather than collapsing to nil.
	Recipients []uint `json:"recipients"`
	// RecipientRestricted marks a share that carries an explicit recipient
	// list. It stays true even when Recipients is empty, in which case no
	// registered account is authorized. Links created before this feature (and
	// shares whose recipient restriction was explicitly cleared) have it false.
	RecipientRestricted bool `json:"recipientRestricted,omitempty"`
}

// Restricted reports whether the share enforces a recipient allow-list.
func (l *Link) Restricted() bool {
	return l.RecipientRestricted
}

// AllowsUser reports whether the given user ID is on the share's recipient
// list. It is only meaningful for restricted shares.
func (l *Link) AllowsUser(userID uint) bool {
	for _, id := range l.Recipients {
		if id == userID {
			return true
		}
	}
	return false
}
