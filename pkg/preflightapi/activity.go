package preflightapi

import "time"

// ActivityRequest is one standalone run, run group, or verification session.
// Runs contains a bounded sample for display. Status counts and session verdicts
// are computed from the full request, independently of that sample.
type ActivityRequest struct {
	ID                        string                      `json:"id"`
	Kind                      string                      `json:"kind"`
	UpdatedAt                 time.Time                   `json:"updated_at"`
	Runs                      []RunSummary                `json:"runs"`
	RunHistoryComplete        bool                        `json:"run_history_complete"`
	Session                   *VerificationSessionSummary `json:"session,omitempty"`
	GroupStatus               string                      `json:"group_status,omitempty"`
	LatestAttemptStatusCounts map[string]int              `json:"latest_attempt_status_counts,omitempty"`
}

type ActivityPage struct {
	Requests       []ActivityRequest `json:"requests"`
	ReadGeneration string            `json:"read_generation"`
	NextPageCursor string            `json:"next_page_cursor,omitempty"`
}
