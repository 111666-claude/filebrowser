package fbhttp

import (
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/afero"
	"github.com/tomasen/realip"

	"github.com/filebrowser/filebrowser/v2/audit"
)

// auditListResponse is the bounded result of an audit query. Items follows the
// requested ordering; Total counts every retained entry matching the filter
// before pagination.
type auditListResponse struct {
	Items  []*audit.Entry `json:"items"`
	Total  int            `json:"total"`
	Limit  int            `json:"limit"`
	Offset int            `json:"offset"`
}

// auditGetHandler serves the bounded operation audit query:
//
//	GET /api/audit?userID=<id>&username=<name>&action=<action>&
//	            start=<RFC3339|unix>&end=<RFC3339|unix>&
//	            limit=<n>&offset=<n>&order=asc|desc
//
// Administrators may filter by any user and time range. Authenticated
// non-administrators are always scoped to their own entries: any user filter
// they supply is ignored, so they can never read another user's records.
var auditGetHandler = withUser(auditGetHandlerImpl)

func auditGetHandlerImpl(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	q := r.URL.Query()

	f := audit.Filter{
		Action: audit.ParseAction(q.Get("action")),
		Start:  parseAuditTime(q, "start", "from", "startTime", "since"),
		End:    parseAuditTime(q, "end", "to", "endTime", "until"),
		Limit:  audit.NormalizeLimit(parseAuditInt(q, "limit", "pageSize", "per_page")),
		Offset: audit.NormalizeOffset(parseAuditInt(q, "offset")),
		Desc:   !strings.EqualFold(strings.TrimSpace(q.Get("order")), "asc"),
	}

	// A page parameter is a convenience for clients that prefer 1-based pages.
	if q.Get("offset") == "" {
		if page := parseAuditInt(q, "page"); page > 0 {
			f.Offset = audit.NormalizeOffset((page - 1) * f.Limit)
		}
	}

	if d.user.Perm.Admin {
		switch {
		case q.Get("userID") != "" || q.Get("userId") != "" || q.Get("user_id") != "" || q.Get("user") != "":
			raw := strings.TrimSpace(firstQueryValue(q, "userID", "userId", "user_id", "user"))
			if id, err := strconv.ParseUint(raw, 10, 0); err == nil {
				f.UserID = uint(id)
			} else {
				// A non-numeric user filter is treated as an exact username.
				f.Username = raw
			}
		case strings.TrimSpace(q.Get("username")) != "":
			f.Username = strings.TrimSpace(q.Get("username"))
		}
	} else {
		// Ordinary users can only inspect their own audit trail.
		f.UserID = d.user.ID
		f.Username = ""
	}

	entries, total := d.AuditStore().Query(f)
	if entries == nil {
		entries = []*audit.Entry{}
	}

	return renderJSON(w, r, &auditListResponse{
		Items:  entries,
		Total:  total,
		Limit:  f.Limit,
		Offset: f.Offset,
	})
}

// AuditStore returns the shared bounded audit store, lazily creating a
// default-capacity one when the Storage was built without explicit wiring
// (for example in handler-level tests).
func (d *data) AuditStore() *audit.Store {
	if d.store == nil {
		return nil
	}
	if d.store.Audit == nil {
		d.store.Audit = audit.NewStore(audit.DefaultCapacity)
	}
	return d.store.Audit
}

// recordAudit appends one success-only audit entry for the current request.
// It must be called only after the mutating operation has committed and the
// handler has decided the request succeeded.
func (d *data) recordAudit(r *http.Request, action audit.Action, path, destination string, affected int) {
	store := d.AuditStore()
	if store == nil || d.user == nil {
		return
	}

	entry := &audit.Entry{
		UserID:    d.user.ID,
		Username:  d.user.Username,
		Action:    action,
		Path:      audit.NormalizePath(path),
		Result:    audit.ResultSuccess,
		RequestID: requestIDFromContext(r),
		Affected:  affected,
		IP:        realip.FromRequest(r),
	}
	if strings.TrimSpace(destination) != "" {
		entry.Destination = audit.NormalizePath(destination)
	}

	store.Record(entry)
}

// countTreeEntries counts every filesystem node under root, including root
// itself and every directory entry. Best-effort: unreadable subtrees are
// skipped rather than failing the audited operation.
func countTreeEntries(fs afero.Fs, root string) int {
	var count int
	_ = afero.Walk(fs, root, func(_ string, _ os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		count++
		return nil
	})
	return count
}

func firstQueryValue(q url.Values, keys ...string) string {
	for _, k := range keys {
		if v := q.Get(k); v != "" {
			return v
		}
	}
	return ""
}

func parseAuditInt(q url.Values, keys ...string) int {
	raw := strings.TrimSpace(firstQueryValue(q, keys...))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0
	}
	return n
}

// parseAuditTime accepts RFC3339/RFC3339Nano timestamps (including the
// common case where an unencoded "+08:00" offset has its '+' decoded as a
// space by query parsing), "2006-01-02 15:04:05" style timestamps, and
// Unix seconds (or milliseconds for large values).
func parseAuditTime(q url.Values, keys ...string) time.Time {
	raw := strings.TrimSpace(firstQueryValue(q, keys...))
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t
	}
	// A '+' timezone offset sent unencoded in a query string is decoded as a
	// space; RFC3339 itself contains no spaces, so restore the offset sign.
	if t, err := time.Parse(time.RFC3339Nano, strings.Replace(raw, " ", "+", 1)); err == nil {
		return t
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC()
		}
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if n > 1_000_000_000_000 {
			return time.UnixMilli(n).UTC()
		}
		return time.Unix(n, 0).UTC()
	}
	return time.Time{}
}
