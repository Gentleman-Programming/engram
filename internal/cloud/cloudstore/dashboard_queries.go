package cloudstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud/chunkcodec"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
	engramsync "github.com/Gentleman-Programming/engram/v3/internal/sync"
)

var ErrDashboardProjectInvalid = errors.New("cloudstore: dashboard project is invalid")
var ErrDashboardProjectForbidden = errors.New("cloudstore: dashboard project is outside allowed scope")
var ErrDashboardProjectNotFound = errors.New("cloudstore: dashboard project not found")

// ErrDashboardContributorNotFound is returned when GetContributorDetail cannot find the named contributor.
// R4-7: Use a dedicated error so classifyStoreError can return "Contributor not found" instead of "Project not found".
var ErrDashboardContributorNotFound = errors.New("cloudstore: dashboard contributor not found")

// R5-4: Dedicated not-found errors for session, observation, and prompt detail lookups.
// Using project-not-found for these was misleading — users would see "Project not found"
// when actually only the session/observation/prompt was missing within a valid project.
var ErrDashboardSessionNotFound = errors.New("cloudstore: dashboard session not found")
var ErrDashboardObservationNotFound = errors.New("cloudstore: dashboard observation not found")
var ErrDashboardPromptNotFound = errors.New("cloudstore: dashboard prompt not found")

type DashboardProjectRow struct {
	Project      string
	Chunks       int
	Sessions     int
	Observations int
	Prompts      int
}

type DashboardContributorRow struct {
	CreatedBy   string
	Chunks      int
	Projects    int
	LastChunkAt string
}

type DashboardSessionRow struct {
	Project   string
	SessionID string
	StartedAt string
	EndedAt   string // NEW — populated from session close chunk if available
	Summary   string // NEW — from session chunk summary field
	Directory string // NEW — from session chunk directory field
}

type DashboardObservationRow struct {
	Project   string
	SessionID string
	SyncID    string // unique map key — used for detail page URL segment
	ChunkID   string // chunk the observation was first written in (preserved across mutations)
	Type      string
	Title     string
	Content   string // NEW — materialized from chunk payload
	TopicKey  string // NEW — from observation payload
	ToolName  string // NEW — from observation payload
	CreatedAt string
}

type DashboardPromptRow struct {
	Project   string
	SessionID string
	SyncID    string // unique map key — used for detail page URL segment
	ChunkID   string // chunk the prompt was first written in (preserved across mutations)
	Content   string
	CreatedAt string
}

// DashboardSystemHealth holds aggregate metrics for the admin health page.
// Satisfies REQ-105 / AD-3.
type DashboardSystemHealth struct {
	DBConnected  bool
	Projects     int
	Contributors int
	Sessions     int
	Observations int
	Prompts      int
	Chunks       int
}

type DashboardAdminOverview struct {
	Projects     int
	Contributors int
	Chunks       int
}

type DashboardProjectDetail struct {
	Project      string
	Stats        DashboardProjectRow
	Contributors []DashboardContributorRow
	Sessions     []DashboardSessionRow
	Observations []DashboardObservationRow
	Prompts      []DashboardPromptRow
}

type dashboardReadModel struct {
	projectPartitionSafe bool
	projects             []DashboardProjectRow
	contributors         []DashboardContributorRow
	projectDetails       map[string]DashboardProjectDetail
	admin                DashboardAdminOverview
}

type dashboardEntityKey struct {
	project   string
	entityKey string
}

func newDashboardEntityKey(project, entityKey string) dashboardEntityKey {
	return dashboardEntityKey{
		project:   strings.TrimSpace(project),
		entityKey: strings.TrimSpace(entityKey),
	}
}

// Session map keys must not share generated-key whitespace normalization.
func newDashboardSessionKey(project, sessionID string) dashboardEntityKey {
	return dashboardEntityKey{project: strings.TrimSpace(project), entityKey: sessionID}
}

// dashboardReadModelFold accumulates the read model one row at a time so callers
// can stream rows without keeping every decoded chunk alive. Callers must apply
// all chunks in canonical chunk order, then all mutations in seq order, then
// call finish exactly once.
type dashboardReadModelFold struct {
	projectPartitionSafe bool
	projectChunkCounts   map[string]int
	contributors         map[string]*DashboardContributorRow
	contributorProjects  map[string]map[string]struct{}
	projectContributors  map[string]map[string]*DashboardContributorRow

	sessions     map[dashboardEntityKey]DashboardSessionRow
	observations map[dashboardEntityKey]DashboardObservationRow
	prompts      map[dashboardEntityKey]DashboardPromptRow

	// mutationKeys holds entity -> project -> entity key for every applied
	// cloud_mutations row; it drives pruneDashboardEntitiesWithoutCloudMutation.
	mutationKeys map[string]map[string]map[string]struct{}
}

func newDashboardReadModelFold() *dashboardReadModelFold {
	return &dashboardReadModelFold{
		projectPartitionSafe: true,
		projectChunkCounts:   make(map[string]int),
		contributors:         make(map[string]*DashboardContributorRow),
		contributorProjects:  make(map[string]map[string]struct{}),
		projectContributors:  make(map[string]map[string]*DashboardContributorRow),
		sessions:             make(map[dashboardEntityKey]DashboardSessionRow),
		observations:         make(map[dashboardEntityKey]DashboardObservationRow),
		prompts:              make(map[dashboardEntityKey]DashboardPromptRow),
		mutationKeys:         make(map[string]map[string]map[string]struct{}),
	}
}

func (f *dashboardReadModelFold) applyChunk(chunk dashboardChunkRow) error {
	f.projectPartitionSafe = f.projectPartitionSafe && dashboardChunkIsProjectLocal(chunk)
	sessions, observations, prompts := f.sessions, f.observations, f.prompts
	contributors, contributorProjects, projectContributors := f.contributors, f.contributorProjects, f.projectContributors

	project := strings.TrimSpace(chunk.project)
	if project == "" {
		return nil
	}
	f.projectChunkCounts[project]++

	for _, session := range chunk.parsed.Sessions {
		endedAt := ""
		if session.EndedAt != nil {
			endedAt = *session.EndedAt
		}
		summary := ""
		if session.Summary != nil {
			summary = *session.Summary
		}
		// R4-1: Preserve fields from prior sessions-array passes (e.g. open chunk
		// sets started_at+project; close chunk sets ended_at+summary but omits them).
		// Inherit any non-empty field from the existing row before calling upsert.
		sessionID := session.ID
		sessionProject := resolveProjectValue(session.Project, project)
		if existing, ok := sessions[newDashboardSessionKey(sessionProject, sessionID)]; ok {
			if session.StartedAt == "" {
				session.StartedAt = existing.StartedAt
			}
			if endedAt == "" {
				endedAt = existing.EndedAt
			}
			if summary == "" {
				summary = existing.Summary
			}
			if session.Directory == "" {
				session.Directory = existing.Directory
			}
			if strings.TrimSpace(session.Project) == "" && existing.Project != "" {
				// Resolve project below will use existing.Project as primary if session.Project is empty.
				session.Project = existing.Project
			}
		}
		upsertDashboardSession(sessions, session.ID, sessionProject, session.StartedAt, endedAt, summary, session.Directory)
	}
	for _, obs := range chunk.parsed.Observations {
		obsProject := project
		if obs.Project != nil {
			obsProject = resolveProjectValue(*obs.Project, project)
		}
		if obs.DeletedAt != nil && strings.TrimSpace(*obs.DeletedAt) != "" {
			delete(observations, newDashboardEntityKey(obsProject, obs.SyncID))
			continue
		}
		topicKey := ""
		if obs.TopicKey != nil {
			topicKey = *obs.TopicKey
		}
		toolName := ""
		if obs.ToolName != nil {
			toolName = *obs.ToolName
		}
		upsertDashboardObservation(observations, obs.SyncID, obsProject, obs.SessionID, obs.Type, obs.Title, obs.Content, topicKey, toolName, chunk.chunkID, obs.CreatedAt)
	}
	for _, prompt := range chunk.parsed.Prompts {
		upsertDashboardPrompt(prompts, prompt.SyncID, resolveProjectValue(prompt.Project, project), prompt.SessionID, prompt.Content, chunk.chunkID, prompt.CreatedAt)
	}

	for _, mutation := range chunk.parsed.Mutations {
		if err := applyDashboardMutation(project, mutation, sessions, observations, prompts); err != nil {
			return fmt.Errorf("cloudstore: invalid dashboard mutation payload in chunk %q: %w", strings.TrimSpace(chunk.chunkID), err)
		}
	}

	creator := strings.TrimSpace(chunk.createdBy)
	if creator != "" {
		if _, ok := contributors[creator]; !ok {
			contributors[creator] = &DashboardContributorRow{CreatedBy: creator}
		}
		contributors[creator].Chunks++
		if contributorProjects[creator] == nil {
			contributorProjects[creator] = make(map[string]struct{})
		}
		contributorProjects[creator][project] = struct{}{}

		if projectContributors[project] == nil {
			projectContributors[project] = make(map[string]*DashboardContributorRow)
		}
		if _, ok := projectContributors[project][creator]; !ok {
			projectContributors[project][creator] = &DashboardContributorRow{CreatedBy: creator}
		}
		projectContributors[project][creator].Chunks++

		if chunk.createdAt.After(parseRFC3339(contributors[creator].LastChunkAt)) {
			contributors[creator].LastChunkAt = chunk.createdAt.UTC().Format(time.RFC3339)
		}
		if chunk.createdAt.After(parseRFC3339(projectContributors[project][creator].LastChunkAt)) {
			projectContributors[project][creator].LastChunkAt = chunk.createdAt.UTC().Format(time.RFC3339)
		}
	}
	return nil
}

func (f *dashboardReadModelFold) applyMutation(mutationRow dashboardMutationRow) error {
	mutation := store.SyncMutation{
		Seq:        mutationRow.seq,
		Entity:     mutationRow.entity,
		EntityKey:  mutationRow.entityKey,
		Op:         mutationRow.op,
		Payload:    string(bytes.TrimSpace(mutationRow.payload)),
		Project:    mutationRow.project,
		OccurredAt: mutationRow.occurredAt.UTC().Format(time.RFC3339),
	}
	f.projectPartitionSafe = f.projectPartitionSafe && !mutationRow.noncanonicalProject && dashboardMutationIsProjectLocal(mutationRow.project, mutation.Payload)
	if err := applyDashboardMutation(mutationRow.project, mutation, f.sessions, f.observations, f.prompts); err != nil {
		return fmt.Errorf("cloudstore: invalid dashboard mutation payload in cloud_mutations seq %d: %w", mutationRow.seq, err)
	}
	f.recordMutationKey(mutationRow)
	return nil
}

func (f *dashboardReadModelFold) recordMutationKey(row dashboardMutationRow) {
	entity := strings.TrimSpace(row.entity)
	project := strings.TrimSpace(row.project)
	key := mutationEntityKey(entity, row.entityKey)
	if entity == "" || project == "" || strings.TrimSpace(key) == "" {
		return
	}
	if f.mutationKeys[entity] == nil {
		f.mutationKeys[entity] = make(map[string]map[string]struct{})
	}
	if f.mutationKeys[entity][project] == nil {
		f.mutationKeys[entity][project] = make(map[string]struct{})
	}
	f.mutationKeys[entity][project][key] = struct{}{}
}

func (f *dashboardReadModelFold) finish() dashboardReadModel {
	sessions, observations, prompts := f.sessions, f.observations, f.prompts
	contributors, contributorProjects, projectContributors := f.contributors, f.contributorProjects, f.projectContributors
	projectChunkCounts := f.projectChunkCounts
	pruneDashboardEntitiesWithoutCloudMutation(f.mutationKeys, sessions, observations, prompts)

	projects := make(map[string]*DashboardProjectRow, len(projectChunkCounts))
	detailSessions := make(map[string][]DashboardSessionRow)
	detailObservations := make(map[string][]DashboardObservationRow)
	detailPrompts := make(map[string][]DashboardPromptRow)

	for project, chunks := range projectChunkCounts {
		projects[project] = &DashboardProjectRow{Project: project, Chunks: chunks}
	}

	for _, row := range sessions {
		if strings.TrimSpace(row.Project) == "" {
			continue
		}
		if _, ok := projects[row.Project]; !ok {
			projects[row.Project] = &DashboardProjectRow{Project: row.Project}
		}
		projects[row.Project].Sessions++
		detailSessions[row.Project] = append(detailSessions[row.Project], row)
	}
	for _, row := range observations {
		if strings.TrimSpace(row.Project) == "" {
			continue
		}
		if _, ok := projects[row.Project]; !ok {
			projects[row.Project] = &DashboardProjectRow{Project: row.Project}
		}
		projects[row.Project].Observations++
		detailObservations[row.Project] = append(detailObservations[row.Project], row)
	}
	for _, row := range prompts {
		if strings.TrimSpace(row.Project) == "" {
			continue
		}
		if _, ok := projects[row.Project]; !ok {
			projects[row.Project] = &DashboardProjectRow{Project: row.Project}
		}
		projects[row.Project].Prompts++
		detailPrompts[row.Project] = append(detailPrompts[row.Project], row)
	}

	projectRows := make([]DashboardProjectRow, 0, len(projects))
	projectDetails := make(map[string]DashboardProjectDetail, len(projects))
	for project, row := range projects {
		projectRows = append(projectRows, *row)

		contributorsForProject := make([]DashboardContributorRow, 0, len(projectContributors[project]))
		for _, contributorRow := range projectContributors[project] {
			contributorsForProject = append(contributorsForProject, *contributorRow)
		}
		sort.Slice(contributorsForProject, func(i, j int) bool {
			if contributorsForProject[i].Chunks != contributorsForProject[j].Chunks {
				return contributorsForProject[i].Chunks > contributorsForProject[j].Chunks
			}
			return contributorsForProject[i].CreatedBy < contributorsForProject[j].CreatedBy
		})

		sessionsForProject := append([]DashboardSessionRow(nil), detailSessions[project]...)
		sort.Slice(sessionsForProject, func(i, j int) bool {
			return sessionsForProject[i].StartedAt > sessionsForProject[j].StartedAt
		})

		observationsForProject := append([]DashboardObservationRow(nil), detailObservations[project]...)
		sort.Slice(observationsForProject, func(i, j int) bool {
			return observationsForProject[i].CreatedAt > observationsForProject[j].CreatedAt
		})

		promptsForProject := append([]DashboardPromptRow(nil), detailPrompts[project]...)
		sort.Slice(promptsForProject, func(i, j int) bool {
			return promptsForProject[i].CreatedAt > promptsForProject[j].CreatedAt
		})

		projectDetails[project] = DashboardProjectDetail{
			Project:      project,
			Stats:        *row,
			Contributors: contributorsForProject,
			Sessions:     sessionsForProject,
			Observations: observationsForProject,
			Prompts:      promptsForProject,
		}
	}

	sort.Slice(projectRows, func(i, j int) bool { return projectRows[i].Project < projectRows[j].Project })

	contributorRows := make([]DashboardContributorRow, 0, len(contributors))
	for _, row := range contributors {
		rowCopy := *row
		rowCopy.Projects = len(contributorProjects[row.CreatedBy])
		contributorRows = append(contributorRows, rowCopy)
	}
	sort.Slice(contributorRows, func(i, j int) bool {
		if contributorRows[i].Chunks != contributorRows[j].Chunks {
			return contributorRows[i].Chunks > contributorRows[j].Chunks
		}
		return contributorRows[i].CreatedBy < contributorRows[j].CreatedBy
	})

	totalChunks := 0
	for _, row := range projectRows {
		totalChunks += row.Chunks
	}

	return dashboardReadModel{
		projectPartitionSafe: f.projectPartitionSafe,
		projects:             projectRows,
		contributors:         contributorRows,
		projectDetails:       projectDetails,
		admin: DashboardAdminOverview{
			Projects:     len(projectRows),
			Contributors: len(contributorRows),
			Chunks:       totalChunks,
		},
	}
}

func pruneDashboardEntitiesWithoutCloudMutation(
	currentKeys map[string]map[string]map[string]struct{},
	sessions map[dashboardEntityKey]DashboardSessionRow,
	observations map[dashboardEntityKey]DashboardObservationRow,
	prompts map[dashboardEntityKey]DashboardPromptRow,
) {
	// cloud_chunks remain audit history, but once cloud_mutations has rows for an
	// entity type, dashboard browser counts should reflect the mutation-backed
	// current-state keys instead of treating every historical chunk payload row as
	// currently visible. currentKeys is entity -> project -> entity key, gathered
	// from cloud_mutations rows by dashboardReadModelFold.recordMutationKey.
	if keys, ok := currentKeys[store.SyncEntityObservation]; ok {
		pruneDashboardRowsWithoutCloudMutation(observations, keys, func(row DashboardObservationRow) string { return row.Project }, nil)
	}
	if keys, ok := currentKeys[store.SyncEntityPrompt]; ok {
		pruneDashboardRowsWithoutCloudMutation(prompts, keys, func(row DashboardPromptRow) string { return row.Project }, nil)
	}

	referencedSessions := make(map[string]map[string]struct{})
	addReferencedSession := func(project, sessionID string) {
		project = strings.TrimSpace(project)
		if project == "" || strings.TrimSpace(sessionID) == "" {
			return
		}
		if referencedSessions[project] == nil {
			referencedSessions[project] = make(map[string]struct{})
		}
		referencedSessions[project][sessionID] = struct{}{}
	}
	for _, row := range observations {
		addReferencedSession(row.Project, row.SessionID)
	}
	for _, row := range prompts {
		addReferencedSession(row.Project, row.SessionID)
	}
	if keys, ok := currentKeys[store.SyncEntitySession]; ok {
		pruneDashboardRowsWithoutCloudMutation(sessions, keys, func(row DashboardSessionRow) string { return row.Project }, referencedSessions)
	}
}

func pruneDashboardRowsWithoutCloudMutation[T any](rows map[dashboardEntityKey]T, currentKeys map[string]map[string]struct{}, projectOf func(T) string, preserveKeys map[string]map[string]struct{}) {
	for key := range rows {
		entityKey := key.entityKey
		project := strings.TrimSpace(projectOf(rows[key]))
		if keys, ok := preserveKeys[project]; ok {
			if _, preserved := keys[entityKey]; preserved {
				continue
			}
		}
		keys, ok := currentKeys[project]
		if !ok {
			continue
		}
		if _, ok := keys[entityKey]; !ok {
			delete(rows, key)
		}
	}
}

func resolveProjectValue(primary string, fallback string) string {
	if value := strings.TrimSpace(primary); value != "" {
		return value
	}
	return strings.TrimSpace(fallback)
}

func upsertDashboardSession(sessions map[dashboardEntityKey]DashboardSessionRow, sessionID, project, startedAt, endedAt, summary, directory string) {
	key := sessionID
	if strings.TrimSpace(key) == "" {
		return
	}
	trimmedProject := strings.TrimSpace(project)
	sessions[newDashboardSessionKey(trimmedProject, key)] = DashboardSessionRow{
		Project:   trimmedProject,
		SessionID: key,
		StartedAt: strings.TrimSpace(startedAt),
		EndedAt:   strings.TrimSpace(endedAt),
		Summary:   strings.TrimSpace(summary),
		Directory: strings.TrimSpace(directory),
	}
}

func upsertDashboardObservation(observations map[dashboardEntityKey]DashboardObservationRow, syncID, project, sessionID, obsType, title, content, topicKey, toolName, chunkID, createdAt string) {
	key := strings.TrimSpace(syncID)
	if key == "" {
		return
	}
	trimmedProject := strings.TrimSpace(project)
	observations[newDashboardEntityKey(trimmedProject, key)] = DashboardObservationRow{
		SyncID:    key,
		Project:   trimmedProject,
		SessionID: sessionID,
		ChunkID:   strings.TrimSpace(chunkID),
		Type:      strings.TrimSpace(obsType),
		Title:     strings.TrimSpace(title),
		Content:   strings.TrimSpace(content),
		TopicKey:  strings.TrimSpace(topicKey),
		ToolName:  strings.TrimSpace(toolName),
		CreatedAt: strings.TrimSpace(createdAt),
	}
}

func upsertDashboardPrompt(prompts map[dashboardEntityKey]DashboardPromptRow, syncID, project, sessionID, content, chunkID, createdAt string) {
	key := strings.TrimSpace(syncID)
	if key == "" {
		return
	}
	trimmedProject := strings.TrimSpace(project)
	prompts[newDashboardEntityKey(trimmedProject, key)] = DashboardPromptRow{
		SyncID:    key,
		Project:   trimmedProject,
		SessionID: sessionID,
		ChunkID:   strings.TrimSpace(chunkID),
		Content:   strings.TrimSpace(content),
		CreatedAt: strings.TrimSpace(createdAt),
	}
}

type dashboardSessionMutationPayload struct {
	ID         string  `json:"id"`
	Project    string  `json:"project"`
	StartedAt  string  `json:"started_at,omitempty"`
	EndedAt    string  `json:"ended_at,omitempty"`
	Summary    string  `json:"summary,omitempty"`
	Directory  string  `json:"directory,omitempty"`
	Deleted    bool    `json:"deleted,omitempty"`
	DeletedAt  *string `json:"deleted_at,omitempty"`
	HardDelete bool    `json:"hard_delete,omitempty"`
}

type dashboardObservationMutationPayload struct {
	SyncID     string  `json:"sync_id"`
	SessionID  string  `json:"session_id"`
	Type       string  `json:"type"`
	Title      string  `json:"title"`
	Content    string  `json:"content,omitempty"`
	TopicKey   string  `json:"topic_key,omitempty"`
	ToolName   string  `json:"tool_name,omitempty"`
	Project    *string `json:"project,omitempty"`
	CreatedAt  string  `json:"created_at,omitempty"`
	Deleted    bool    `json:"deleted,omitempty"`
	HardDelete bool    `json:"hard_delete,omitempty"`
}

type dashboardPromptMutationPayload struct {
	SyncID     string  `json:"sync_id"`
	SessionID  string  `json:"session_id"`
	Content    string  `json:"content"`
	Project    *string `json:"project,omitempty"`
	CreatedAt  string  `json:"created_at,omitempty"`
	Deleted    bool    `json:"deleted,omitempty"`
	HardDelete bool    `json:"hard_delete,omitempty"`
}

func applyDashboardMutation(
	chunkProject string,
	mutation store.SyncMutation,
	sessions map[dashboardEntityKey]DashboardSessionRow,
	observations map[dashboardEntityKey]DashboardObservationRow,
	prompts map[dashboardEntityKey]DashboardPromptRow,
) error {
	entity := strings.TrimSpace(mutation.Entity)
	op := strings.TrimSpace(mutation.Op)
	entityKey := mutationEntityKey(entity, mutation.EntityKey)

	switch entity {
	case store.SyncEntitySession:
		var body dashboardSessionMutationPayload
		if err := chunkcodec.DecodeSyncMutationPayload(mutation.Payload, &body); err != nil {
			return err
		}
		key := entityKey
		if strings.TrimSpace(key) == "" {
			key = body.ID
		} else if strings.TrimSpace(body.ID) != "" && key != body.ID {
			return fmt.Errorf("dashboard: session mutation key %q does not match payload id %q", key, body.ID)
		}
		project := resolveProjectValue(body.Project, chunkProject)
		if op == store.SyncOpDelete || body.Deleted || body.HardDelete || (body.DeletedAt != nil && strings.TrimSpace(*body.DeletedAt) != "") {
			delete(sessions, newDashboardSessionKey(project, key))
			return nil
		}
		// C3 + R2-5: Preserve close fields and StartedAt from a prior sessions-array pass.
		// Mutations may omit started_at or close fields; values from the prior pass must survive.
		existingStartedAt := ""
		existingEndedAt := ""
		existingSummary := ""
		existingDirectory := ""
		if existing, ok := sessions[newDashboardSessionKey(project, key)]; ok {
			existingStartedAt = existing.StartedAt
			existingEndedAt = existing.EndedAt
			existingSummary = existing.Summary
			existingDirectory = existing.Directory
		}
		resolvedStartedAt := body.StartedAt
		if resolvedStartedAt == "" {
			resolvedStartedAt = existingStartedAt
		}
		resolvedEndedAt := body.EndedAt
		if resolvedEndedAt == "" {
			resolvedEndedAt = existingEndedAt
		}
		resolvedSummary := body.Summary
		if resolvedSummary == "" {
			resolvedSummary = existingSummary
		}
		resolvedDirectory := body.Directory
		if resolvedDirectory == "" {
			resolvedDirectory = existingDirectory
		}
		upsertDashboardSession(sessions, key, project, resolvedStartedAt, resolvedEndedAt, resolvedSummary, resolvedDirectory)
	case store.SyncEntityObservation:
		var body dashboardObservationMutationPayload
		if err := chunkcodec.DecodeSyncMutationPayload(mutation.Payload, &body); err != nil {
			return err
		}
		key := resolveProjectValue(entityKey, body.SyncID)
		project := strings.TrimSpace(chunkProject)
		if body.Project != nil {
			project = resolveProjectValue(*body.Project, project)
		}
		if project == "" {
			if session, ok := sessions[newDashboardSessionKey(project, body.SessionID)]; ok {
				project = strings.TrimSpace(session.Project)
			}
		}
		if op == store.SyncOpDelete || body.Deleted || body.HardDelete {
			delete(observations, newDashboardEntityKey(project, key))
			return nil
		}
		// R2-6 + prior fixes: Preserve all scalar fields from a prior observations-array pass.
		// Mutations may carry only a subset of fields; any empty field inherits the stored value.
		existingChunkID := ""
		existingSessionID := ""
		existingType := ""
		existingTitle := ""
		existingContent := ""
		existingTopicKey := ""
		existingToolName := ""
		existingCreatedAt := ""
		if existing, ok := observations[newDashboardEntityKey(project, key)]; ok {
			existingChunkID = existing.ChunkID
			existingSessionID = existing.SessionID
			existingType = existing.Type
			existingTitle = existing.Title
			existingContent = existing.Content
			existingTopicKey = existing.TopicKey
			existingToolName = existing.ToolName
			existingCreatedAt = existing.CreatedAt
		}
		resolvedSessionID := body.SessionID
		if resolvedSessionID == "" {
			resolvedSessionID = existingSessionID
		}
		resolvedType := body.Type
		if resolvedType == "" {
			resolvedType = existingType
		}
		resolvedTitle := body.Title
		if resolvedTitle == "" {
			resolvedTitle = existingTitle
		}
		resolvedContent := body.Content
		if resolvedContent == "" {
			resolvedContent = existingContent
		}
		resolvedTopicKey := body.TopicKey
		if resolvedTopicKey == "" {
			resolvedTopicKey = existingTopicKey
		}
		resolvedToolName := body.ToolName
		if resolvedToolName == "" {
			resolvedToolName = existingToolName
		}
		resolvedCreatedAt := body.CreatedAt
		if resolvedCreatedAt == "" {
			resolvedCreatedAt = existingCreatedAt
		}
		upsertDashboardObservation(observations, key, project, resolvedSessionID, resolvedType, resolvedTitle, resolvedContent, resolvedTopicKey, resolvedToolName, existingChunkID, resolvedCreatedAt)
	case store.SyncEntityPrompt:
		var body dashboardPromptMutationPayload
		if err := chunkcodec.DecodeSyncMutationPayload(mutation.Payload, &body); err != nil {
			return err
		}
		key := resolveProjectValue(entityKey, body.SyncID)
		project := strings.TrimSpace(chunkProject)
		if body.Project != nil {
			project = resolveProjectValue(*body.Project, project)
		}
		if project == "" {
			if session, ok := sessions[newDashboardSessionKey(project, body.SessionID)]; ok {
				project = strings.TrimSpace(session.Project)
			}
		}
		if op == store.SyncOpDelete || body.Deleted || body.HardDelete {
			delete(prompts, newDashboardEntityKey(project, key))
			return nil
		}
		// C2: Preserve ChunkID from a prior prompts-array pass — mutations do not
		// carry which chunk they originated from, so inherit the stored value.
		// R3-4: Preserve SessionID and CreatedAt when the mutation omits them (same
		// pattern as observations R2-6).
		existingPromptChunkID := ""
		existingPromptContent := ""
		existingPromptSessionID := ""
		existingPromptCreatedAt := ""
		if existing, ok := prompts[newDashboardEntityKey(project, key)]; ok {
			existingPromptChunkID = existing.ChunkID
			existingPromptContent = existing.Content
			existingPromptSessionID = existing.SessionID
			existingPromptCreatedAt = existing.CreatedAt
		}
		resolvedPromptContent := body.Content
		if resolvedPromptContent == "" {
			resolvedPromptContent = existingPromptContent
		}
		resolvedPromptSessionID := body.SessionID
		if resolvedPromptSessionID == "" {
			resolvedPromptSessionID = existingPromptSessionID
		}
		resolvedPromptCreatedAt := body.CreatedAt
		if resolvedPromptCreatedAt == "" {
			resolvedPromptCreatedAt = existingPromptCreatedAt
		}
		upsertDashboardPrompt(prompts, key, project, resolvedPromptSessionID, resolvedPromptContent, existingPromptChunkID, resolvedPromptCreatedAt)
	}
	return nil
}

func (m dashboardReadModel) scoped(allowed map[string]struct{}) dashboardReadModel {
	// Empty map or wildcard sentinel "*" means no filtering.
	if len(allowed) == 0 {
		return m
	}
	if _, ok := allowed["*"]; ok {
		return m
	}
	projects := make([]DashboardProjectRow, 0, len(m.projects))
	projectDetails := make(map[string]DashboardProjectDetail)
	totalChunks := 0
	for _, row := range m.projects {
		if _, ok := allowed[strings.TrimSpace(row.Project)]; !ok {
			continue
		}
		projects = append(projects, row)
		totalChunks += row.Chunks
		if detail, exists := m.projectDetails[row.Project]; exists {
			projectDetails[row.Project] = detail
		}
	}

	type contributorAgg struct {
		chunks      int
		projects    map[string]struct{}
		lastChunkAt string
	}
	agg := make(map[string]*contributorAgg)
	for project, detail := range projectDetails {
		for _, contributor := range detail.Contributors {
			key := strings.TrimSpace(contributor.CreatedBy)
			if key == "" {
				continue
			}
			if _, ok := agg[key]; !ok {
				agg[key] = &contributorAgg{projects: make(map[string]struct{})}
			}
			agg[key].chunks += contributor.Chunks
			agg[key].projects[project] = struct{}{}
			if parseRFC3339(contributor.LastChunkAt).After(parseRFC3339(agg[key].lastChunkAt)) {
				agg[key].lastChunkAt = contributor.LastChunkAt
			}
		}
	}

	contributors := make([]DashboardContributorRow, 0, len(agg))
	for createdBy, row := range agg {
		contributors = append(contributors, DashboardContributorRow{
			CreatedBy:   createdBy,
			Chunks:      row.chunks,
			Projects:    len(row.projects),
			LastChunkAt: row.lastChunkAt,
		})
	}
	sort.Slice(contributors, func(i, j int) bool {
		if contributors[i].Chunks != contributors[j].Chunks {
			return contributors[i].Chunks > contributors[j].Chunks
		}
		return contributors[i].CreatedBy < contributors[j].CreatedBy
	})

	return dashboardReadModel{
		projects:       projects,
		contributors:   contributors,
		projectDetails: projectDetails,
		admin: DashboardAdminOverview{
			Projects:     len(projects),
			Contributors: len(contributors),
			Chunks:       totalChunks,
		},
	}
}

func parseRFC3339(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(value))
	if err != nil {
		return time.Time{}
	}
	return parsed
}

func (m dashboardReadModel) listContributors(query string) []DashboardContributorRow {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return append([]DashboardContributorRow(nil), m.contributors...)
	}
	filtered := make([]DashboardContributorRow, 0)
	for _, row := range m.contributors {
		if strings.Contains(strings.ToLower(row.CreatedBy), query) {
			filtered = append(filtered, row)
		}
	}
	return filtered
}

func (m dashboardReadModel) filterObservations(project, query string) []DashboardObservationRow {
	query = strings.ToLower(strings.TrimSpace(query))
	project = strings.TrimSpace(project)
	rows := make([]DashboardObservationRow, 0)
	for _, detail := range m.projectDetails {
		if project != "" && detail.Project != project {
			continue
		}
		for _, row := range detail.Observations {
			if query != "" {
				haystack := strings.ToLower(row.Title + " " + row.Type)
				if !strings.Contains(haystack, query) {
					continue
				}
			}
			rows = append(rows, row)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].CreatedAt > rows[j].CreatedAt })
	return rows
}

func (m dashboardReadModel) filterSessions(project, query string) []DashboardSessionRow {
	query = strings.ToLower(strings.TrimSpace(query))
	project = strings.TrimSpace(project)
	rows := make([]DashboardSessionRow, 0)
	for _, detail := range m.projectDetails {
		if project != "" && detail.Project != project {
			continue
		}
		for _, row := range detail.Sessions {
			if query != "" && !strings.Contains(strings.ToLower(row.SessionID), query) {
				continue
			}
			rows = append(rows, row)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].StartedAt > rows[j].StartedAt })
	return rows
}

func (m dashboardReadModel) filterPrompts(project, query string) []DashboardPromptRow {
	query = strings.ToLower(strings.TrimSpace(query))
	project = strings.TrimSpace(project)
	rows := make([]DashboardPromptRow, 0)
	for _, detail := range m.projectDetails {
		if project != "" && detail.Project != project {
			continue
		}
		for _, row := range detail.Prompts {
			if query != "" && !strings.Contains(strings.ToLower(row.Content), query) {
				continue
			}
			rows = append(rows, row)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].CreatedAt > rows[j].CreatedAt })
	return rows
}

// loadDashboardReadModel applies legacy deployment policy at every read boundary.
func (cs *CloudStore) loadDashboardReadModel() (dashboardReadModel, error) {
	model, err := cs.loadDashboardNeutralReadModel(context.Background())
	if err != nil {
		return dashboardReadModel{}, err
	}
	return model.scoped(cs.dashboardAllowedScopes), nil
}

func (cs *CloudStore) loadDashboardNeutralReadModel(ctx context.Context) (dashboardReadModel, error) {
	if err := ctx.Err(); err != nil {
		return dashboardReadModel{}, err
	}
	if cs == nil {
		return dashboardReadModel{}, fmt.Errorf("cloudstore: not initialized")
	}

	cs.dashboardReadModelMu.RLock()
	if cs.dashboardReadModelOK {
		cached := cs.dashboardReadModel
		cs.dashboardReadModelMu.RUnlock()
		return cached, nil
	}
	cs.dashboardReadModelMu.RUnlock()

	cs.dashboardReadModelMu.Lock()
	if cs.dashboardReadModelOK {
		cached := cs.dashboardReadModel
		cs.dashboardReadModelMu.Unlock()
		return cached, nil
	}
	// Concurrent cache misses share one in-flight build: a full build holds
	// every live entity in memory, so parallel copies multiply peak usage.
	if build := cs.dashboardReadModelBuild; build != nil {
		build.waiters.Add(1)
		cs.dashboardReadModelMu.Unlock()
		return build.wait(ctx)
	}
	// A generation whose rebuild crossed the build deadline serves the last
	// published model: a slow build must not leave the dashboard unavailable
	// and restart from scratch on every request.
	if stale := cs.dashboardReadModelStale; stale != nil && stale.gen == cs.dashboardReadModelGen {
		model := stale.model
		cs.dashboardReadModelMu.Unlock()
		return model, nil
	}
	buildCtx, cancelBuild := context.WithTimeout(context.Background(), dashboardReadModelBuildTimeout)
	build := &dashboardReadModelBuild{ctx: buildCtx, gen: cs.dashboardReadModelGen, done: make(chan struct{})}
	cs.dashboardReadModelBuild = build
	base := cs.dashboardReadModel
	projects := make([]string, 0, len(cs.dashboardReadModelDirty))
	for project := range cs.dashboardReadModelDirty {
		projects = append(projects, project)
	}
	cs.dashboardReadModelMu.Unlock()

	go func() {
		defer cancelBuild()
		cs.runDashboardReadModelBuild(build, base, projects)
	}()
	return build.wait(ctx)
}

// A request owns only its wait. The shared build can still satisfy other readers
// after the request that started it disconnects.
const dashboardReadModelBuildTimeout = 30 * time.Second

func (cs *CloudStore) runDashboardReadModelBuild(build *dashboardReadModelBuild, base dashboardReadModel, projects []string) {
	ctx := build.ctx
	defer func() {
		if cause := recover(); cause != nil {
			build.err = fmt.Errorf("%w: %v", errDashboardReadModelBuildAborted, cause)
		}
		cs.finishDashboardReadModelBuild(build)
	}()
	if cs.dashboardReadModelLoad != nil {
		build.model, build.err = cs.dashboardReadModelLoad(ctx)
	} else {
		build.model, build.err = cs.refreshDashboardProjects(ctx, base, projects)
	}
}

var errDashboardReadModelBuildAborted = errors.New("cloudstore: dashboard read model build aborted")

// dashboardReadModelStale is the servable floor during a slow rebuild: the last
// published model plus the generation whose build crossed the deadline.
type dashboardReadModelStale struct {
	gen   uint64
	model dashboardReadModel
}

// dashboardReadModelBuild is one in-flight read-model build shared by every
// cache miss that arrives while it runs.
type dashboardReadModelBuild struct {
	ctx     context.Context
	gen     uint64
	done    chan struct{}
	waiters atomic.Int32
	model   dashboardReadModel
	err     error
}

func (build *dashboardReadModelBuild) wait(ctx context.Context) (dashboardReadModel, error) {
	select {
	case <-ctx.Done():
		return dashboardReadModel{}, ctx.Err()
	case <-build.ctx.Done():
		// Completion closes done before canceling the build context.
		select {
		case <-build.done:
		default:
			return dashboardReadModel{}, build.ctx.Err()
		}
	case <-build.done:
	}
	return build.model, build.err
}

// finishDashboardReadModelBuild publishes a successful build only when no
// invalidation happened since it started, then releases its waiters. Errors
// are never cached; a build that crossed the deadline only keeps the last
// published model servable for its generation.
func (cs *CloudStore) finishDashboardReadModelBuild(build *dashboardReadModelBuild) {
	cs.dashboardReadModelMu.Lock()
	if build.ctx != nil && build.ctx.Err() != nil {
		build.err = build.ctx.Err()
	}
	if build.err != nil {
		build.model = dashboardReadModel{}
	}
	if cs.dashboardReadModelBuild == build {
		cs.dashboardReadModelBuild = nil
	}
	if build.err == nil && build.gen == cs.dashboardReadModelGen {
		cs.dashboardReadModel = build.model
		cs.dashboardReadModelOK = true
		cs.dashboardReadModelDirty = nil
		cs.dashboardReadModelStale = &dashboardReadModelStale{gen: build.gen, model: build.model}
	} else if build.gen == cs.dashboardReadModelGen && errors.Is(build.err, context.DeadlineExceeded) && cs.dashboardReadModelStale != nil {
		// The rebuild ran past the deadline: keep the last published model
		// servable for this generation instead of rebuilding it again.
		cs.dashboardReadModelStale.gen = build.gen
	}
	cs.dashboardReadModelMu.Unlock()
	close(build.done)
}

func (cs *CloudStore) buildDashboardReadModel(ctx context.Context) (dashboardReadModel, error) {
	// Rows are streamed in canonical fold order so only one decoded chunk
	// payload is alive at a time; materializing every chunk exhausted memory.
	fold := newDashboardReadModelFold()
	if err := cs.streamDashboardChunkRowsForProject(ctx, "", fold.applyChunk); err != nil {
		return dashboardReadModel{}, err
	}
	if err := cs.streamDashboardMutationRowsForProject(ctx, "", fold.applyMutation); err != nil {
		return dashboardReadModel{}, err
	}
	model := fold.finish()
	controls, err := cs.listProjectSyncControls(ctx)
	if err != nil {
		return dashboardReadModel{}, err
	}
	return model.withRegisteredProjects(controls), nil
}

// withRegisteredProjects preserves content-derived inventory and adds empty registrations.
func (m dashboardReadModel) withRegisteredProjects(controls []ProjectSyncControl) dashboardReadModel {
	for _, control := range controls {
		project := strings.TrimSpace(control.Project)
		if project == "" {
			continue
		}
		if _, exists := m.projectDetails[project]; exists {
			continue
		}
		row := DashboardProjectRow{Project: project}
		m.projects = append(m.projects, row)
		m.projectDetails[project] = DashboardProjectDetail{Project: project, Stats: row}
	}
	sort.Slice(m.projects, func(i, j int) bool { return m.projects[i].Project < m.projects[j].Project })
	m.admin.Projects = len(m.projects)
	return m
}

func (cs *CloudStore) ListProjects(query string) ([]DashboardProjectRow, error) {
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return nil, err
	}
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return model.projects, nil
	}
	filtered := make([]DashboardProjectRow, 0)
	for _, row := range model.projects {
		if strings.Contains(strings.ToLower(row.Project), query) {
			filtered = append(filtered, row)
		}
	}
	return filtered, nil
}

func (cs *CloudStore) ProjectDetail(project string) (DashboardProjectDetail, error) {
	normalized, err := cs.normalizeDashboardProject(project)
	if err != nil {
		return DashboardProjectDetail{}, err
	}
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return DashboardProjectDetail{}, err
	}
	detail, ok := model.projectDetails[normalized]
	if !ok {
		return DashboardProjectDetail{}, fmt.Errorf("%w: %s", ErrDashboardProjectNotFound, normalized)
	}
	return detail, nil
}

func (cs *CloudStore) ListContributors(query string) ([]DashboardContributorRow, error) {
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return nil, err
	}
	return model.listContributors(query), nil
}

func (cs *CloudStore) ListRecentSessions(project string, query string, limit int) ([]DashboardSessionRow, error) {
	normalizedProject, err := cs.normalizeDashboardProjectFilter(project)
	if err != nil {
		return nil, err
	}
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return nil, err
	}
	if normalizedProject != "" {
		if _, ok := model.projectDetails[normalizedProject]; !ok {
			return nil, fmt.Errorf("%w: %s", ErrDashboardProjectNotFound, normalizedProject)
		}
	}
	rows := model.filterSessions(normalizedProject, query)
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (cs *CloudStore) ListRecentObservations(project string, query string, limit int) ([]DashboardObservationRow, error) {
	normalizedProject, err := cs.normalizeDashboardProjectFilter(project)
	if err != nil {
		return nil, err
	}
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return nil, err
	}
	if normalizedProject != "" {
		if _, ok := model.projectDetails[normalizedProject]; !ok {
			return nil, fmt.Errorf("%w: %s", ErrDashboardProjectNotFound, normalizedProject)
		}
	}
	rows := model.filterObservations(normalizedProject, query)
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (cs *CloudStore) ListRecentPrompts(project string, query string, limit int) ([]DashboardPromptRow, error) {
	normalizedProject, err := cs.normalizeDashboardProjectFilter(project)
	if err != nil {
		return nil, err
	}
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return nil, err
	}
	if normalizedProject != "" {
		if _, ok := model.projectDetails[normalizedProject]; !ok {
			return nil, fmt.Errorf("%w: %s", ErrDashboardProjectNotFound, normalizedProject)
		}
	}
	rows := model.filterPrompts(normalizedProject, query)
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (cs *CloudStore) normalizeDashboardProject(project string) (string, error) {
	project, _ = store.NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return "", fmt.Errorf("%w", ErrDashboardProjectInvalid)
	}
	if cs.dashboardAllowedAll {
		return project, nil
	}
	if len(cs.dashboardAllowedScopes) > 0 {
		if _, ok := cs.dashboardAllowedScopes[project]; !ok {
			return "", fmt.Errorf("%w", ErrDashboardProjectForbidden)
		}
	}
	return project, nil
}

func (cs *CloudStore) normalizeDashboardProjectFilter(project string) (string, error) {
	if strings.TrimSpace(project) == "" {
		return "", nil
	}
	return cs.normalizeDashboardProject(project)
}

func (cs *CloudStore) AdminOverview() (DashboardAdminOverview, error) {
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return DashboardAdminOverview{}, err
	}
	return model.admin, nil
}

// DashboardScopedStore is an immutable, request-owned view over CloudStore's
// permission-neutral dashboard read model. It never updates the shared cache.
type DashboardScopedStore struct {
	base    *CloudStore
	model   dashboardReadModel
	allowed map[string]struct{}
}

// DashboardStoreForProjects scopes the neutral cache by managed grants only.
// An empty grant set intentionally produces an empty view, never wildcard access.
func (cs *CloudStore) DashboardStoreForProjects(projects []string) (*DashboardScopedStore, error) {
	return cs.DashboardStoreForProjectsContext(context.Background(), projects)
}

// DashboardStoreForProjectsContext lets a request cancel its wait for the shared dashboard read model.
func (cs *CloudStore) DashboardStoreForProjectsContext(ctx context.Context, projects []string) (*DashboardScopedStore, error) {
	model, err := cs.loadDashboardNeutralReadModel(ctx)
	if err != nil {
		return nil, err
	}
	// Grants carry normalized identities, while the read model retains canonical
	// names. An ambiguous identity must authorize neither project, even when a
	// canonical name itself equals that identity.
	canonicalByGrant := make(map[string]string, len(model.projects))
	for _, row := range model.projects {
		key := NormalizeProjectGrant(row.Project)
		if _, exists := canonicalByGrant[key]; exists {
			canonicalByGrant[key] = ""
		} else {
			canonicalByGrant[key] = row.Project
		}
	}
	principalAllowed := make(map[string]struct{}, len(projects))
	principalAll := false
	for _, project := range projects {
		if strings.TrimSpace(project) == "*" {
			principalAll = true
			continue
		}
		key := NormalizeProjectGrant(project)
		if canonical := canonicalByGrant[key]; key != "" && canonical != "" {
			principalAllowed[canonical] = struct{}{}
		}
	}

	allowed := principalAllowed
	if principalAll {
		allowed = map[string]struct{}{"*": {}}
	}

	if len(allowed) == 0 {
		model = dashboardReadModel{projects: []DashboardProjectRow{}, contributors: []DashboardContributorRow{}, projectDetails: map[string]DashboardProjectDetail{}}
	} else if _, all := allowed["*"]; !all {
		model = model.scoped(allowed)
	}
	return &DashboardScopedStore{base: cs, model: model, allowed: allowed}, nil
}

func (s *DashboardScopedStore) scopedProject(project string) (string, error) {
	project, _ = store.NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return "", ErrDashboardProjectInvalid
	}
	if _, all := s.allowed["*"]; !all {
		if _, ok := s.allowed[project]; !ok {
			return "", ErrDashboardProjectForbidden
		}
	}
	return project, nil
}

func (s *DashboardScopedStore) scopedProjectFilter(project string) (string, error) {
	if strings.TrimSpace(project) == "" {
		return "", nil
	}
	return s.scopedProject(project)
}

func (s *DashboardScopedStore) ListProjects(query string) ([]DashboardProjectRow, error) {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return append([]DashboardProjectRow(nil), s.model.projects...), nil
	}
	rows := make([]DashboardProjectRow, 0)
	for _, row := range s.model.projects {
		if strings.Contains(strings.ToLower(row.Project), query) {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func (s *DashboardScopedStore) ProjectDetail(project string) (DashboardProjectDetail, error) {
	project, err := s.scopedProject(project)
	if err != nil {
		return DashboardProjectDetail{}, err
	}
	detail, ok := s.model.projectDetails[project]
	if !ok {
		return DashboardProjectDetail{}, fmt.Errorf("%w: %s", ErrDashboardProjectNotFound, project)
	}
	return detail, nil
}

func (s *DashboardScopedStore) ListContributors(query string) ([]DashboardContributorRow, error) {
	return s.model.listContributors(query), nil
}

func (s *DashboardScopedStore) ListRecentSessions(project, query string, limit int) ([]DashboardSessionRow, error) {
	project, err := s.scopedProjectFilter(project)
	if err != nil {
		return nil, err
	}
	if project != "" {
		if _, ok := s.model.projectDetails[project]; !ok {
			return nil, fmt.Errorf("%w: %s", ErrDashboardProjectNotFound, project)
		}
	}
	rows := s.model.filterSessions(project, query)
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (s *DashboardScopedStore) ListRecentObservations(project, query string, limit int) ([]DashboardObservationRow, error) {
	project, err := s.scopedProjectFilter(project)
	if err != nil {
		return nil, err
	}
	if project != "" {
		if _, ok := s.model.projectDetails[project]; !ok {
			return nil, fmt.Errorf("%w: %s", ErrDashboardProjectNotFound, project)
		}
	}
	rows := s.model.filterObservations(project, query)
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (s *DashboardScopedStore) ListRecentPrompts(project, query string, limit int) ([]DashboardPromptRow, error) {
	project, err := s.scopedProjectFilter(project)
	if err != nil {
		return nil, err
	}
	if project != "" {
		if _, ok := s.model.projectDetails[project]; !ok {
			return nil, fmt.Errorf("%w: %s", ErrDashboardProjectNotFound, project)
		}
	}
	rows := s.model.filterPrompts(project, query)
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func dashboardPage[T any](rows []T, limit, offset int) ([]T, int) {
	total := len(rows)
	if offset > total {
		return []T{}, total
	}
	end := offset + limit
	if end > total || limit <= 0 {
		end = total
	}
	return rows[offset:end], total
}

func (s *DashboardScopedStore) ListProjectsPaginated(query string, limit, offset int) ([]DashboardProjectRow, int, error) {
	rows, err := s.ListProjects(query)
	if err != nil {
		return nil, 0, err
	}
	page, total := dashboardPage(rows, limit, offset)
	return page, total, nil
}

func (s *DashboardScopedStore) ListRecentObservationsPaginated(project, query, obsType string, limit, offset int) ([]DashboardObservationRow, int, error) {
	rows, err := s.ListRecentObservations(project, query, 0)
	if err != nil {
		return nil, 0, err
	}
	if obsType != "" {
		filtered := make([]DashboardObservationRow, 0, len(rows))
		for _, row := range rows {
			if strings.EqualFold(row.Type, strings.TrimSpace(obsType)) {
				filtered = append(filtered, row)
			}
		}
		rows = filtered
	}
	page, total := dashboardPage(rows, limit, offset)
	return page, total, nil
}

func (s *DashboardScopedStore) ListRecentSessionsPaginated(project, query string, limit, offset int) ([]DashboardSessionRow, int, error) {
	rows, err := s.ListRecentSessions(project, query, 0)
	if err != nil {
		return nil, 0, err
	}
	page, total := dashboardPage(rows, limit, offset)
	return page, total, nil
}

func (s *DashboardScopedStore) ListRecentPromptsPaginated(project, query string, limit, offset int) ([]DashboardPromptRow, int, error) {
	rows, err := s.ListRecentPrompts(project, query, 0)
	if err != nil {
		return nil, 0, err
	}
	page, total := dashboardPage(rows, limit, offset)
	return page, total, nil
}

func (s *DashboardScopedStore) ListContributorsPaginated(query string, limit, offset int) ([]DashboardContributorRow, int, error) {
	rows, err := s.ListContributors(query)
	if err != nil {
		return nil, 0, err
	}
	page, total := dashboardPage(rows, limit, offset)
	return page, total, nil
}

func (s *DashboardScopedStore) GetSessionDetail(project, sessionID string) (DashboardSessionRow, []DashboardObservationRow, []DashboardPromptRow, error) {
	detail, err := s.ProjectDetail(project)
	if err != nil {
		return DashboardSessionRow{}, nil, nil, err
	}
	for _, session := range detail.Sessions {
		if session.SessionID != sessionID {
			continue
		}
		var observations []DashboardObservationRow
		for _, observation := range detail.Observations {
			if observation.SessionID == sessionID {
				observations = append(observations, observation)
			}
		}
		var prompts []DashboardPromptRow
		for _, prompt := range detail.Prompts {
			if prompt.SessionID == sessionID {
				prompts = append(prompts, prompt)
			}
		}
		return session, observations, prompts, nil
	}
	return DashboardSessionRow{}, nil, nil, fmt.Errorf("%w: session %s in project %s", ErrDashboardSessionNotFound, sessionID, detail.Project)
}

func (s *DashboardScopedStore) GetObservationDetail(project, sessionID, syncID string) (DashboardObservationRow, DashboardSessionRow, []DashboardObservationRow, error) {
	detail, err := s.ProjectDetail(project)
	if err != nil {
		return DashboardObservationRow{}, DashboardSessionRow{}, nil, err
	}
	syncID = strings.TrimSpace(syncID)
	for _, observation := range detail.Observations {
		if observation.SessionID != sessionID || observation.SyncID != syncID {
			continue
		}
		var session DashboardSessionRow
		for _, candidate := range detail.Sessions {
			if candidate.SessionID == sessionID {
				session = candidate
				break
			}
		}
		var related []DashboardObservationRow
		for _, candidate := range detail.Observations {
			if candidate.SessionID == sessionID && candidate.SyncID != syncID {
				related = append(related, candidate)
			}
		}
		return observation, session, related, nil
	}
	return DashboardObservationRow{}, DashboardSessionRow{}, nil, fmt.Errorf("%w: observation %s/%s in project %s", ErrDashboardObservationNotFound, sessionID, syncID, detail.Project)
}

func (s *DashboardScopedStore) GetPromptDetail(project, sessionID, syncID string) (DashboardPromptRow, DashboardSessionRow, []DashboardPromptRow, error) {
	detail, err := s.ProjectDetail(project)
	if err != nil {
		return DashboardPromptRow{}, DashboardSessionRow{}, nil, err
	}
	syncID = strings.TrimSpace(syncID)
	for _, prompt := range detail.Prompts {
		if prompt.SessionID != sessionID || prompt.SyncID != syncID {
			continue
		}
		var session DashboardSessionRow
		for _, candidate := range detail.Sessions {
			if candidate.SessionID == sessionID {
				session = candidate
				break
			}
		}
		var related []DashboardPromptRow
		for _, candidate := range detail.Prompts {
			if candidate.SessionID == sessionID && candidate.SyncID != syncID {
				related = append(related, candidate)
			}
		}
		return prompt, session, related, nil
	}
	return DashboardPromptRow{}, DashboardSessionRow{}, nil, fmt.Errorf("%w: prompt %s/%s in project %s", ErrDashboardPromptNotFound, sessionID, syncID, detail.Project)
}

func (s *DashboardScopedStore) GetContributorDetail(name string) (DashboardContributorRow, []DashboardSessionRow, []DashboardObservationRow, []DashboardPromptRow, error) {
	name = strings.TrimSpace(name)
	var contributor DashboardContributorRow
	for _, row := range s.model.contributors {
		if strings.EqualFold(strings.TrimSpace(row.CreatedBy), name) {
			contributor = row
			break
		}
	}
	if contributor.CreatedBy == "" {
		return DashboardContributorRow{}, nil, nil, nil, fmt.Errorf("%w: contributor %s", ErrDashboardContributorNotFound, name)
	}
	var sessions []DashboardSessionRow
	var observations []DashboardObservationRow
	var prompts []DashboardPromptRow
	for _, detail := range s.model.projectDetails {
		found := false
		for _, row := range detail.Contributors {
			if strings.EqualFold(strings.TrimSpace(row.CreatedBy), name) {
				found = true
				break
			}
		}
		if found {
			sessions = append(sessions, detail.Sessions...)
			observations = append(observations, detail.Observations...)
			prompts = append(prompts, detail.Prompts...)
		}
	}
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].StartedAt > sessions[j].StartedAt })
	sort.Slice(observations, func(i, j int) bool { return observations[i].CreatedAt > observations[j].CreatedAt })
	sort.Slice(prompts, func(i, j int) bool { return prompts[i].CreatedAt > prompts[j].CreatedAt })
	return contributor, sessions, observations, prompts, nil
}

func (s *DashboardScopedStore) AdminOverview() (DashboardAdminOverview, error) {
	return s.model.admin, nil
}

func (s *DashboardScopedStore) ListDistinctTypes() ([]string, error) {
	seen := make(map[string]struct{})
	for _, detail := range s.model.projectDetails {
		for _, observation := range detail.Observations {
			if kind := strings.TrimSpace(observation.Type); kind != "" {
				seen[kind] = struct{}{}
			}
		}
	}
	types := make([]string, 0, len(seen))
	for kind := range seen {
		types = append(types, kind)
	}
	sort.Strings(types)
	return types, nil
}

func (s *DashboardScopedStore) SystemHealth() (DashboardSystemHealth, error) {
	return s.base.dashboardSystemHealth(s.model), nil
}

func (s *DashboardScopedStore) ListProjectSyncControls() ([]ProjectSyncControl, error) {
	controls, err := s.base.ListProjectSyncControls()
	if err != nil {
		return nil, err
	}
	return s.filterProjectSyncControls(controls)
}

func (s *DashboardScopedStore) filterProjectSyncControls(controls []ProjectSyncControl) ([]ProjectSyncControl, error) {
	filtered := make([]ProjectSyncControl, 0, len(controls))
	for _, control := range controls {
		if _, err := s.scopedProject(control.Project); err != nil {
			if errors.Is(err, ErrDashboardProjectForbidden) {
				continue
			}
			return nil, fmt.Errorf("cloudstore: validate dashboard sync control project %q: %w", control.Project, err)
		}
		filtered = append(filtered, control)
	}
	return filtered, nil
}

func (s *DashboardScopedStore) GetProjectSyncControl(project string) (*ProjectSyncControl, error) {
	project, err := s.scopedProject(project)
	if err != nil {
		return nil, err
	}
	return s.base.GetProjectSyncControl(project)
}

func (s *DashboardScopedStore) SetProjectSyncEnabled(project string, enabled bool, updatedBy, reason string) error {
	project, err := s.scopedProject(project)
	if err != nil {
		return err
	}
	return s.base.SetProjectSyncEnabled(project, enabled, updatedBy, reason)
}

func (s *DashboardScopedStore) IsProjectSyncEnabled(project string) (bool, error) {
	project, err := s.scopedProject(project)
	if err != nil {
		return false, err
	}
	return s.base.IsProjectSyncEnabled(project)
}

// Audit entries are not project-addressable, so a principal-scoped dashboard
// view returns no entries rather than exposing cross-project audit metadata.
func (s *DashboardScopedStore) ListAuditEntriesPaginated(context.Context, AuditFilter, int, int) ([]DashboardAuditRow, int, error) {
	return []DashboardAuditRow{}, 0, nil
}

type dashboardChunkRow struct {
	chunkID   string
	project   string
	createdBy string
	createdAt time.Time
	parsed    engramsync.ChunkData
}

type dashboardMutationRow struct {
	noncanonicalProject bool
	seq                 int64
	project             string
	entity              string
	entityKey           string
	op                  string
	payload             []byte
	occurredAt          time.Time
}

// dashboardChunkStreamQuery reproduces the buildDashboardReadModelFromRows chunk
// sort: created_at, chunk_id, project_name, created_by ascending. COLLATE "C"
// makes text comparison byte-wise, matching Go string ordering.
const dashboardChunkStreamQuery = `SELECT chunk_id, project_name, created_by, created_at, payload FROM cloud_chunks
	ORDER BY created_at ASC, chunk_id COLLATE "C" ASC, project_name COLLATE "C" ASC, created_by COLLATE "C" ASC`

// dashboardMutationStreamQuery reproduces the mutation sort; seq is the unique
// BIGSERIAL primary key, so it alone determines the order.
const dashboardMutationStreamQuery = `SELECT seq, project, entity, entity_key, op, payload, occurred_at FROM cloud_mutations
	ORDER BY seq ASC`

// streamDashboardChunkRowsForProject decodes cloud_chunks one row at a time in canonical
// fold order. The decoded payload is only valid for the duration of apply.
func (cs *CloudStore) streamDashboardChunkRowsForProject(ctx context.Context, project string, apply func(dashboardChunkRow) error) error {
	if cs == nil || cs.db == nil {
		return fmt.Errorf("cloudstore: not initialized")
	}
	// Cache inputs are permission-neutral; public readers apply credential scope.
	query := dashboardChunkStreamQuery
	var args []any
	if project != "" {
		query = strings.Replace(query, "\n\tORDER BY", "\n\tWHERE project_name = $1\n\tORDER BY", 1)
		args = append(args, project)
	}
	rows, err := cs.db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("cloudstore: dashboard query chunks: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var chunkID string
		var projectName string
		var createdBy string
		var createdAt time.Time
		// RawBytes avoids copying payloads that can reach tens of megabytes; it
		// is only read by json.Unmarshal before the next Scan.
		var payload sql.RawBytes
		if err := rows.Scan(&chunkID, &projectName, &createdBy, &createdAt, &payload); err != nil {
			return fmt.Errorf("cloudstore: dashboard scan chunk row: %w", err)
		}
		parsed := engramsync.ChunkData{}
		if err := json.Unmarshal(payload, &parsed); err != nil {
			return fmt.Errorf("cloudstore: dashboard decode chunk payload for chunk %q: %w", strings.TrimSpace(chunkID), err)
		}
		row := dashboardChunkRow{chunkID: strings.TrimSpace(chunkID), project: projectName, createdBy: strings.TrimSpace(createdBy), createdAt: createdAt.UTC(), parsed: parsed}
		if err := apply(row); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("cloudstore: dashboard iterate chunks: %w", err)
	}
	return nil
}

// streamDashboardMutationRowsForProject reads cloud_mutations one row at a time in seq
// order. row.payload aliases driver memory and is only valid during apply.
func (cs *CloudStore) streamDashboardMutationRowsForProject(ctx context.Context, project string, apply func(dashboardMutationRow) error) error {
	if cs == nil || cs.db == nil {
		return fmt.Errorf("cloudstore: not initialized")
	}
	// Cache inputs are permission-neutral; public readers apply credential scope.
	query := dashboardMutationStreamQuery
	var args []any
	if project != "" {
		query = strings.Replace(query, "\n\tORDER BY", "\n\tWHERE project = $1\n\tORDER BY", 1)
		args = append(args, project)
	}
	rows, err := cs.db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("cloudstore: dashboard query mutations: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var row dashboardMutationRow
		var payload sql.RawBytes
		if err := rows.Scan(&row.seq, &row.project, &row.entity, &row.entityKey, &row.op, &payload, &row.occurredAt); err != nil {
			return fmt.Errorf("cloudstore: dashboard scan mutation row: %w", err)
		}
		row.noncanonicalProject = row.project != strings.TrimSpace(row.project)
		row.project = strings.TrimSpace(row.project)
		row.entity = strings.TrimSpace(row.entity)
		row.entityKey = mutationEntityKey(row.entity, row.entityKey)
		row.op = strings.TrimSpace(row.op)
		row.payload = bytes.TrimSpace(payload)
		row.occurredAt = row.occurredAt.UTC()
		if len(row.payload) == 0 {
			row.payload = []byte(`{}`)
		}
		if err := apply(row); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("cloudstore: dashboard iterate mutations: %w", err)
	}
	return nil
}

// ─── SystemHealth ─────────────────────────────────────────────────────────────

// SystemHealth returns aggregate metrics from the in-memory read model plus a DB ping.
// Satisfies REQ-105 / AD-3.
func (cs *CloudStore) SystemHealth() (DashboardSystemHealth, error) {
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return DashboardSystemHealth{}, err
	}

	return cs.dashboardSystemHealth(model), nil
}

func (cs *CloudStore) dashboardSystemHealth(model dashboardReadModel) DashboardSystemHealth {
	totalSessions := 0
	totalObservations := 0
	totalPrompts := 0
	for _, detail := range model.projectDetails {
		totalSessions += len(detail.Sessions)
		totalObservations += len(detail.Observations)
		totalPrompts += len(detail.Prompts)
	}

	// Ping DB with a short timeout.
	dbConnected := false
	if cs.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		if err := cs.db.PingContext(ctx); err == nil {
			dbConnected = true
		}
	}

	return DashboardSystemHealth{
		DBConnected:  dbConnected,
		Projects:     len(model.projects),
		Contributors: len(model.contributors),
		Sessions:     totalSessions,
		Observations: totalObservations,
		Prompts:      totalPrompts,
		Chunks:       model.admin.Chunks,
	}
}

// ─── Batch 6: Connected Navigation Methods ───────────────────────────────────

// GetContributorDetail returns the contributor row plus all sessions, observations,
// and prompts that belong to projects the contributor has created chunks in.
// Purely in-memory scan of dashboardReadModel. Satisfies (h).
func (cs *CloudStore) GetContributorDetail(name string) (DashboardContributorRow, []DashboardSessionRow, []DashboardObservationRow, []DashboardPromptRow, error) {
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return DashboardContributorRow{}, nil, nil, nil, err
	}

	name = strings.TrimSpace(name)
	var contributor DashboardContributorRow
	found := false
	for _, c := range model.contributors {
		if strings.EqualFold(strings.TrimSpace(c.CreatedBy), name) {
			contributor = c
			found = true
			break
		}
	}
	if !found {
		// R4-7: Return ErrDashboardContributorNotFound (not ErrDashboardProjectNotFound) so the
		// HTTP handler can produce "Contributor not found" instead of "Project not found".
		return DashboardContributorRow{}, nil, nil, nil, fmt.Errorf("%w: contributor %s", ErrDashboardContributorNotFound, name)
	}

	// Find all projects that this contributor has contributed chunks to.
	contributorProjects := make(map[string]struct{})
	for project, detail := range model.projectDetails {
		for _, c := range detail.Contributors {
			if strings.EqualFold(strings.TrimSpace(c.CreatedBy), name) {
				contributorProjects[project] = struct{}{}
				break
			}
		}
	}

	var sessions []DashboardSessionRow
	var observations []DashboardObservationRow
	var prompts []DashboardPromptRow
	for project := range contributorProjects {
		detail, ok := model.projectDetails[project]
		if !ok {
			continue
		}
		sessions = append(sessions, detail.Sessions...)
		observations = append(observations, detail.Observations...)
		prompts = append(prompts, detail.Prompts...)
	}

	sort.Slice(sessions, func(i, j int) bool { return sessions[i].StartedAt > sessions[j].StartedAt })
	sort.Slice(observations, func(i, j int) bool { return observations[i].CreatedAt > observations[j].CreatedAt })
	sort.Slice(prompts, func(i, j int) bool { return prompts[i].CreatedAt > prompts[j].CreatedAt })

	return contributor, sessions, observations, prompts, nil
}

// ListDistinctTypes returns a sorted list of distinct, non-empty observation types
// from the in-memory read model. Satisfies (m).
func (cs *CloudStore) ListDistinctTypes() ([]string, error) {
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return nil, err
	}

	seen := make(map[string]struct{})
	for _, detail := range model.projectDetails {
		for _, obs := range detail.Observations {
			t := strings.TrimSpace(obs.Type)
			if t != "" {
				seen[t] = struct{}{}
			}
		}
	}

	types := make([]string, 0, len(seen))
	for t := range seen {
		types = append(types, t)
	}
	sort.Strings(types)
	return types, nil
}

// ─── Paginated List Methods (in-memory slicing) ───────────────────────────────

// ListProjectsPaginated returns a page of projects filtered by query.
// Satisfies Design Decision 1 (in-memory slicing, no SQL LIMIT/OFFSET).
func (cs *CloudStore) ListProjectsPaginated(query string, limit, offset int) ([]DashboardProjectRow, int, error) {
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return nil, 0, err
	}
	query = strings.ToLower(strings.TrimSpace(query))
	filtered := make([]DashboardProjectRow, 0, len(model.projects))
	for _, row := range model.projects {
		if query == "" || strings.Contains(strings.ToLower(row.Project), query) {
			filtered = append(filtered, row)
		}
	}
	total := len(filtered)
	if offset > total {
		return []DashboardProjectRow{}, total, nil
	}
	end := offset + limit
	if end > total || limit <= 0 {
		end = total
	}
	return filtered[offset:end], total, nil
}

// ListRecentObservationsPaginated returns a page of observations.
func (cs *CloudStore) ListRecentObservationsPaginated(project, query, obsType string, limit, offset int) ([]DashboardObservationRow, int, error) {
	normalizedProject, err := cs.normalizeDashboardProjectFilter(project)
	if err != nil {
		return nil, 0, err
	}
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return nil, 0, err
	}
	rows := model.filterObservations(normalizedProject, query)
	// Apply type filter.
	obsType = strings.TrimSpace(obsType)
	if obsType != "" {
		filtered := make([]DashboardObservationRow, 0)
		for _, r := range rows {
			if strings.EqualFold(r.Type, obsType) {
				filtered = append(filtered, r)
			}
		}
		rows = filtered
	}
	total := len(rows)
	if offset > total {
		return []DashboardObservationRow{}, total, nil
	}
	end := offset + limit
	if end > total || limit <= 0 {
		end = total
	}
	return rows[offset:end], total, nil
}

// ListRecentSessionsPaginated returns a page of sessions.
func (cs *CloudStore) ListRecentSessionsPaginated(project, query string, limit, offset int) ([]DashboardSessionRow, int, error) {
	normalizedProject, err := cs.normalizeDashboardProjectFilter(project)
	if err != nil {
		return nil, 0, err
	}
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return nil, 0, err
	}
	rows := model.filterSessions(normalizedProject, query)
	total := len(rows)
	if offset > total {
		return []DashboardSessionRow{}, total, nil
	}
	end := offset + limit
	if end > total || limit <= 0 {
		end = total
	}
	return rows[offset:end], total, nil
}

// ListRecentPromptsPaginated returns a page of prompts.
func (cs *CloudStore) ListRecentPromptsPaginated(project, query string, limit, offset int) ([]DashboardPromptRow, int, error) {
	normalizedProject, err := cs.normalizeDashboardProjectFilter(project)
	if err != nil {
		return nil, 0, err
	}
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return nil, 0, err
	}
	rows := model.filterPrompts(normalizedProject, query)
	total := len(rows)
	if offset > total {
		return []DashboardPromptRow{}, total, nil
	}
	end := offset + limit
	if end > total || limit <= 0 {
		end = total
	}
	return rows[offset:end], total, nil
}

// ListContributorsPaginated returns a page of contributors.
func (cs *CloudStore) ListContributorsPaginated(query string, limit, offset int) ([]DashboardContributorRow, int, error) {
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return nil, 0, err
	}
	rows := model.listContributors(query)
	total := len(rows)
	if offset > total {
		return []DashboardContributorRow{}, total, nil
	}
	end := offset + limit
	if end > total || limit <= 0 {
		end = total
	}
	return rows[offset:end], total, nil
}

// ─── Detail Query Methods ─────────────────────────────────────────────────────

// GetSessionDetail returns session detail with its observations and prompts.
func (cs *CloudStore) GetSessionDetail(project, sessionID string) (DashboardSessionRow, []DashboardObservationRow, []DashboardPromptRow, error) {
	normalizedProject, err := cs.normalizeDashboardProject(project)
	if err != nil {
		return DashboardSessionRow{}, nil, nil, err
	}
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return DashboardSessionRow{}, nil, nil, err
	}
	detail, ok := model.projectDetails[normalizedProject]
	if !ok {
		return DashboardSessionRow{}, nil, nil, fmt.Errorf("%w: %s", ErrDashboardProjectNotFound, normalizedProject)
	}
	var sess DashboardSessionRow
	found := false
	for _, s := range detail.Sessions {
		if s.SessionID == sessionID {
			sess = s
			found = true
			break
		}
	}
	if !found {
		// R5-4: return ErrDashboardSessionNotFound (not ErrDashboardProjectNotFound) when
		// the project exists but the specific session is missing.
		return DashboardSessionRow{}, nil, nil, fmt.Errorf("%w: session %s in project %s", ErrDashboardSessionNotFound, sessionID, normalizedProject)
	}
	// Collect observations and prompts for this session.
	var obs []DashboardObservationRow
	for _, o := range detail.Observations {
		if o.SessionID == sessionID {
			obs = append(obs, o)
		}
	}
	var prompts []DashboardPromptRow
	for _, p := range detail.Prompts {
		if p.SessionID == sessionID {
			prompts = append(prompts, p)
		}
	}
	return sess, obs, prompts, nil
}

// GetObservationDetail returns an observation with its parent session and related observations.
// The third parameter is syncID — the unique per-observation identifier (map key).
// Using syncID (not chunkID) is the correct lookup since one chunk can contain multiple observations.
func (cs *CloudStore) GetObservationDetail(project, sessionID, syncID string) (DashboardObservationRow, DashboardSessionRow, []DashboardObservationRow, error) {
	normalizedProject, err := cs.normalizeDashboardProject(project)
	if err != nil {
		return DashboardObservationRow{}, DashboardSessionRow{}, nil, err
	}
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return DashboardObservationRow{}, DashboardSessionRow{}, nil, err
	}
	detail, ok := model.projectDetails[normalizedProject]
	if !ok {
		return DashboardObservationRow{}, DashboardSessionRow{}, nil, fmt.Errorf("%w: %s", ErrDashboardProjectNotFound, normalizedProject)
	}
	syncID = strings.TrimSpace(syncID)
	var obs DashboardObservationRow
	found := false
	for _, o := range detail.Observations {
		if o.SyncID == syncID && o.SessionID == sessionID {
			obs = o
			found = true
			break
		}
	}
	if !found {
		// R5-4: return ErrDashboardObservationNotFound when the project exists but the observation is missing.
		return DashboardObservationRow{}, DashboardSessionRow{}, nil, fmt.Errorf("%w: observation %s/%s in project %s", ErrDashboardObservationNotFound, sessionID, syncID, normalizedProject)
	}
	var sess DashboardSessionRow
	for _, s := range detail.Sessions {
		if s.SessionID == sessionID {
			sess = s
			break
		}
	}
	var related []DashboardObservationRow
	for _, o := range detail.Observations {
		if o.SessionID == sessionID && o.SyncID != syncID {
			related = append(related, o)
		}
	}
	return obs, sess, related, nil
}

// GetPromptDetail returns a prompt with its parent session and related prompts.
// The third parameter is syncID — the unique per-prompt identifier (map key).
func (cs *CloudStore) GetPromptDetail(project, sessionID, syncID string) (DashboardPromptRow, DashboardSessionRow, []DashboardPromptRow, error) {
	normalizedProject, err := cs.normalizeDashboardProject(project)
	if err != nil {
		return DashboardPromptRow{}, DashboardSessionRow{}, nil, err
	}
	model, err := cs.loadDashboardReadModel()
	if err != nil {
		return DashboardPromptRow{}, DashboardSessionRow{}, nil, err
	}
	detail, ok := model.projectDetails[normalizedProject]
	if !ok {
		return DashboardPromptRow{}, DashboardSessionRow{}, nil, fmt.Errorf("%w: %s", ErrDashboardProjectNotFound, normalizedProject)
	}
	syncID = strings.TrimSpace(syncID)
	var prompt DashboardPromptRow
	found := false
	for _, p := range detail.Prompts {
		if p.SyncID == syncID && p.SessionID == sessionID {
			prompt = p
			found = true
			break
		}
	}
	if !found {
		// R5-4: return ErrDashboardPromptNotFound when the project exists but the prompt is missing.
		return DashboardPromptRow{}, DashboardSessionRow{}, nil, fmt.Errorf("%w: prompt %s/%s in project %s", ErrDashboardPromptNotFound, sessionID, syncID, normalizedProject)
	}
	var sess DashboardSessionRow
	for _, s := range detail.Sessions {
		if s.SessionID == sessionID {
			sess = s
			break
		}
	}
	var related []DashboardPromptRow
	for _, p := range detail.Prompts {
		if p.SessionID == sessionID && p.SyncID != syncID {
			related = append(related, p)
		}
	}
	return prompt, sess, related, nil
}
