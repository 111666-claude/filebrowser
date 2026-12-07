package fbhttp

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/spf13/afero"

	"github.com/filebrowser/filebrowser/v2/rulepolicy"
	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/users"
)

// maxRulesBody bounds the preview/publish request body. Rule lists and
// representative paths are small configuration payloads.
const maxRulesBodySize = 1 << 20 // 1 MiB

// rulesStateResponse is the current published global rule set and its version.
type rulesStateResponse struct {
	Version     int64        `json:"version"`
	PublishedAt int64        `json:"publishedAt"`
	Rules       []rules.Rule `json:"rules"`
}

// rulesStateHandler returns the live (published) global rules plus revision.
// It is admin-only; the rules themselves are also exposed through GET /api/settings.
var rulesStateHandler = withAdmin(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	return renderJSON(w, r, rulesStateResponse{
		Version:     d.settings.RulesVersion,
		PublishedAt: d.settings.RulesPublishedAt,
		Rules:       d.settings.Rules,
	})
})

// rulesPreviewRequest is the draft analysis request.
type rulesPreviewRequest struct {
	// Rules is the candidate global rule set. It is never saved by this call.
	Rules []rules.Rule `json:"rules"`
	// Paths are the representative virtual paths to diff.
	Paths []string `json:"paths"`
	// UserIDs selects the users the table is computed for. Empty means all
	// existing users.
	UserIDs []uint `json:"userIds"`
	// TTLSeconds sets the lifetime of the publishable draft ticket. Defaults to
	// rulepolicy.DefaultDraftTTL and is clamped to [1s, 1h].
	TTLSeconds int `json:"ttlSeconds"`
}

// rulesPreviewResponse is the diff table wrapped with the draft ticket needed
// to publish exactly the analyzed candidate.
type rulesPreviewResponse struct {
	DraftID        string                    `json:"draftId"`
	BaseVersion    int64                     `json:"baseVersion"`
	CurrentVersion int64                     `json:"currentVersion"`
	ExpiresAt      time.Time                 `json:"expiresAt"`
	TTLSeconds     int                       `json:"ttlSeconds"`
	Rows           []rulepolicy.Row          `json:"rows"`
	Summary        rulepolicy.Summary        `json:"summary"`
	SelfLock       rulepolicy.SelfLockReport `json:"selfLock"`
}

// rulesPreviewHandler computes the old-vs-new capability diff without touching
// live settings or access. It creates an in-memory draft ticket bound to the
// current rules version; publishing requires that ticket.
var rulesPreviewHandler = withAdmin(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	req := &rulesPreviewRequest{}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxRulesBodySize)
	}
	if err := json.NewDecoder(r.Body).Decode(req); err != nil {
		return http.StatusBadRequest, err
	}
	if len(req.Paths) == 0 {
		return http.StatusBadRequest, errors.New("at least one representative path is required")
	}

	// Validate/normalize the candidate up front so the table and the eventual
	// commit evaluate exactly the rules that would be stored.
	candidate, err := rulepolicy.PrepareRules(req.Rules)
	if err != nil {
		writeRuleAPIError(w, http.StatusBadRequest, "invalid_rules", err.Error(), nil)
		return 0, nil
	}

	subjects, err := d.previewSubjects(req.UserIDs)
	if err != nil {
		return http.StatusBadRequest, err
	}

	admin := adminPolicySubject(d.user)
	probes := adminSelfLockProbes(d.user)

	report, err := rulepolicy.BuildReport(
		d.settings.Rules, candidate, subjects, req.Paths,
		d.server.CaseInsensitiveFs, admin, probes,
	)
	if err != nil {
		return http.StatusBadRequest, err
	}

	ttl := clampDraftTTL(req.TTLSeconds)
	draft := d.RulePolicy().Drafts().Create(&rulepolicy.Draft{
		BaseVersion: d.settings.RulesVersion,
		Rules:       candidate,
		Paths:       rulepolicy.DedupePaths(req.Paths),
		UserIDs:     req.UserIDs,
		TTLSeconds:  ttl,
		CreatedBy:   d.user.ID,
		Report:      report,
	})

	return renderJSON(w, r, rulesPreviewResponse{
		DraftID:        draft.ID,
		BaseVersion:    draft.BaseVersion,
		CurrentVersion: d.settings.RulesVersion,
		ExpiresAt:      draft.ExpiresAt,
		TTLSeconds:     draft.TTLSeconds,
		Rows:           report.Rows,
		Summary:        report.Summary,
		SelfLock:       report.SelfLock,
	})
})

// rulesPublishRequest accepts a preview draft reference. The several id/token
// field names are accepted as aliases because the preview terminology varies
// between clients and the feature is also exercised by external tooling.
type rulesPublishRequest struct {
	DraftID      string `json:"draftId"`
	DraftIDAlt   string `json:"draft_id"`
	PreviewID    string `json:"previewId"`
	PreviewIDAlt string `json:"preview_id"`
	PreviewToken string `json:"previewToken"`
	Token        string `json:"token"`

	// Client version hints; any of these is honored when present.
	BaseVersion     *int64 `json:"baseVersion"`
	ExpectedVersion *int64 `json:"expectedVersion"`
	Version         *int64 `json:"version"`

	// Inline candidate support for stateless callers/tests: when no draft
	// reference is given but rules + baseVersion are supplied, the same
	// validation pipeline runs on an ephemeral draft.
	Rules      []rules.Rule `json:"rules"`
	TTLSeconds int          `json:"ttlSeconds"`
}

// rulesPublishResponse is the committed new revision.
type rulesPublishResponse struct {
	DraftID         string       `json:"draftId"`
	Version         int64        `json:"version"`
	PreviousVersion int64        `json:"previousVersion"`
	PublishedAt     int64        `json:"publishedAt"`
	Rules           []rules.Rule `json:"rules"`
}

// rulesPublishHandler re-validates the draft version and the administrator's
// reachable paths under the candidate, then commits atomically. Every rejection
// happens before the single settings save, so a rejected publish has no
// effect on live access.
var rulesPublishHandler = withAdmin(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	req := &rulesPublishRequest{}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxRulesBodySize)
	}
	if err := json.NewDecoder(r.Body).Decode(req); err != nil {
		return http.StatusBadRequest, err
	}

	draftID := firstNonEmpty(
		req.DraftID, req.DraftIDAlt, req.PreviewID, req.PreviewIDAlt,
		req.PreviewToken, req.Token,
	)

	var clientVersion *int64
	for _, v := range []*int64{req.BaseVersion, req.ExpectedVersion, req.Version} {
		if v != nil {
			clientVersion = v
			break
		}
	}

	input := rulepolicy.PublishInput{
		DraftID:       draftID,
		ClientVersion: clientVersion,
		Admin:         adminPolicySubject(d.user),
		Probes:        adminSelfLockProbes(d.user),
		FoldCase:      d.server.CaseInsensitiveFs,
	}

	if draftID == "" && len(req.Rules) > 0 {
		// Stateless inline publish: the client must assert the base version.
		base := int64(0)
		if clientVersion != nil {
			base = *clientVersion
		}
		candidate, err := rulepolicy.PrepareRules(req.Rules)
		if err != nil {
			writeRuleAPIError(w, http.StatusBadRequest, "invalid_rules", err.Error(), nil)
			return 0, nil
		}
		input.Inline = &rulepolicy.Draft{
			BaseVersion: base,
			Rules:       candidate,
		}
	}

	result, err := d.RulePolicy().Publish(input)
	if err != nil {
		switch {
		case errors.Is(err, rulepolicy.ErrDraftNotFound):
			writeRuleAPIError(w, http.StatusNotFound, "draft_not_found", err.Error(), nil)
			return 0, nil
		case errors.Is(err, rulepolicy.ErrDraftExpired):
			writeRuleAPIError(w, http.StatusGone, "preview_expired",
				"the rule preview has expired; generate a new preview before publishing", nil)
			return 0, nil
		case errors.Is(err, rulepolicy.ErrDraftRequired):
			writeRuleAPIError(w, http.StatusBadRequest, "draft_required", err.Error(), nil)
			return 0, nil
		default:
			var conflict *rulepolicy.VersionConflictError
			if errors.As(err, &conflict) {
				writeRuleAPIError(w, http.StatusConflict, "rules_version_conflict", err.Error(), map[string]any{
					"expectedVersion": conflict.Expected,
					"currentVersion":  conflict.Current,
					"previewBound":    conflict.PreviewBound,
				})
				return 0, nil
			}
			var selfLock *rulepolicy.SelfLockError
			if errors.As(err, &selfLock) {
				writeRuleAPIError(w, http.StatusUnprocessableEntity, "self_lock_risk", err.Error(), map[string]any{
					"selfLock": selfLock.Report,
				})
				return 0, nil
			}
			if errors.Is(err, rulepolicy.ErrInvalidRules) {
				writeRuleAPIError(w, http.StatusBadRequest, "invalid_rules", err.Error(), nil)
				return 0, nil
			}
			return http.StatusInternalServerError, err
		}
	}

	return renderJSON(w, r, rulesPublishResponse{
		DraftID:         result.DraftID,
		Version:         result.Version,
		PreviousVersion: result.PreviousVersion,
		PublishedAt:     result.PublishedAt,
		Rules:           result.Rules,
	})
})

// rulesDraftGetHandler returns a stored preview ticket together with its
// computed diff. It lets an administrator reopen a preview and lets clients
// distinguish an unknown from an expired draft.
var rulesDraftGetHandler = withAdmin(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	id := mux.Vars(r)["id"]
	draft, err := d.RulePolicy().Drafts().Get(id)
	if err != nil {
		if errors.Is(err, rulepolicy.ErrDraftExpired) {
			writeRuleAPIError(w, http.StatusGone, "preview_expired", err.Error(), nil)
			return 0, nil
		}
		writeRuleAPIError(w, http.StatusNotFound, "draft_not_found", err.Error(), nil)
		return 0, nil
	}
	return renderJSON(w, r, draft)
})

// previewSubjects resolves the users the diff is computed for. An explicit id
// list is loaded individually (so a missing id is a clear 400); omitted means
// every user, sorted by id for deterministic table order.
func (d *data) previewSubjects(ids []uint) ([]rulepolicy.Subject, error) {
	if len(ids) == 0 {
		all, err := d.store.Users.Gets(d.server.Root, d.server.FollowExternalSymlinks)
		if err != nil {
			return nil, err
		}
		sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
		subjects := make([]rulepolicy.Subject, 0, len(all))
		for _, u := range all {
			subjects = append(subjects, adminPolicySubject(u))
		}
		return subjects, nil
	}

	subjects := make([]rulepolicy.Subject, 0, len(ids))
	for _, id := range ids {
		u, err := d.store.Users.Get(d.server.Root, d.server.FollowExternalSymlinks, id)
		if err != nil {
			return nil, err
		}
		subjects = append(subjects, adminPolicySubject(u))
	}
	return subjects, nil
}

// adminPolicySubject converts a stored user into the policy engine subject.
func adminPolicySubject(u *users.User) rulepolicy.Subject {
	return rulepolicy.Subject{
		ID:           u.ID,
		Username:     u.Username,
		Admin:        u.Perm.Admin,
		Perm:         u.Perm,
		Rules:        u.Rules,
		HideDotfiles: u.HideDotfiles,
	}
}

// adminSelfLockProbes returns the paths whose loss would lock the publishing
// administrator out of their own file management: the scope root "/" and every
// top-level entry of the admin's filesystem. The root is always probed even if
// listing fails, since a rule denying "/" blocks every virtual path.
func adminSelfLockProbes(u *users.User) []string {
	probes := []string{"/"}
	if u == nil || u.Fs == nil {
		return probes
	}
	entries, err := afero.ReadDir(u.Fs, "/")
	if err != nil {
		return probes
	}
	for _, e := range entries {
		name := e.Name()
		if name == "" || name == "." || name == ".." {
			continue
		}
		probes = append(probes, "/"+strings.TrimPrefix(name, "/"))
	}
	return probes
}

func clampDraftTTL(seconds int) int {
	switch {
	case seconds <= 0:
		return int(rulepolicy.DefaultDraftTTL / time.Second)
	case seconds < int(rulepolicy.MinDraftTTL/time.Second):
		return int(rulepolicy.MinDraftTTL / time.Second)
	case seconds > int(rulepolicy.MaxDraftTTL/time.Second):
		return int(rulepolicy.MaxDraftTTL / time.Second)
	default:
		return seconds
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// ruleAPIError is the structured error body for the rules endpoints.
type ruleAPIError struct {
	Error   string `json:"error"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Extra   any    `json:"details,omitempty"`
}

func writeRuleAPIError(w http.ResponseWriter, status int, code, message string, extra any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(ruleAPIError{
		Error:   http.StatusText(status),
		Code:    code,
		Message: message,
		Extra:   extra,
	})
}
