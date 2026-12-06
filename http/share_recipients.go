package fbhttp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/golang-jwt/jwt/v5"
	"github.com/golang-jwt/jwt/v5/request"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/share"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/users"
)

// parseRecipientList decodes an optional recipients payload.
//
// The raw message lets the callers distinguish three states:
//   - no field present (len(raw) == 0): the feature is not used;
//   - JSON null: restriction explicitly cleared (legacy open behavior);
//   - a JSON array (possibly empty): an explicit allow-list, where an empty
//     array means "no account is allowed".
func parseRecipientList(raw json.RawMessage) (ids []uint, restricted bool, err error) {
	if len(raw) == 0 {
		return nil, false, nil
	}

	trimmed := bytes.TrimSpace(raw)
	if string(trimmed) == "null" {
		return nil, false, nil
	}

	var idsValue []uint
	if err := json.Unmarshal(trimmed, &idsValue); err != nil {
		return nil, false, fmt.Errorf("invalid recipients list: %w", err)
	}

	return idsValue, true, nil
}

// validateShareRecipients resolves every recipient ID against the live user
// store and rejects accounts that do not exist on this instance or are
// deactivated. IDs are de-duplicated while preserving order. This is the single
// choke point used by share creation and recipient-list updates so the two
// write paths cannot drift.
func validateShareRecipients(store *storage.Storage, server *settings.Server, ids []uint) ([]uint, int, error) {
	validated := make([]uint, 0, len(ids))
	seen := make(map[uint]struct{}, len(ids))

	for _, id := range ids {
		if id == 0 {
			return nil, http.StatusBadRequest, fmt.Errorf("invalid recipient id %d", id)
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}

		user, err := store.Users.Get(server.Root, server.FollowExternalSymlinks, id)
		if err != nil {
			if errors.Is(err, fberrors.ErrNotExist) {
				// A recipient ID that no registered account backs is the
				// cross-instance / stale-account case: the admin must not be
				// able to grant access to an identity this instance does not
				// know.
				return nil, http.StatusBadRequest, fmt.Errorf("recipient account %d does not exist on this instance", id)
			}
			return nil, http.StatusInternalServerError, err
		}

		if user.Disabled {
			return nil, http.StatusBadRequest, fmt.Errorf("recipient account %q is deactivated and cannot be added to a share", user.Username)
		}

		validated = append(validated, id)
	}

	return validated, 0, nil
}

// authenticateShareRecipient identifies the logged-in user making a public
// share request. Unlike the management endpoints, the public share router is
// not behind withUser, so the JWT is verified here against the server key and
// the user record is reloaded from the store on every request. Reloading is
// what makes list revocation, account deletion and deactivation effective
// immediately rather than waiting for a token or cache to expire.
//
// It returns:
//   - the fresh user and status 0 when the request carries a valid token for
//     an active account;
//   - a nil user and an HTTP status (401 for missing/invalid/expired token or
//     a deleted account, 403 for a deactivated account) when access must be
//     denied;
//   - a non-zero status is returned alongside a non-nil error only for
//     unexpected storage failures.
func authenticateShareRecipient(r *http.Request, d *data) (*users.User, int, error) {
	keyFunc := func(_ *jwt.Token) (interface{}, error) {
		return d.settings.Key, nil
	}

	var claims authToken
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithExpirationRequired(),
	)

	token, err := request.ParseFromRequest(r, &extractor{}, keyFunc,
		request.WithClaims(&claims), request.WithParser(parser))
	if err != nil || token == nil || !token.Valid {
		return nil, http.StatusUnauthorized, nil
	}

	user, err := d.store.Users.Get(d.server.Root, d.server.FollowExternalSymlinks, claims.User.ID)
	if err != nil {
		if errors.Is(err, fberrors.ErrNotExist) {
			return nil, http.StatusUnauthorized, nil
		}
		return nil, http.StatusInternalServerError, err
	}

	if user.Disabled {
		return nil, http.StatusForbidden, nil
	}

	return user, 0, nil
}

// authorizeShareRecipient applies the single authorization decision shared by
// the public share metadata handler and both download paths (single file and
// directory archive). The share's own link password/token gate is evaluated
// before this function by authenticateShareRequest.
func authorizeShareRecipient(r *http.Request, d *data, link *share.Link) (int, error) {
	if !link.Restricted() {
		return 0, nil
	}

	recipient, status, err := authenticateShareRecipient(r, d)
	if err != nil || status != 0 {
		return status, err
	}

	if !link.AllowsUser(recipient.ID) {
		return http.StatusForbidden, nil
	}

	return 0, nil
}
