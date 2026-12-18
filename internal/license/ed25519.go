package license

import "time"

// Payload is the signed content of a license. It is stateless: everything
// needed to validate a license offline is in the payload itself.
type Payload struct {
	Org       string    `json:"org"`
	Tier      string    `json:"tier"`       // "starter", "team", "org"
	Repos     []string  `json:"repos"`      // empty = all repos under org; populated = explicit "owner/repo" allowlist
	ExpiresAt time.Time `json:"expires_at"` // RFC3339 UTC
}
