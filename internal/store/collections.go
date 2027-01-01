package store

// The collection each kind of record lives in; the singletons live in
// settingsCollection.
const (
	githubMinutesCollection   = "github_minutes"
	noticesCollection         = "notices"
	pullRepairsCollection     = "pull_repairs"
	rejectedTicketsCollection = "rejected_tickets"
	rulesetMarksCollection    = "ruleset_marks"
	sessionBindingsCollection = "session_bindings"
	unfoundPRsCollection      = "unfound_prs"
	webhookSessionsCollection = "webhook_sessions"
)
