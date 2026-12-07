// Package rulepolicy contains the pure decision and diff logic behind the
// versioned global path-rules flow:
//
//   - Decision evaluates the ordered global and per-user rule lists with the
//     same last-match-wins semantics the HTTP enforcement layer uses;
//   - BuildReport turns a candidate rule set plus a list of representative
//     paths and the existing users into the old-vs-new capability diff table;
//   - CheckSelfLock makes sure a candidate release cannot seal the publishing
//     administrator's own reachable paths.
//
// The package has no HTTP or storage dependencies, so the matrix can be unit
// tested and reused by the HTTP handlers without a running server.
package rulepolicy

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/users"
)

// Capabilities is the effective access a subject has to one virtual path.
//
// Every flag combines the rule verdict with the subject's permission bits, so
// a row predicts what the HTTP handlers actually authorize:
//
//   - Read     corresponds to GET /api/resources/<path> (metadata/listing);
//   - Modify   corresponds to write operations (POST/PUT/PATCH/DELETE), each
//     of which additionally requires its own permission bit;
//   - Download corresponds to GET /api/raw/<path>.
type Capabilities struct {
	Read     bool `json:"read"`
	Modify   bool `json:"modify"`
	Download bool `json:"download"`
}

// Subject is the per-user view a diff row is computed for.
type Subject struct {
	ID           uint              `json:"id"`
	Username     string            `json:"username"`
	Admin        bool              `json:"admin"`
	Perm         users.Permissions `json:"perm"`
	Rules        []rules.Rule      `json:"rules"`
	HideDotfiles bool              `json:"hideDotfiles"`
}

// MatchInfo identifies the rule that made the final decision for a path.
// Because rules are evaluated in order and the last match wins, this is the
// rule an administrator should inspect when a row surprises them.
type MatchInfo struct {
	// Index is the 0-based position of the rule inside its own list.
	Index int `json:"index"`
	// Scope is "global" for settings.Rules and "user" for the subject's rules.
	Scope string     `json:"scope"`
	Rule  rules.Rule `json:"rule"`
}

// Row is one cell of the diff table: one subject × one representative path.
type Row struct {
	UserID   uint   `json:"userId"`
	Username string `json:"username"`
	Path     string `json:"path"`

	// Old and New are the effective capabilities under the live and candidate
	// global rule sets respectively (the subject's own rules and permissions
	// are held constant).
	Old Capabilities `json:"old"`
	New Capabilities `json:"new"`

	// Changes lists the capability names ("read", "modify", "download") whose
	// effective boolean flipped between Old and New.
	Changes []string `json:"changes"`

	// RuleChanged reports whether the raw rule verdict (before permission
	// gating) flipped. It can be true while Changes is empty when the subject
	// lacks the permission bit for the affected capability.
	RuleChanged bool `json:"ruleChanged"`

	// OldAllowed/NewAllowed are the raw combined rule verdicts.
	OldAllowed bool `json:"oldAllowed"`
	NewAllowed bool `json:"newAllowed"`

	OldMatch *MatchInfo `json:"oldMatch,omitempty"`
	NewMatch *MatchInfo `json:"newMatch,omitempty"`
}

// CapabilityDelta counts transitions of one capability across all rows.
type CapabilityDelta struct {
	// Lost is the number of rows where the capability went true -> false.
	Lost int `json:"lost"`
	// Gained is the number of rows where it went false -> true.
	Gained int `json:"gained"`
}

// Summary aggregates the diff table.
type Summary struct {
	TotalRows             int                        `json:"totalRows"`
	RuleChangedRows       int                        `json:"ruleChangedRows"`
	CapabilityChangedRows int                        `json:"capabilityChangedRows"`
	UsersEvaluated        int                        `json:"usersEvaluated"`
	AffectedUserIDs       []uint                     `json:"affectedUserIds"`
	Deltas                map[string]CapabilityDelta `json:"deltas"`
}

// SelfLockProbe is one administrator path checked against both rule sets.
type SelfLockProbe struct {
	Path       string `json:"path"`
	Kind       string `json:"kind"` // "root" for "/" or "scope-entry" for a top-level entry
	OldAllowed bool   `json:"oldAllowed"`
	NewAllowed bool   `json:"newAllowed"`
}

// SelfLockReport is the result of the administrator reachability re-check.
type SelfLockReport struct {
	AdminUserID  uint            `json:"adminUserId"`
	Blocking     bool            `json:"blocking"`
	BlockedPaths []string        `json:"blockedPaths"`
	Probes       []SelfLockProbe `json:"probes"`
}

// Report is the full preview result: the diff table plus its summary and the
// self-lock analysis. It is stored inside a draft and returned to the caller.
type Report struct {
	Rows     []Row          `json:"rows"`
	Summary  Summary        `json:"summary"`
	SelfLock SelfLockReport `json:"selfLock"`
}

// CleanVirtualPath canonicalizes a representative virtual path supplied by an
// administrator into the absolute, "/" separated, lexically cleaned form the
// rule matcher expects. It never touches the host filesystem: preview paths are
// virtual names in a user's scope namespace.
func CleanVirtualPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

// RulePattern returns the regex source of a regex rule. Rules decoded from the
// API carry the pattern in Regexp.Raw; older or hand-built callers may leave
// Regexp nil and put the expression in Path.
func RulePattern(r rules.Rule) string {
	if r.Regexp != nil && r.Regexp.Raw != "" {
		return r.Regexp.Raw
	}
	return r.Path
}

// ValidateRules compiles every regex rule so a broken pattern is rejected at
// preview/publish time instead of panicking inside the matcher on the first
// request that reaches it.
func ValidateRules(rs []rules.Rule) error {
	for i := range rs {
		if rs[i].Regex {
			if _, err := regexp.Compile(RulePattern(rs[i])); err != nil {
				return fmt.Errorf("%w: rule %d has an invalid regular expression %q: %v", ErrInvalidRules, i+1, RulePattern(rs[i]), err)
			}
		}
	}
	return nil
}

// PrepareRules validates rs and returns a normalized copy: regex rules always
// carry a compiled-source wrapper and plain paths are canonicalized. The input
// slice is never modified.
func PrepareRules(rs []rules.Rule) ([]rules.Rule, error) {
	if err := ValidateRules(rs); err != nil {
		return nil, err
	}

	out := make([]rules.Rule, len(rs))
	for i, r := range rs {
		if r.Regex {
			pattern := RulePattern(r)
			r.Regexp = &rules.Regexp{Raw: pattern}
			r.Path = ""
		} else {
			r.Path = CleanVirtualPath(r.Path)
		}
		out[i] = r
	}
	return out, nil
}

// HasWritePermission reports whether the permission set grants any mutating
// operation. The exact bit required depends on the HTTP operation; the rule
// decision is shared by all of them.
func HasWritePermission(p users.Permissions) bool {
	return p.Create || p.Modify || p.Rename || p.Delete
}

// compiledRule is a rule with its regex precompiled for the duration of one
// report build.
type compiledRule struct {
	rule rules.Rule
	re   *regexp.Regexp // nil for plain path rules
}

func compileRules(rs []rules.Rule) ([]compiledRule, error) {
	cr := make([]compiledRule, 0, len(rs))
	for _, r := range rs {
		c := compiledRule{rule: r}
		if r.Regex {
			re, err := regexp.Compile(RulePattern(r))
			if err != nil {
				return nil, fmt.Errorf("%w: rule %d has an invalid regular expression %q: %v", ErrInvalidRules, len(cr)+1, RulePattern(r), err)
			}
			c.re = re
		}
		cr = append(cr, c)
	}
	return cr, nil
}

// match reports whether cr matches p. Plain rules delegate to rules.Rule.Matches
// so prefix/case-folding semantics stay in one place.
func (cr compiledRule) match(p string, fold bool) bool {
	if cr.re != nil {
		return cr.re.MatchString(p)
	}
	return cr.rule.Matches(p, fold)
}

// Decision evaluates global followed by the subject's own rules. Order and
// last-match-wins semantics match http.(*data).CheckRules exactly: the global
// list is applied first, then the user list, and the last matching rule sets
// the verdict; with no match the path is allowed.
func Decision(global, userRules []rules.Rule, p string, fold bool) (allowed bool, match *MatchInfo) {
	allowed = true
	for i := range global {
		if global[i].Matches(p, fold) {
			allowed = global[i].Allow
			m := MatchInfo{Index: i, Scope: "global", Rule: global[i]}
			match = &m
		}
	}
	for i := range userRules {
		if userRules[i].Matches(p, fold) {
			allowed = userRules[i].Allow
			m := MatchInfo{Index: i, Scope: "user", Rule: userRules[i]}
			match = &m
		}
	}
	return allowed, match
}

// Allowed is the boolean-only form of Decision used by the live HTTP checker.
func Allowed(global, userRules []rules.Rule, p string, fold bool) bool {
	ok, _ := Decision(global, userRules, p, fold)
	return ok
}

// capabilitiesFor computes the effective read/modify/download triple. It mirrors
// http.(*data).Check (rule verdict plus the HideDotfiles display preference)
// and then gates each capability by the corresponding permission bits.
func capabilitiesFor(oldGlobal, newGlobal []compiledRule, s Subject, p string, fold bool) (oldCaps, newCaps Capabilities, oldAllowed, newAllowed bool, oldMatch, newMatch *MatchInfo) {
	oldAllowed, oldMatch = decisionCompiled(oldGlobal, s.Rules, p, fold)
	newAllowed, newMatch = decisionCompiled(newGlobal, s.Rules, p, fold)

	hidden := s.HideDotfiles && rules.MatchHidden(p)
	oldRead := oldAllowed && !hidden
	newRead := newAllowed && !hidden

	oldCaps = Capabilities{
		Read:     oldRead,
		Download: oldRead && s.Perm.Download,
		Modify:   oldRead && HasWritePermission(s.Perm),
	}
	newCaps = Capabilities{
		Read:     newRead,
		Download: newRead && s.Perm.Download,
		Modify:   newRead && HasWritePermission(s.Perm),
	}
	return
}

// decisionCompiled is Decision against precompiled global rules plus the
// subject's raw user rules (user rules are small and already compiled/cached
// by rules.Regexp after first use).
func decisionCompiled(global []compiledRule, userRules []rules.Rule, p string, fold bool) (bool, *MatchInfo) {
	allowed := true
	var match *MatchInfo
	for i, cr := range global {
		if cr.match(p, fold) {
			allowed = cr.rule.Allow
			m := MatchInfo{Index: i, Scope: "global", Rule: cr.rule}
			match = &m
		}
	}
	for i := range userRules {
		if userRules[i].Matches(p, fold) {
			allowed = userRules[i].Allow
			m := MatchInfo{Index: i, Scope: "user", Rule: userRules[i]}
			match = &m
		}
	}
	return allowed, match
}

// BuildReport computes the diff table for every subject × representative path.
//
// oldGlobal is the currently published global rule set; newGlobal is the
// candidate draft. The subjects' own rules and permissions are identical on
// both sides, so every difference in the table is attributable to the global
// rule change. probes are the administrator's own reachable paths used for
// the self-lock analysis (root plus top-level scope entries).
func BuildReport(oldGlobal, newGlobal []rules.Rule, subjects []Subject, paths []string, fold bool, admin Subject, probes []string) (*Report, error) {
	oldCompiled, err := compileRules(oldGlobal)
	if err != nil {
		return nil, err
	}
	newCompiled, err := compileRules(newGlobal)
	if err != nil {
		return nil, err
	}

	cleanPaths := DedupePaths(paths)

	report := &Report{
		Rows:    make([]Row, 0, len(subjects)*len(cleanPaths)),
		Summary: Summary{Deltas: map[string]CapabilityDelta{}},
	}

	affected := map[uint]bool{}
	for _, s := range subjects {
		for _, p := range cleanPaths {
			oldCaps, newCaps, oldAllowed, newAllowed, oldMatch, newMatch :=
				capabilitiesFor(oldCompiled, newCompiled, s, p, fold)

			row := Row{
				UserID:     s.ID,
				Username:   s.Username,
				Path:       p,
				Old:        oldCaps,
				New:        newCaps,
				OldAllowed: oldAllowed,
				NewAllowed: newAllowed,
				OldMatch:   oldMatch,
				NewMatch:   newMatch,
			}
			row.Changes = diffCapabilities(oldCaps, newCaps)
			row.RuleChanged = oldAllowed != newAllowed

			for _, name := range []string{"read", "modify", "download"} {
				oldV, newV := capByName(oldCaps, name), capByName(newCaps, name)
				if oldV == newV {
					continue
				}
				d := report.Summary.Deltas[name]
				if oldV && !newV {
					d.Lost++
					affected[s.ID] = true
				} else {
					d.Gained++
				}
				report.Summary.Deltas[name] = d
			}

			if row.RuleChanged {
				report.Summary.RuleChangedRows++
			}
			if len(row.Changes) > 0 {
				report.Summary.CapabilityChangedRows++
			}
			report.Rows = append(report.Rows, row)
		}
	}

	report.Summary.TotalRows = len(report.Rows)
	report.Summary.UsersEvaluated = len(subjects)
	for _, s := range subjects {
		if affected[s.ID] {
			report.Summary.AffectedUserIDs = append(report.Summary.AffectedUserIDs, s.ID)
		}
	}

	report.SelfLock = CheckSelfLock(oldGlobal, newGlobal, admin, probes, fold)
	return report, nil
}

// CheckSelfLock re-evaluates the publishing administrator's reachable probes
// under the live and candidate global rules combined with the admin's own
// user rules. A probe is blocking only when the release itself revokes access
// that the administrator currently has: a regression caused by the new global
// rules (or by their interaction with the admin's personal rules).
func CheckSelfLock(oldGlobal, newGlobal []rules.Rule, admin Subject, probes []string, fold bool) SelfLockReport {
	rep := SelfLockReport{AdminUserID: admin.ID, Probes: []SelfLockProbe{}, BlockedPaths: []string{}}
	seen := map[string]bool{}
	for _, raw := range probes {
		p := CleanVirtualPath(raw)
		if seen[p] {
			continue
		}
		seen[p] = true

		oldAllowed, _ := Decision(oldGlobal, admin.Rules, p, fold)
		newAllowed, _ := Decision(newGlobal, admin.Rules, p, fold)

		kind := "scope-entry"
		if p == "/" {
			kind = "root"
		}
		rep.Probes = append(rep.Probes, SelfLockProbe{
			Path: p, Kind: kind, OldAllowed: oldAllowed, NewAllowed: newAllowed,
		})

		if oldAllowed && !newAllowed {
			rep.Blocking = true
			rep.BlockedPaths = append(rep.BlockedPaths, p)
		}
	}
	return rep
}

func diffCapabilities(old, new Capabilities) []string {
	changes := []string{}
	if old.Read != new.Read {
		changes = append(changes, "read")
	}
	if old.Modify != new.Modify {
		changes = append(changes, "modify")
	}
	if old.Download != new.Download {
		changes = append(changes, "download")
	}
	return changes
}

func capByName(c Capabilities, name string) bool {
	switch name {
	case "read":
		return c.Read
	case "modify":
		return c.Modify
	case "download":
		return c.Download
	default:
		return false
	}
}

// DedupePaths canonicalizes representative paths, drops duplicates and
// preserves order.
func DedupePaths(paths []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		c := CleanVirtualPath(p)
		if seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}
