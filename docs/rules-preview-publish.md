# Versioned global path-rules preview and publish

Global path rules are the ordered `rules` list in the server settings
(`Settings.Rules`, exposed through `GET/PUT /api/settings`). They are evaluated
before each user's own rules; rules are applied in order and the **last
matching rule wins**, with a default of allow. The same decision drives every
enforcement surface: resource reads and listings, raw downloads, writes and
recursive operations (`checkDescendants`), and public shares (with the share
root rebased back into the owner's scope).

Changing that list used to be a single `PUT /api/settings` that took effect
immediately, so an administrator could not see which users would lose which
directories and could accidentally deny their own management root. The
draft-preview/versioned-publish flow adds a safe two-step path on top.

## Flow

1. **Preview (dry run).** `POST /api/settings/rules/preview` with the candidate
   rule set, representative virtual paths and an optional `userIds` list
   (empty = every user). The server computes, for every user × path row, the
   effective `read` / `modify` / `download` capabilities under the current
   (old) and candidate (new) global rules, honoring each user's permission
   bits and personal rules. It returns the diff table, aggregate transition
   counts, a self-lock analysis for the calling administrator, and a
   `draftId` ticket bound to the current `rulesVersion` with a TTL
   (default 10 minutes, clamped to 1s–1h via `ttlSeconds`).

   A preview only writes an in-memory draft ticket. It never saves settings
   and never changes an access decision: live requests keep using the
   published rules.

2. **Publish (commit).** `POST /api/settings/rules/publish` with
   `{"draftId": "..."}`. The server, under a per-storage serialization lock,
   re-reads the committed settings and re-validates:

   - the draft has not expired (`410 preview_expired`) and exists
     (`404 draft_not_found`);
   - the draft's base version (and any client `baseVersion`/`expectedVersion`/
     `version` hint) equals the committed `rulesVersion` — otherwise
     `409 rules_version_conflict` with `{expectedVersion, currentVersion}`;
   - every regex compiles (`400 invalid_rules`);
   - the candidate does not revoke the publishing administrator's own
     reachable probes — the scope root `/` and the top-level entries of the
     admin's filesystem — when combined with the admin's personal rules
     (`422 self_lock_risk` with the blocked paths).

   Only after all checks pass does the single settings document get saved,
   with `Rules` replaced and `rulesVersion` advanced by one
   (`rulesPublishedAt` set). The save is one Bolt/Storm transaction, so a
   rejected or failed publish has no partial effect: rules and version stay
   at the previous revision. The consumed draft is deleted.

3. **Read current revision.** `GET /api/settings/rules` returns
   `{version, publishedAt, rules}`. `GET /api/settings/rules/drafts/{id}`
   returns a stored preview ticket and its report.

All four endpoints are admin-only (authentication via `X-Auth` token or
`auth` cookie; non-admins get `403`, unauthenticated callers `401`).

The legacy `PUT /api/settings` still accepts the full settings document
(including `rules`, as the existing admin UI does); when the rules actually
change it advances `rulesVersion` server-side, so an outstanding preview bound
to the old revision is rejected by the publish version check.

## Capability semantics in the diff table

For a row `{userId, username, path}`:

- `old`/`new` are `{read, modify, download}` **effective** booleans:
  - `read` — the combined rule verdict (plus the user's `hideDotfiles`
    preference), corresponding to `GET /api/resources/<path>`;
  - `download` — `read` and `Perm.Download`, corresponding to
    `GET /api/raw/<path>`;
  - `modify` — `read` and at least one of `Perm.Create/Modify/Rename/Delete`,
    corresponding to the write/delete/patch handlers.
- `oldAllowed`/`newAllowed` are the raw rule verdicts; `oldMatch`/`newMatch`
  identify the last matching rule (global or user scope) that produced them.
- `changes` lists the capability names whose effective value flipped;
  `summary.deltas` counts `lost`/`gained` transitions per capability and
  `summary.affectedUserIds` lists users losing at least one capability.

Representative paths are virtual `/`-separated paths in each user's scope
namespace — the same namespace the rule matcher uses. A global rule such as
`/projects/secret` applies to every user whose scope contains that relative
tree; the matrix evaluates each selected user against the same path strings
with their own permission set and personal rules.

## Verification

`http/rules_preview_test.go` drives the real HTTP handlers (and the full
`NewHandler` router over `httptest.Server`) with three accounts — an
administrator with a separate scope and two users (`alice` full rights, `bob`
download-only) — and a nested rule set (`/projects` allow →
`/projects/secret` deny → exact-file allow for `marker.txt`, plus a new
`/archive` deny). It:

- asserts every diff cell against actual `GET /api/resources`,
  `GET /api/raw` and `PUT` statuses for both users before and after publish;
- proves a preview leaves live access and the stored version untouched;
- proves expired drafts (`410`), self-lock rules (`422`, root and scope
  entry), stale versions after a legacy settings change (`409`) and eight
  concurrent publishes of one base version (exactly one `200`, seven `409`)
  are rejected without partial commits;
- verifies post-publish recursive copy/list/delete and existing public
  shares (including a nested deny below a shared directory) all enforce the
  new rules.

The pure engine and the versioned publisher have additional unit tests in
`rulepolicy/engine_test.go`, including the race detector (`go test -race`).
