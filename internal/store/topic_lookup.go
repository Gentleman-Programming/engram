package store

import "strings"

// ObservationsByTopicKey returns the live observations of project that carry
// topicKey, newest first. A topic key is unique per project and scope, so the
// result holds at most one row per scope.
func (s *Store) ObservationsByTopicKey(project, topicKey string) ([]Observation, error) {
	project, _ = NormalizeProject(project)
	return s.queryObservations(`
		SELECT `+observationSelectColumns+`
		FROM observations o
		WHERE o.deleted_at IS NULL AND LOWER(o.project) = ? AND o.topic_key = ?
		ORDER BY datetime(o.updated_at) DESC, o.id DESC`,
		project, strings.TrimSpace(topicKey))
}
