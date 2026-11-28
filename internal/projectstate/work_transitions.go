package projectstate

// This table is the final transition boundary after action-specific rights,
// lease, version and gate checks. No caller can set a destination status.
var workTransitions = map[string]map[string][]string{
	"create":                 {"": {"open"}},
	"claim":                  {"open": {"claimed"}, "changes_requested": {"claimed"}},
	"renew":                  {"claimed": {"claimed"}},
	"release":                {"claimed": {"open", "changes_requested"}},
	"expire":                 {"claimed": {"open", "changes_requested"}},
	"submit":                 {"claimed": {"in_review"}},
	"gate":                   {"in_review": {"in_review", "approved", "changes_requested"}, "approved": {"approved", "changes_requested"}},
	"block":                  {"open": {"blocked"}, "claimed": {"blocked"}, "in_review": {"blocked"}, "changes_requested": {"blocked"}, "approved": {"blocked"}},
	"unblock":                {"blocked": {"open", "changes_requested", "in_review", "approved"}},
	"send-back":              {"approved": {"changes_requested"}},
	"merge/begin":            {"approved": {"merging"}},
	"merge":                  {"merging": {"merged"}},
	"merge/abort":            {"merging": {"approved"}},
	"abort-dispatch/apply":   {"merging": {"approved"}},
	"merge-yes/apply":        {"approved": {"approved"}},
	"done":                   {"approved": {"done"}},
	"edit":                   {"open": {"open"}, "claimed": {"claimed"}, "blocked": {"blocked"}, "changes_requested": {"changes_requested"}, "in_review": {"in_review", "approved"}, "approved": {"in_review", "approved"}},
	"lower-gates/apply":      {"open": {"open"}, "claimed": {"claimed"}, "blocked": {"blocked"}, "changes_requested": {"changes_requested"}, "in_review": {"in_review", "approved"}, "approved": {"in_review", "approved"}},
	"merge-yes/request":      {"approved": {"approved"}},
	"abort-dispatch/request": {"merging": {"merging"}},
	"lower-gates/request":    {"open": {"open"}, "claimed": {"claimed"}, "blocked": {"blocked"}, "changes_requested": {"changes_requested"}, "in_review": {"in_review"}, "approved": {"approved"}},
}

func workTransitionAllowed(action, from, to string) bool {
	return contains(workTransitions[action][from], to)
}

func isWorkApprovalRequest(action string) bool {
	return action == "merge-yes/request" || action == "lower-gates/request" || action == "abort-dispatch/request"
}
