// Package delegate implements member-level write delegation: a user who can
// manage a directory grants another member the right to create and modify
// files inside that directory's subtree — and nowhere else.
package delegate

// Delegation grants UserID write access (create/modify) inside the subtree
// rooted at Path, delegated by OwnerID. The path is expressed in the shared
// scope namespace, exactly as the delegator sees it.
//
// A Delegation is only a statement of intent: every write re-validates it
// against the current state (the directory must still exist, the owner must
// still manage it, and the target must still resolve inside the subtree), so
// moves, rule changes and revocations take effect immediately.
type Delegation struct {
	ID      uint   `json:"id" storm:"id,increment"`
	OwnerID uint   `json:"ownerID" storm:"index"`
	UserID  uint   `json:"userID" storm:"index"`
	Path    string `json:"path"`
}
