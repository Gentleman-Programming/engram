package server

// RuntimeRequest lists HTTP field locations for a core binding. Required names
// refer to the HTTP spelling. Path variables are always required.
type RuntimeRequest struct {
	Query      []string `json:"query,omitempty"`
	Body       []string `json:"body,omitempty"`
	Required   []string `json:"required,omitempty"`
	AtLeastOne bool     `json:"at_least_one_body_field,omitempty"`
}

// The transport accepts HTTP names, e.g. q for the agent's query argument.
// Keep lifecycle helpers separate from model-facing operations.
func coreRequests() map[string]RuntimeRequest {
	scoped := func(fields ...string) []string { return append([]string{"project", "all_projects", "cwd"}, fields...) }
	return map[string]RuntimeRequest{
		"search":          {Query: scoped("q", "type", "scope", "org", "limit", "match_mode", "response_format"), Required: []string{"q"}},
		"observation-get": {Query: []string{"include_history", "history_cursor"}},
		"timeline":        {Query: scoped("observation_id", "before", "after"), Required: []string{"observation_id"}},
		"context":         {Query: scoped("scope", "max_bytes", "observations", "prompts", "sessions", "pinned", "compact", "older_history")},
		"observation-add": {
			Body:     []string{"session_id", "title", "content", "type", "project", "scope", "topic_key", "org", "operation_id", "tool_name", "project_provenance", "current_prompt", "capture_prompt"},
			Required: []string{"session_id", "title", "content"},
		},
		"observation-save-result": {Query: []string{"operation_id"}, Required: []string{"operation_id"}},
		"observation-update": {
			Query: []string{"expected_project"}, Required: []string{"expected_project"},
			Body: []string{"title", "content", "find", "replace", "type", "scope", "topic_key", "project"}, AtLeastOne: true,
		},
	}
}
