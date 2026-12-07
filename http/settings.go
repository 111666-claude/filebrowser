package fbhttp

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/filebrowser/filebrowser/v2/rulepolicy"
	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/settings"
)

type settingsData struct {
	Signup                bool                  `json:"signup"`
	HideLoginButton       bool                  `json:"hideLoginButton"`
	CreateUserDir         bool                  `json:"createUserDir"`
	MinimumPasswordLength uint                  `json:"minimumPasswordLength"`
	UserHomeBasePath      string                `json:"userHomeBasePath"`
	Defaults              settings.UserDefaults `json:"defaults"`
	AuthMethod            settings.AuthMethod   `json:"authMethod"`
	Rules                 []rules.Rule          `json:"rules"`
	// RulesVersion/RulesPublishedAt are read-only revision metadata produced by
	// the versioned rules publish flow. They are echoed by clients that PUT the
	// full settings document back, but the PUT handler never trusts the echoed
	// value: a rules change through the legacy endpoint bumps the revision
	// server-side so optimistic previews cannot go stale silently.
	RulesVersion     int64               `json:"rulesVersion"`
	RulesPublishedAt int64               `json:"rulesPublishedAt"`
	Branding         settings.Branding   `json:"branding"`
	Tus              settings.Tus        `json:"tus"`
	Shell            []string            `json:"shell"`
	Commands         map[string][]string `json:"commands"`
}

var settingsGetHandler = withAdmin(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	data := &settingsData{
		Signup:                d.settings.Signup,
		HideLoginButton:       d.settings.HideLoginButton,
		CreateUserDir:         d.settings.CreateUserDir,
		MinimumPasswordLength: d.settings.MinimumPasswordLength,
		UserHomeBasePath:      d.settings.UserHomeBasePath,
		Defaults:              d.settings.Defaults,
		AuthMethod:            d.settings.AuthMethod,
		Rules:                 d.settings.Rules,
		RulesVersion:          d.settings.RulesVersion,
		RulesPublishedAt:      d.settings.RulesPublishedAt,
		Branding:              d.settings.Branding,
		Tus:                   d.settings.Tus,
		Shell:                 d.settings.Shell,
		Commands:              d.settings.Commands,
	}

	return renderJSON(w, r, data)
})

var settingsPutHandler = withAdmin(func(_ http.ResponseWriter, r *http.Request, d *data) (int, error) {
	req := &settingsData{}
	err := json.NewDecoder(r.Body).Decode(req)
	if err != nil {
		return http.StatusBadRequest, err
	}

	// Capture the live rules before overwriting so a legacy full-settings save
	// that changes the global rule set also advances the rules revision. The
	// draft/publish endpoint is the validated path; this keeps the version
	// token honest for clients that still save rules through /api/settings.
	rulesChanged := !rulesEqual(d.settings.Rules, req.Rules)
	previousRulesVersion := d.settings.RulesVersion

	d.settings.Signup = req.Signup
	d.settings.CreateUserDir = req.CreateUserDir
	d.settings.MinimumPasswordLength = req.MinimumPasswordLength
	d.settings.UserHomeBasePath = req.UserHomeBasePath
	d.settings.Defaults = req.Defaults
	d.settings.Rules = req.Rules
	d.settings.Branding = req.Branding
	d.settings.Tus = req.Tus
	d.settings.Shell = req.Shell
	d.settings.Commands = req.Commands
	d.settings.HideLoginButton = req.HideLoginButton

	if rulesChanged {
		d.settings.RulesVersion = rulepolicy.NextVersion(previousRulesVersion)
		d.settings.RulesPublishedAt = time.Now().Unix()
	}

	err = d.store.Settings.Save(d.settings)
	return errToStatus(err), err
})

// rulesEqual reports whether two rule lists are semantically identical. It
// compares the JSON representation so regex wrapper state (including the
// lazily compiled unexported pointer) cannot cause false differences.
func rulesEqual(a, b []rules.Rule) bool {
	aj, errA := json.Marshal(a)
	bj, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return string(aj) == string(bj)
}
