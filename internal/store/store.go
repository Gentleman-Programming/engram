// Package store implements the persistent memory engine for Engram.
//
// It uses SQLite with FTS5 full-text search to store and retrieve
// observations from AI coding sessions. This is the core of Engram —
// everything else (HTTP server, MCP server, CLI, plugins) talks to this.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	projectpkg "github.com/Gentleman-Programming/engram/v3/internal/project"
	"github.com/Gentleman-Programming/engram/v3/internal/timeutil"
	sqlite "modernc.org/sqlite"
)

// sqliteConstraintForeignKey is the extended SQLite result code for a foreign-key
// constraint violation (SQLITE_CONSTRAINT_FOREIGNKEY = 787).
// See https://www.sqlite.org/rescode.html#constraint_foreignkey
const sqliteConstraintForeignKey = 787

const (
	maxFTSQueryBytes = 65_536

	// maxFTSShortTermQueryTerms keeps LIKE fallbacks below empirically observed
	// SQLite failures. Filtered SearchContext first failed at 990 terms, while
	// SearchPrompts first failed at 997 terms. The cap of 768 leaves at least
	// 221 terms of headroom below the observed worst path.
	maxFTSShortTermQueryTerms = 768

	// maxDefaultRelevanceTerms bounds the relevance pass of the default search.
	// The store has one connection and latency grows with every ranked term, so
	// a pasted paragraph would hold up every other caller.
	maxDefaultRelevanceTerms = 12
)

const (
	sqlitePrimaryBusy   = 5
	sqlitePrimaryLocked = 6
)

var sqliteWriteRetryBackoffs = []time.Duration{
	10 * time.Millisecond,
	25 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
	200 * time.Millisecond,
}

// Sentinel errors returned by Store operations so callers can use errors.Is.
var (
	ErrSessionNotFound             = errors.New("session not found")
	ErrSessionIDRequired           = errors.New("session id is required")
	ErrSessionAlreadyEnded         = errors.New("session has already ended")
	ErrSessionHasObservations      = errors.New("session still has observations")
	ErrSessionDeleteBlocked        = errors.New("session deletion is blocked while cloud sync enrollment is active")
	ErrObservationNotFound         = errors.New("observation not found")
	ErrPromptNotFound              = errors.New("prompt not found")
	ErrPromptInboxDeleted          = errors.New("prompt inbox identity was deleted")
	ErrProjectNotFound             = errors.New("project not found")
	ErrProjectRequired             = errors.New("project identity is required")
	ErrInvalidSessionOwnershipMode = errors.New("invalid session ownership mode")
	ErrSessionOwnershipMismatch    = errors.New("session ownership does not match write project")
	ErrProjectRescueInvalidRequest = errors.New("project rescue request is invalid")
	// ErrProjectOwnershipAmbiguous is returned when an unowned session cannot
	// adopt a write's project because it already parents records owned by a
	// different one. Guessing there would split a record from its session.
	ErrProjectOwnershipAmbiguous                = errors.New("session project ownership is ambiguous")
	ErrExpectedProjectRequired                  = errors.New("expected_project must be a valid non-empty project name")
	ErrObservationProjectMismatch               = errors.New("expected_project does not match observation owner")
	ErrObservationProjectImmutable              = errors.New("observation project cannot be reassigned")
	ErrObservationTitleRequired                 = errors.New("observation title is required")
	ErrObservationContentRequired               = errors.New("observation content is required")
	ErrObservationOperationConflict             = errors.New("observation operation id conflicts with a different payload")
	ErrObservationOperationExpired              = errors.New("observation operation id is outside the replay horizon")
	ErrObservationFindReplacePairRequired       = errors.New("find and replace must be provided together")
	ErrObservationFindReplaceContentConflict    = errors.New("find and replace cannot be combined with content")
	ErrObservationFindReplaceInputTooLarge      = errors.New("find and replace inputs exceed maximum observation length")
	ErrObservationFindReplaceResultTooLarge     = errors.New("replacement result exceeds maximum observation length")
	ErrObservationFindReplaceLegacyContentLarge = errors.New("cannot partially replace oversized legacy observation")
	ErrPromptContentRequired                    = errors.New("prompt content is required")
	ErrFTSQueryTooLarge                         = errors.New("fts query too large")
)

// Sentinel errors for relation sync apply path (Phase 2).
var (
	// ErrRelationFKMissing is returned by applyRelationUpsertTx when one or
	// both observations referenced by the relation payload do not exist locally
	// yet. The caller must write the mutation to sync_apply_deferred and ACK
	// the sequence so the cursor does not stall.
	ErrRelationFKMissing = errors.New("relation FK precondition not met: referenced observation missing")

	// ErrRelationProjectMismatch reports existing endpoints outside the relation's
	// effective project. It shares the missing-endpoint retry/rearm lifecycle.
	ErrRelationProjectMismatch = errors.New("relation FK precondition not met: referenced observation effective project mismatch")

	// ErrCrossProjectRelation is returned by JudgeRelation when the source and
	// target observations belong to different projects. The write is rejected
	// entirely; no memory_relations row is created and no sync mutation is
	// enqueued.
	ErrCrossProjectRelation = errors.New("relation rejected: source and target observations are in different projects")

	// ErrApplyDead is returned when a deferred relation payload cannot be
	// decoded or fails a hard validation. The row is written to
	// sync_apply_deferred with apply_status='dead' and is never retried
	// automatically; Phase 3 adds a republish CLI.
	ErrApplyDead = errors.New("relation apply permanently failed: payload invalid or undecodable")

	// ErrPulledSessionIdentityInvalid identifies an invalid identity after successful decoding and legacy fallback.
	ErrPulledSessionIdentityInvalid = errors.New("pulled session identity is invalid")
	// ErrPulledObservationIdentityInvalid identifies a pulled observation whose payload and mutation identities disagree.
	ErrPulledObservationIdentityInvalid = errors.New("pulled observation identity is invalid")
	// ErrPulledPromptIdentityInvalid identifies a pulled prompt delete with an unusable keyed identity.
	ErrPulledPromptIdentityInvalid = errors.New("pulled prompt identity is invalid")
	// ErrPulledSessionDirectoryInvalid identifies a pulled or imported session that
	// has no concrete directory and therefore cannot be admitted as cloud state.
	ErrPulledSessionDirectoryInvalid = errors.New("pulled session directory is invalid")
	// errPulledParentSessionMissing can arise only after a pulled observation or
	// prompt upsert proves its parent session is absent in the current transaction.
	errPulledParentSessionMissing = errors.New("pulled parent session is missing")
)

// ─── Types ───────────────────────────────────────────────────────────────────

type Session struct {
	ID                    string  `json:"id"`
	Project               string  `json:"project"`
	OwnershipMode         string  `json:"ownership_mode,omitempty"`
	Directory             string  `json:"directory"`
	StartedAt             string  `json:"started_at"`
	EndedAt               *string `json:"ended_at,omitempty"`
	Summary               *string `json:"summary,omitempty"`
	RuntimeLeaseExpiresAt *string `json:"-"`
}

// SessionProjectConflictError identifies a strict registration that would reuse
// a persisted session under another project while preserving errors.Is behavior.
type SessionProjectConflictError struct {
	SessionID        string
	OwnerProject     string
	RequestedProject string
}

func (e *SessionProjectConflictError) Error() string {
	return fmt.Sprintf("%s: session %q belongs to %q, not %q", ErrSessionOwnershipMismatch, e.SessionID, e.OwnerProject, e.RequestedProject)
}

func (e *SessionProjectConflictError) Unwrap() error { return ErrSessionOwnershipMismatch }

const (
	SessionOwnershipShared       = "shared"
	SessionOwnershipProjectOwned = "project_owned"
)

type Observation struct {
	ID        int64   `json:"id"`
	SyncID    string  `json:"sync_id"`
	SessionID string  `json:"session_id"`
	Type      string  `json:"type"`
	Title     string  `json:"title"`
	Content   string  `json:"content"`
	ToolName  *string `json:"tool_name,omitempty"`
	Project   *string `json:"project,omitempty"`
	Scope     string  `json:"scope"`
	// Org is an optional, free-text grouping axis orthogonal to Scope (#776).
	// Nil for observations saved before this field existed or without an org set.
	Org                *string `json:"org,omitempty"`
	TopicKey           *string `json:"topic_key,omitempty"`
	RevisionCount      int     `json:"revision_count"`
	DuplicateCount     int     `json:"duplicate_count"`
	LastSeenAt         *string `json:"last_seen_at,omitempty"`
	ReviewAfter        *string `json:"review_after,omitempty"`
	SupersededBySyncID *string `json:"superseded_by_sync_id,omitempty"`
	Pinned             bool    `json:"-"`
	CreatedAt          string  `json:"created_at"`
	UpdatedAt          string  `json:"updated_at"`
	DeletedAt          *string `json:"deleted_at,omitempty"`
}

const (
	ObservationStateActive      = "active"
	ObservationStateNeedsReview = "needs_review"
)

// State returns the virtual lifecycle state derived from review_after.
func (o Observation) State() string {
	return observationState(o.ReviewAfter)
}

func observationState(reviewAfterValue *string) string {
	if reviewAfterValue == nil || strings.TrimSpace(*reviewAfterValue) == "" {
		return ObservationStateActive
	}
	reviewAfter, err := parseObservationTime(*reviewAfterValue)
	if err != nil {
		return ObservationStateActive
	}
	if !reviewAfter.After(time.Now().UTC()) {
		return ObservationStateNeedsReview
	}
	return ObservationStateActive
}

// ObservationVersion is an immutable snapshot of an observation's title and
// content captured before a topic_key upsert or a content-changing mem_update
// overwrote it. Versions are numbered per observation starting at 1: the older
// the state, the lower the number.
type ObservationVersion struct {
	ID            int64  `json:"id"`
	ObservationID int64  `json:"observation_id"`
	Title         string `json:"title"`
	Content       string `json:"content"`
	Version       int    `json:"version"`
	CreatedAt     string `json:"created_at"`
}

type SearchResult struct {
	Observation
	Rank float64 `json:"rank"`
}

// SearchPreviewResult is the bounded result shape used by preview-only callers.
// Content is deliberately excluded so those callers do not hydrate full bodies.
type SearchPreviewResult struct {
	ID          int64   `json:"id"`
	SyncID      string  `json:"sync_id"`
	Type        string  `json:"type"`
	Title       string  `json:"title"`
	Preview     string  `json:"preview"`
	Truncated   bool    `json:"truncated"`
	Project     *string `json:"project,omitempty"`
	TopicKey    *string `json:"topic_key,omitempty"`
	Scope       string  `json:"scope"`
	Org         *string `json:"org,omitempty"`
	ReviewAfter *string `json:"review_after,omitempty"`
	Pinned      bool    `json:"-"`
	CreatedAt   string  `json:"created_at"`
	Rank        float64 `json:"rank"`
}

// State returns the virtual lifecycle state derived from review_after.
func (r SearchPreviewResult) State() string {
	return observationState(r.ReviewAfter)
}

type SessionSummary struct {
	ID               string  `json:"id"`
	Project          string  `json:"project"`
	StartedAt        string  `json:"started_at"`
	EndedAt          *string `json:"ended_at,omitempty"`
	Summary          *string `json:"summary,omitempty"`
	ObservationCount int     `json:"observation_count"`
}

type Stats struct {
	TotalSessions     int      `json:"total_sessions"`
	TotalObservations int      `json:"total_observations"`
	TotalPrompts      int      `json:"total_prompts"`
	Projects          []string `json:"projects"`
}

type TimelineEntry struct {
	SupersededBySyncID *string `json:"superseded_by_sync_id,omitempty"`
	ID                 int64   `json:"id"`
	SessionID          string  `json:"session_id"`
	Type               string  `json:"type"`
	Title              string  `json:"title"`
	Content            string  `json:"content"`
	ToolName           *string `json:"tool_name,omitempty"`
	Project            *string `json:"project,omitempty"`
	Scope              string  `json:"scope"`
	TopicKey           *string `json:"topic_key,omitempty"`
	RevisionCount      int     `json:"revision_count"`
	DuplicateCount     int     `json:"duplicate_count"`
	LastSeenAt         *string `json:"last_seen_at,omitempty"`
	CreatedAt          string  `json:"created_at"`
	UpdatedAt          string  `json:"updated_at"`
	DeletedAt          *string `json:"deleted_at,omitempty"`
	IsFocus            bool    `json:"is_focus"` // true for the anchor observation
}

type TimelineResult struct {
	Focus        Observation     `json:"focus"`        // The anchor observation
	Before       []TimelineEntry `json:"before"`       // Observations before the focus (chronological)
	After        []TimelineEntry `json:"after"`        // Observations after the focus (chronological)
	SessionInfo  *Session        `json:"session_info"` // Session that contains the focus observation
	TotalInRange int             `json:"total_in_range"`
}

type SearchOptions struct {
	Type      string `json:"type,omitempty"`
	Project   string `json:"project,omitempty"`
	Scope     string `json:"scope,omitempty"`
	Org       string `json:"org,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	MatchMode string `json:"match_mode,omitempty"` // "" (default: any term, full matches first) | "any" | "all"
}

type AddObservationParams struct {
	ProjectProvenance *ProjectProvenance `json:"project_provenance,omitempty"`
	SessionID         string             `json:"session_id"`
	Type              string             `json:"type"`
	Title             string             `json:"title"`
	Content           string             `json:"content"`
	ToolName          string             `json:"tool_name,omitempty"`
	Project           string             `json:"project,omitempty"`
	Scope             string             `json:"scope,omitempty"`
	TopicKey          string             `json:"topic_key,omitempty"`
	OperationID       string             `json:"operation_id,omitempty"`
	Timings           *WriteTimings      `json:"-"`
	// Org is a free-text grouping axis orthogonal to Scope (#776). Empty means unset.
	Org            string `json:"org,omitempty"`
	managedRuntime *managedRuntimeWrite
}

// WriteTimings collects one write operation's local database stages. It holds
// durations only; callers must not add request values or identifiers.
type WriteTimings struct {
	ConnectionWait time.Duration
	Transaction    time.Duration
	Commit         time.Duration
	Attempts       int
}

// AddObservationResult reports whether an observation save created a new
// logical result or returned an exact replay from the operation ledger.
type AddObservationResult struct {
	ID       int64
	Replayed bool
}

type UpdateObservationParams struct {
	Type     *string `json:"type,omitempty"`
	Title    *string `json:"title,omitempty"`
	Content  *string `json:"content,omitempty"`
	Find     *string `json:"find,omitempty"`
	Replace  *string `json:"replace,omitempty"`
	Project  *string `json:"project,omitempty"`
	Scope    *string `json:"scope,omitempty"`
	TopicKey *string `json:"topic_key,omitempty"`
}

type Prompt struct {
	SourceInboxID string `json:"source_inbox_id,omitempty"`
	ID            int64  `json:"id"`
	SyncID        string `json:"sync_id"`
	SessionID     string `json:"session_id"`
	Content       string `json:"content"`
	Project       string `json:"project,omitempty"`
	CreatedAt     string `json:"created_at"`
}

type AddPromptParams struct {
	ProjectProvenance *ProjectProvenance `json:"project_provenance,omitempty"`
	SessionID         string             `json:"session_id"`
	Content           string             `json:"content"`
	Project           string             `json:"project,omitempty"`
	SourceInboxID     string             `json:"source_inbox_id,omitempty"`
}

// TruncationMetadata describes storage content processing after private-tag redaction.
type TruncationMetadata struct {
	OriginalBytes int  `json:"original_bytes"`
	LimitBytes    int  `json:"limit_bytes"`
	Truncated     bool `json:"truncated"`
}

const (
	DefaultSyncTargetKey = "cloud"
	LocalChunkTargetKey  = "local"

	// SyncInboxTargetKey is the reserved sync target of the cloud inbox. It owns
	// its own sync_state row and never represents an enrollable project.
	SyncInboxTargetKey = "cloud:inbox"

	// ReservedInboxProjectName is the project name the cloud inbox owns. Enrolling
	// it is rejected because its cloud:<project> target key would collide with
	// SyncInboxTargetKey.
	ReservedInboxProjectName = "inbox"

	SyncLifecycleIdle     = "idle"
	SyncLifecyclePending  = "pending"
	SyncLifecycleRunning  = "running"
	SyncLifecycleHealthy  = "healthy"
	SyncLifecycleDegraded = "degraded"

	// SyncLifecycleInbox is the fixed lifecycle of the reserved cloud inbox
	// target. Lifecycle setters and refresh helpers must never transition it.
	SyncLifecycleInbox = "inbox"

	SyncEntitySession     = "session"
	SyncEntityObservation = "observation"
	SyncEntityPrompt      = "prompt"
	SyncEntityRelation    = "relation"
	// SyncEntityProject marks project-level delete tombstones. It is never an
	// upsert payload entity: sync_mutations only journals session, observation,
	// and prompt rows, so a project tombstone carries delete evidence for a
	// whole project rather than a transportable row.
	SyncEntityProject = "project"

	SyncOpUpsert = "upsert"
	SyncOpDelete = "delete"

	SyncSourceLocal  = "local"
	SyncSourceRemote = "remote"

	SyncSessionIdentityInvalidReasonCode     = "sync_session_identity_invalid"
	SyncObservationIdentityInvalidReasonCode = "sync_observation_identity_invalid"
	SyncPromptIdentityInvalidReasonCode      = "sync_prompt_identity_invalid"
	SyncParentSessionMissingReasonCode       = "pulled_parent_session_missing"

	// relationDeferredOuterProjectAuthoritativeReasonCode records that a deferred
	// relation carried a non-blank outer mutation project. Unmarked legacy rows
	// retain payload-scoped replay semantics while this marker preserves #1200's
	// project-scoped endpoint validation for newly deferred authoritative mutations.
	relationDeferredOuterProjectAuthoritativeReasonCode = "relation_outer_project_authoritative"

	// Decay defaults — months added to now() to compute review_after on new inserts.
	// expires_at is NULL for all types in Phase 1.
	decayDecisionMonths   = 6
	decayPolicyMonths     = 12
	decayPreferenceMonths = 3

	// Observation FTS reranking preserves the raw BM25 projection and applies
	// bounded multiplicative boosts only to its SQL ordering.
	searchFTSTitleWeight            = 5.0
	searchFTSContentWeight          = 1.0
	searchFTSTopicKeyWeight         = 3.0
	searchPinnedBoost               = 0.10
	searchRecencyBoost              = 0.06
	searchRecencyHalfScoreDays      = 30.0
	searchStabilityBoost            = 0.04
	searchStabilityDiminishingScale = 4.0
)

// decayReviewAfterMonths maps observation type → month offset for review_after.
// These are initial review prompts, not expiration deadlines. Unmapped types
// receive no default; existing rows are not backfilled.
var decayReviewAfterMonths = map[string]int{
	"decision":     decayDecisionMonths,
	"policy":       decayPolicyMonths,
	"preference":   decayPreferenceMonths,
	"config":       decayPreferenceMonths,
	"discovery":    decayDecisionMonths,
	"pattern":      decayDecisionMonths,
	"architecture": decayPolicyMonths,
	"bugfix":       decayPolicyMonths,
}

// Legacy sync payloads without review_after retain their original derivation
// contract. New local defaults must not reinterpret imported historical records.
var legacySyncReviewAfterMonths = map[string]int{
	"decision":   decayDecisionMonths,
	"policy":     decayPolicyMonths,
	"preference": decayPreferenceMonths,
}

const observationSelectColumns = `id, ifnull(sync_id, '') as sync_id, session_id, type, title, content, tool_name, project,
	       scope, org, topic_key, revision_count, duplicate_count, last_seen_at, review_after, pinned, created_at, updated_at, deleted_at, superseded_by_sync_id`

type SyncState struct {
	TargetKey           string  `json:"target_key"`
	Lifecycle           string  `json:"lifecycle"`
	LastEnqueuedSeq     int64   `json:"last_enqueued_seq"`
	LastAckedSeq        int64   `json:"last_acked_seq"`
	LastPulledSeq       int64   `json:"last_pulled_seq"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
	BackoffUntil        *string `json:"backoff_until,omitempty"`
	LeaseOwner          *string `json:"lease_owner,omitempty"`
	LeaseUntil          *string `json:"lease_until,omitempty"`
	ReasonCode          *string `json:"reason_code,omitempty"`
	ReasonMessage       *string `json:"reason_message,omitempty"`
	LastError           *string `json:"last_error,omitempty"`
	LastSuccessAt       *string `json:"last_success_at,omitempty"`
	UpdatedAt           string  `json:"updated_at"`
}

// CloudSyncSummary is the aggregate local cloud state shown when no project is selected.
type CloudSyncSummary struct {
	LastSuccessAt    string
	PendingMutations int64
	LastError        string
	ReasonCode       string
}

type SyncMutation struct {
	Seq                 int64   `json:"seq"`
	TargetKey           string  `json:"target_key"`
	Entity              string  `json:"entity"`
	EntityKey           string  `json:"entity_key"`
	Op                  string  `json:"op"`
	Payload             string  `json:"payload"`
	Source              string  `json:"source"`
	Project             string  `json:"project"`
	OccurredAt          string  `json:"occurred_at"`
	AckedAt             *string `json:"acked_at,omitempty"`
	Disposition         string  `json:"disposition"`
	DispositionReason   string  `json:"disposition_reason,omitempty"`
	DispositionEvidence string  `json:"disposition_evidence,omitempty"`
	DispositionAt       *string `json:"disposition_at,omitempty"`
}

const (
	SyncMutationDispositionPending     = "pending"
	SyncMutationDispositionQuarantined = "quarantined"
	SyncMutationDispositionSuperseded  = "superseded"
	SyncMutationDispositionDiscarded   = "discarded"

	SyncMutationSupersededReasonLocalEntityDeleted = "local_entity_deleted"
)

// SyncMutationQuarantineAction records one deterministic local quarantine.
type SyncMutationQuarantineAction struct {
	Seq        int64  `json:"seq"`
	Project    string `json:"project"`
	Entity     string `json:"entity"`
	EntityKey  string `json:"entity_key"`
	Op         string `json:"op"`
	ReasonCode string `json:"reason_code"`
	Message    string `json:"message"`
	Evidence   string `json:"evidence"`
}

// SyncMutationQuarantineReport is the explicit local recovery result.
type SyncMutationQuarantineReport struct {
	Project string                         `json:"project,omitempty"`
	Applied bool                           `json:"applied"`
	Actions []SyncMutationQuarantineAction `json:"actions"`
}

// SyncMutationSupersedeAction records a local journal row retired because a
// tombstone or deleted source row proves that its prior upsert is obsolete.
type SyncMutationSupersedeAction struct {
	Seq        int64  `json:"seq"`
	Project    string `json:"project"`
	Entity     string `json:"entity"`
	EntityKey  string `json:"entity_key"`
	Op         string `json:"op"`
	ReasonCode string `json:"reason_code"`
	Evidence   string `json:"evidence"`
}

// SyncMutationSupersedeReport is the explicit, non-acknowledging local
// recovery result for stale pending upserts.
type SyncMutationSupersedeReport struct {
	Project string                        `json:"project,omitempty"`
	Applied bool                          `json:"applied"`
	Actions []SyncMutationSupersedeAction `json:"actions"`
}

// ForeignSyncTargetCleanupAction records one foreign target cleanup classification.
type ForeignSyncTargetCleanupAction struct {
	TargetKey           string `json:"target_key"`
	RetargetedMutations int64  `json:"retargeted_mutations"`
	RetainedMutations   int64  `json:"retained_mutations"`
	StateRemoved        bool   `json:"state_removed"`
}

// ForeignSyncTargetCleanupReport is the result of planning or applying closed
// sync-target cleanup. Planning returns the same actions without mutating data.
type ForeignSyncTargetCleanupReport struct {
	Applied bool                             `json:"applied"`
	Actions []ForeignSyncTargetCleanupAction `json:"actions"`
}

type PendingSyncMutationProjectCount struct {
	Project string `json:"project"`
	Count   int64  `json:"count"`
}

const (
	UpgradeStagePlanned           = "planned"
	UpgradeStageDoctorReady       = "doctor_ready"
	UpgradeStageDoctorBlocked     = "doctor_blocked"
	UpgradeStageRepairApplied     = "repair_applied"
	UpgradeStageBootstrapEnrolled = "bootstrap_enrolled"
	UpgradeStageBootstrapPushed   = "bootstrap_pushed"
	UpgradeStageBootstrapVerified = "bootstrap_verified"
	UpgradeStageRolledBack        = "rolled_back"

	UpgradeRepairClassNone       = "none"
	UpgradeRepairClassReady      = "ready"
	UpgradeRepairClassRepairable = "repairable"
	UpgradeRepairClassBlocked    = "blocked"
	UpgradeRepairClassPolicy     = "policy"
)

type CloudUpgradeSnapshot struct {
	Captured        bool `json:"captured"`
	ProjectEnrolled bool `json:"project_enrolled"`
}

type CloudUpgradeState struct {
	Project          string               `json:"project"`
	Stage            string               `json:"stage"`
	RepairClass      string               `json:"repair_class"`
	Snapshot         CloudUpgradeSnapshot `json:"snapshot"`
	LastErrorCode    string               `json:"last_error_code,omitempty"`
	LastErrorMessage string               `json:"last_error_message,omitempty"`
	FindingsJSON     string               `json:"findings_json,omitempty"`
	AppliedActions   string               `json:"applied_actions,omitempty"`
	UpdatedAt        string               `json:"updated_at"`
}

type CloudUpgradeRepairReport struct {
	Class         string `json:"class"`
	ReasonCode    string `json:"reason_code"`
	Message       string `json:"message"`
	PlannedAction string `json:"planned_action,omitempty"`
	Applied       bool   `json:"applied"`
}

type CloudUpgradeLegacyMutationFinding struct {
	Seq        int64  `json:"seq"`
	Entity     string `json:"entity"`
	Op         string `json:"op"`
	ReasonCode string `json:"reason_code"`
	Message    string `json:"message"`
	Repairable bool   `json:"repairable"`
	RepairHint string `json:"repair_hint,omitempty"`
	EntityKey  string `json:"entity_key,omitempty"`
	TargetKey  string `json:"target_key,omitempty"`
	Project    string `json:"project,omitempty"`
}

type CloudUpgradeLegacyMutationReport struct {
	Project         string                              `json:"project"`
	RepairableCount int                                 `json:"repairable_count"`
	BlockedCount    int                                 `json:"blocked_count"`
	Findings        []CloudUpgradeLegacyMutationFinding `json:"findings,omitempty"`
}

const (
	UpgradeReasonRepairableLegacyMutationPayload = "upgrade_repairable_legacy_mutation_payload"
	UpgradeReasonBlockedLegacyMutationManual     = "upgrade_blocked_legacy_mutation_manual"
)

// EnrolledProject represents a project enrolled for cloud sync.
type EnrolledProject struct {
	Project    string `json:"project"`
	EnrolledAt string `json:"enrolled_at"`
}

type syncSessionPayload struct {
	ID            string  `json:"id"`
	Project       string  `json:"project"`
	OwnershipMode string  `json:"ownership_mode,omitempty"`
	Directory     string  `json:"directory,omitempty"`
	StartedAt     string  `json:"started_at,omitempty"`
	EndedAt       *string `json:"ended_at,omitempty"`
	Summary       *string `json:"summary,omitempty"`
	Deleted       bool    `json:"deleted,omitempty"`
	DeletedAt     *string `json:"deleted_at,omitempty"`
	HardDelete    bool    `json:"hard_delete,omitempty"`
}

type syncObservationPayload struct {
	SyncID         string  `json:"sync_id"`
	SessionID      string  `json:"session_id"`
	Type           string  `json:"type"`
	Title          string  `json:"title"`
	Content        string  `json:"content"`
	ToolName       *string `json:"tool_name,omitempty"`
	Project        *string `json:"project,omitempty"`
	Scope          string  `json:"scope"`
	Org            *string `json:"org,omitempty"`
	TopicKey       *string `json:"topic_key,omitempty"`
	RevisionCount  int     `json:"revision_count"`
	DuplicateCount int     `json:"duplicate_count"`
	LastSeenAt     *string `json:"last_seen_at,omitempty"`
	// Raw JSON distinguishes an absent legacy field from an explicit null reset.
	ReviewAfter        json.RawMessage `json:"review_after,omitempty"`
	SupersededBySyncID *string         `json:"superseded_by_sync_id,omitempty"`
	CreatedAt          string          `json:"created_at,omitempty"`
	UpdatedAt          string          `json:"updated_at,omitempty"`
	Deleted            bool            `json:"deleted,omitempty"`
	DeletedAt          *string         `json:"deleted_at,omitempty"`
	HardDelete         bool            `json:"hard_delete,omitempty"`
}

type syncPromptPayload struct {
	SourceInboxID string  `json:"source_inbox_id,omitempty"`
	SyncID        string  `json:"sync_id"`
	SessionID     string  `json:"session_id"`
	Content       string  `json:"content"`
	Project       *string `json:"project,omitempty"`
	CreatedAt     string  `json:"created_at,omitempty"`
	Deleted       bool    `json:"deleted,omitempty"`
	DeletedAt     *string `json:"deleted_at,omitempty"`
	HardDelete    bool    `json:"hard_delete,omitempty"`
}

// syncRelationPayload is the wire format for a memory_relations row sent over
// the sync_mutations / cloud_mutations rails (entity = 'relation', op = 'upsert').
//
// Phase 2 design §1: 13-field subset of the 17-column memory_relations row.
// Excluded: id (local autoincrement, not portable), superseded_at,
// superseded_by_relation_id (Phase 3 supersede chain).
// omitempty matches the style of syncSessionPayload / syncObservationPayload.
type syncRelationPayload struct {
	SyncID         string   `json:"sync_id"`
	SourceID       string   `json:"source_id"`
	TargetID       string   `json:"target_id"`
	Relation       string   `json:"relation"`
	Reason         *string  `json:"reason,omitempty"`
	Evidence       *string  `json:"evidence,omitempty"`
	Confidence     *float64 `json:"confidence,omitempty"`
	JudgmentStatus string   `json:"judgment_status"`
	MarkedByActor  *string  `json:"marked_by_actor,omitempty"`
	MarkedByKind   *string  `json:"marked_by_kind,omitempty"`
	MarkedByModel  *string  `json:"marked_by_model,omitempty"`
	SessionID      *string  `json:"session_id,omitempty"`
	Project        string   `json:"project"`
	CreatedAt      string   `json:"created_at"`
	UpdatedAt      string   `json:"updated_at"`
}

const (
	legacyExportVersion  = "0.1.0"
	currentExportVersion = "0.2.0"
)

// BackupRelation is the lossless direct-backup representation of a
// memory_relations row. Relation IDs are local SQLite keys, so supersession is
// represented by the referenced relation's portable sync ID instead.
type BackupRelation struct {
	SyncID                     string   `json:"sync_id"`
	SourceID                   string   `json:"source_id"`
	TargetID                   string   `json:"target_id"`
	Relation                   string   `json:"relation"`
	Reason                     *string  `json:"reason,omitempty"`
	Evidence                   *string  `json:"evidence,omitempty"`
	Confidence                 *float64 `json:"confidence,omitempty"`
	JudgmentStatus             string   `json:"judgment_status"`
	MarkedByActor              *string  `json:"marked_by_actor,omitempty"`
	MarkedByKind               *string  `json:"marked_by_kind,omitempty"`
	MarkedByModel              *string  `json:"marked_by_model,omitempty"`
	SessionID                  *string  `json:"session_id,omitempty"`
	SupersededAt               *string  `json:"superseded_at,omitempty"`
	SupersededByRelationSyncID *string  `json:"superseded_by_relation_sync_id,omitempty"`
	CreatedAt                  string   `json:"created_at"`
	UpdatedAt                  string   `json:"updated_at"`
}

// backupObservation is deliberately separate from Observation's shared sync
// representation: direct backups preserve local pinned state while sync JSON
// continues to omit it.
type backupObservation struct {
	Observation
	Pinned bool `json:"pinned"`
}

// ExportData is the full serializable direct-backup dump of the engram database.
type PromptTombstone struct {
	SyncID        string  `json:"sync_id"`
	SessionID     string  `json:"session_id"`
	Project       *string `json:"project,omitempty"`
	SourceInboxID string  `json:"source_inbox_id,omitempty"`
	DeletedAt     string  `json:"deleted_at"`
}

type ExportData struct {
	PromptTombstones []PromptTombstone `json:"prompt_tombstones,omitempty"`
	Version          string            `json:"version"`
	ExportedAt       string            `json:"exported_at"`
	Sessions         []Session         `json:"sessions"`
	Observations     []Observation     `json:"observations"`
	Prompts          []Prompt          `json:"prompts"`
	Relations        []BackupRelation  `json:"relations,omitempty"`
}

// MarshalJSON projects observations through the backup-only form so direct
// exports include pinned state without changing Observation's sync JSON tag.
func (d ExportData) MarshalJSON() ([]byte, error) {
	observations := make([]backupObservation, len(d.Observations))
	for i, observation := range d.Observations {
		observations[i] = backupObservation{Observation: observation, Pinned: observation.Pinned}
	}
	return json.Marshal(struct {
		Version          string              `json:"version"`
		ExportedAt       string              `json:"exported_at"`
		Sessions         []Session           `json:"sessions"`
		Observations     []backupObservation `json:"observations"`
		Prompts          []Prompt            `json:"prompts"`
		Relations        []BackupRelation    `json:"relations,omitempty"`
		PromptTombstones []PromptTombstone   `json:"prompt_tombstones,omitempty"`
	}{
		Version: d.Version, ExportedAt: d.ExportedAt, Sessions: d.Sessions,
		Observations: observations, Prompts: d.Prompts, Relations: d.Relations, PromptTombstones: d.PromptTombstones,
	})
}

// exportedSessionDirectory is an import-only auxiliary projection used by
// ExportData.UnmarshalJSON to decode each session's directory through a raw
// JSON value. Session's plain `json:"directory"` string tag silently folds a
// JSON null into "", so the snapshot decode inspects the raw token first: an
// absent directory key stays missing (blank directory, accepted), a present
// JSON string is preserved exactly (blank and whitespace included), and JSON
// null or any non-string token is rejected with an error naming the offending
// session. This admission rule is separate from the pulled-chunk validator
// (validatePulledSessionDirectoryLocal), which governs a different payload.
type exportedSessionDirectory struct {
	ID        string          `json:"id"`
	Directory json.RawMessage `json:"directory"`
}

// UnmarshalJSON accepts both the current backup projection and legacy 0.1.0
// exports, where pinned and relations are absent and therefore retain defaults.
//
// Directory admission is part of the decode: an absent directory key is treated
// as missing (blank directory, accepted), a present JSON string is preserved
// exactly (blank and whitespace included), and JSON null or any non-string
// token fails the whole unmarshal with an error naming the offending session.
func (d *ExportData) UnmarshalJSON(data []byte) error {
	var decoded struct {
		Version          string              `json:"version"`
		ExportedAt       string              `json:"exported_at"`
		Sessions         []json.RawMessage   `json:"sessions"`
		Observations     []backupObservation `json:"observations"`
		Prompts          []Prompt            `json:"prompts"`
		Relations        []BackupRelation    `json:"relations"`
		PromptTombstones []PromptTombstone   `json:"prompt_tombstones"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var sessions []Session
	if decoded.Sessions != nil {
		sessions = make([]Session, len(decoded.Sessions))
	}
	for i, rawSession := range decoded.Sessions {
		var directory exportedSessionDirectory
		if err := json.Unmarshal(rawSession, &directory); err != nil {
			return err
		}
		if raw := directory.Directory; raw != nil {
			var value *string
			if err := json.Unmarshal(raw, &value); err != nil || value == nil {
				return fmt.Errorf("import session %q: directory must be a JSON string", directory.ID)
			}
		}
		if err := json.Unmarshal(rawSession, &sessions[i]); err != nil {
			return err
		}
	}
	observations := make([]Observation, len(decoded.Observations))
	for i, observation := range decoded.Observations {
		observation.Observation.Pinned = observation.Pinned
		observations[i] = observation.Observation
	}
	*d = ExportData{
		Version: decoded.Version, ExportedAt: decoded.ExportedAt, Sessions: sessions,
		Observations: observations, Prompts: decoded.Prompts, Relations: decoded.Relations, PromptTombstones: decoded.PromptTombstones,
	}
	return nil
}

// ─── Config ──────────────────────────────────────────────────────────────────

type Config struct {
	DataDir              string
	MaxObservationLength int
	MaxContextResults    int
	MaxSearchResults     int
	DedupeWindow         time.Duration
}

func DefaultConfig() (Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Config{}, fmt.Errorf("engram: determine home directory: %w", err)
	}
	return Config{
		DataDir:              filepath.Join(home, ".engram"),
		MaxObservationLength: 50000,
		MaxContextResults:    20,
		MaxSearchResults:     20,
		DedupeWindow:         15 * time.Minute,
	}, nil
}

// FallbackConfig returns a Config with the given DataDir and default values.
// Use this when DefaultConfig fails and you have resolved the home directory
// through alternative means.
func FallbackConfig(dataDir string) Config {
	return Config{
		DataDir:              dataDir,
		MaxObservationLength: 50000,
		MaxContextResults:    20,
		MaxSearchResults:     20,
		DedupeWindow:         15 * time.Minute,
	}
}

// MaxObservationLength returns the configured maximum content length for observations.
func (s *Store) MaxObservationLength() int {
	return s.cfg.MaxObservationLength
}

// DataDir returns the directory containing the store database and cloud.json.
func (s *Store) DataDir() string {
	return s.cfg.DataDir
}

// ─── Store ───────────────────────────────────────────────────────────────────

type Store struct {
	contextHistoryNow       func() time.Time // Optional per-store clock for deterministic calendar tests.
	contextHistoryAfterRead func(string)     // Optional per-store barrier for snapshot regression tests.
	compatibilityClosed     atomic.Bool
	compatibilityReady      bool
	compatibilityRuntimeID  string
	db                      *sql.DB
	cfg                     Config
	instanceID              string
	generation              *databaseGeneration
	hooks                   storeHooks
	readinessDB             *sql.DB

	repairMu        sync.Mutex
	repairDone      bool
	repairInFlight  *enrolledProjectRepair
	repairOperation func() error // test seam; production uses repairEnrolledProjectSyncMutations.
}

// InstanceID returns this store's stable local-server identity.
func (s *Store) InstanceID() string { return s.instanceID }

type enrolledProjectRepair struct {
	done chan struct{}
	err  error
}

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

type queryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

type rowScanner interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close() error
}

type sqlRowScanner struct {
	rows *sql.Rows
}

func (r sqlRowScanner) Next() bool {
	return r.rows.Next()
}

func (r sqlRowScanner) Scan(dest ...any) error {
	return r.rows.Scan(dest...)
}

func (r sqlRowScanner) Err() error {
	return r.rows.Err()
}

func (r sqlRowScanner) Close() error {
	return r.rows.Close()
}

func closeRowsWithError(rows rowScanner, err error) error {
	if closeErr := rows.Close(); closeErr != nil {
		return errors.Join(err, closeErr)
	}
	return err
}

type storeHooks struct {
	exec           func(db execer, query string, args ...any) (sql.Result, error)
	query          func(db queryer, query string, args ...any) (*sql.Rows, error)
	queryIt        func(db queryer, query string, args ...any) (rowScanner, error)
	queryItContext func(ctx context.Context, db *sql.DB, query string, args ...any) (rowScanner, error)
	beginTx        func(db *sql.DB) (*sql.Tx, error)
	commit         func(tx *sql.Tx) error
}

func defaultStoreHooks() storeHooks {
	return storeHooks{
		exec: func(db execer, query string, args ...any) (sql.Result, error) {
			return db.Exec(query, args...)
		},
		query: func(db queryer, query string, args ...any) (*sql.Rows, error) {
			return db.Query(query, args...)
		},
		queryIt: func(db queryer, query string, args ...any) (rowScanner, error) {
			rows, err := db.Query(query, args...)
			if err != nil {
				return nil, err
			}
			return sqlRowScanner{rows: rows}, nil
		},
		queryItContext: func(ctx context.Context, db *sql.DB, query string, args ...any) (rowScanner, error) {
			rows, err := db.QueryContext(ctx, query, args...)
			if err != nil {
				return nil, err
			}
			return sqlRowScanner{rows: rows}, nil
		},
		beginTx: func(db *sql.DB) (*sql.Tx, error) {
			return db.Begin()
		},
		commit: func(tx *sql.Tx) error {
			return tx.Commit()
		},
	}
}

// DB returns the underlying *sql.DB. Intended for test helpers and integration
// tests that need to inject raw rows (e.g. legacy data with non-normalized
// project names) without going through the Store's public API.
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) execHook(db execer, query string, args ...any) (sql.Result, error) {
	if s.hooks.exec != nil {
		return s.hooks.exec(db, query, args...)
	}
	return db.Exec(query, args...)
}

func (s *Store) queryHook(db queryer, query string, args ...any) (*sql.Rows, error) {
	if s.hooks.query != nil {
		return s.hooks.query(db, query, args...)
	}
	return db.Query(query, args...)
}

func (s *Store) queryItHook(db queryer, query string, args ...any) (rowScanner, error) {
	if s.hooks.queryIt != nil {
		return s.hooks.queryIt(db, query, args...)
	}
	rows, err := s.queryHook(db, query, args...)
	if err != nil {
		return nil, err
	}
	return sqlRowScanner{rows: rows}, nil
}

func (s *Store) queryItContextHook(ctx context.Context, query string, args ...any) (rowScanner, error) {
	if s.hooks.queryItContext != nil {
		return s.hooks.queryItContext(ctx, s.db, query, args...)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return sqlRowScanner{rows: rows}, nil
}

func (s *Store) beginTxHook() (*sql.Tx, error) {
	if s.hooks.beginTx != nil {
		return s.hooks.beginTx(s.db)
	}
	return s.db.Begin()
}

func (s *Store) commitHook(tx *sql.Tx) error {
	if s.hooks.commit != nil {
		return s.hooks.commit(tx)
	}
	return tx.Commit()
}

func New(cfg Config) (*Store, error) {
	return newStore(cfg)
}

// NewWithContext opts into cancellable startup lock acquisition. Both startup
// locks are acquired before identity publication or opening SQLite. Construction
// remains synchronous; cancellation never leaves live store work behind.
// New preserves the existing shared/default startup ordering and lock lifetime.
func NewWithContext(ctx context.Context, cfg Config) (*Store, error) {
	return newStoreWithStartupContext(ctx, cfg, true)
}

// NewWithStartupContext allows cancellation of startup waits while preserving
// the shared store's lock order. Migrations already in progress finish synchronously.
func NewWithStartupContext(ctx context.Context, cfg Config) (*Store, error) {
	return newStoreWithStartupContext(ctx, cfg, false)
}

// newWithoutRepair is retained as a test helper alias for New.
func newWithoutRepair(cfg Config) (*Store, error) {
	return newStore(cfg)
}

func newStore(cfg Config) (*Store, error) {
	return newStoreWithStartupContext(context.Background(), cfg, false)
}

func newStoreWithStartupContext(ctx context.Context, cfg Config, ownedStartup bool) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	trace := startupTraceFrom(ctx)
	trace.Mark("data-directory")
	if err := ValidateDataDirectory(cfg.DataDir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0755); err != nil {
		return nil, fmt.Errorf("engram: create data dir: %w", err)
	}
	var instanceID string
	var err error
	trace.Mark("identity")
	if ownedStartup {
		unlockInstance, lockErr := acquireMigrationLockContext(ctx, filepath.Join(cfg.DataDir, ".instance-id.lock"))
		if lockErr != nil {
			return nil, fmt.Errorf("engram: acquire instance identity lock: %w", lockErr)
		}
		defer unlockInstance()
		unlockMigration, lockErr := acquireMigrationLockContext(ctx, filepath.Join(cfg.DataDir, ".migrate.lock"))
		if lockErr != nil {
			return nil, fmt.Errorf("engram: acquire migration lock: %w", lockErr)
		}
		defer unlockMigration()
		instanceID, err = ensureInstanceIDLocked(ctx, cfg.DataDir)
	} else {
		instanceID, err = EnsureInstanceIDContext(ctx, cfg.DataDir)
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	trace.Mark("database-file")
	dbPath := filepath.Join(cfg.DataDir, "engram.db")
	if err := ensureDatabaseFile(dbPath); err != nil {
		return nil, fmt.Errorf("engram: create database file: %w", err)
	}
	trace.Mark("database-generation")
	generation, err := newDatabaseGeneration(dbPath)
	if err != nil {
		return nil, fmt.Errorf("engram: capture database generation: %w", err)
	}
	trace.Mark("sqlite-open")
	db, err := openDB(dbPath, generation)
	if err != nil {
		return nil, fmt.Errorf("engram: open database: %w", err)
	}
	db.SetMaxOpenConns(1)
	succeeded := false
	defer func() {
		if !succeeded {
			_ = db.Close()
		}
	}()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	trace.Mark("sqlite-prime")
	if err := primeConnection(ctx, db); err != nil {
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	readinessDB, err := openGenerationDB(readinessDSN(dbPath), generation, true)
	if err != nil {
		return nil, fmt.Errorf("engram: create readiness pool: %w", err)
	}
	readinessDB.SetMaxOpenConns(1)
	defer func() {
		if !succeeded {
			_ = readinessDB.Close()
		}
	}()
	s := &Store{db: db, cfg: cfg, instanceID: instanceID, generation: generation, readinessDB: readinessDB, hooks: defaultStoreHooks()}
	trace.Mark("startup-migrations")
	err = s.runStartupMigrations(ctx, ownedStartup)
	if err != nil {
		return nil, err
	}

	if s.compatibilityReady {
		var runtimeID [16]byte
		if _, err := rand.Read(runtimeID[:]); err != nil {
			return nil, fmt.Errorf("engram: runtime identity: %w", err)
		}
		s.compatibilityRuntimeID = hex.EncodeToString(runtimeID[:])
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	succeeded = true
	trace.Mark("store-ready")
	return s, nil
}

func (s *Store) Close() error {
	s.compatibilityClosed.Store(true)
	if s.readinessDB != nil {
		return errors.Join(s.readinessDB.Close(), s.db.Close())
	}
	return s.db.Close()
}

// ─── Migrations ──────────────────────────────────────────────────────────────

const sqliteBusyTimeout = "busy_timeout(5000)"

// storeDSN builds the modernc.org/sqlite DSN for dbPath with the session
// pragmas encoded as _pragma query parameters. The driver applies these to
// every physical connection it opens, including replacement pool connections.
//
// _txlock=immediate ensures modernc.org/sqlite begins transactions with
// BEGIN IMMEDIATE instead of BEGIN DEFERRED. Under concurrent agent workloads
// performing read-then-write operations, BEGIN DEFERRED can result in
// SQLITE_BUSY_SNAPSHOT (code 517) aborting the transaction before busy_timeout
// can serialize writes. BEGIN IMMEDIATE acquires the write lock at the start of
// the transaction, allowing SQLite to queue concurrent writers gracefully.
func storeDSN(dbPath string) string {
	q := url.Values{}
	q.Set("_txlock", "immediate")
	for _, p := range []string{
		sqliteBusyTimeout,
		"journal_mode(WAL)",
		// Leave room for SQLite's default 1,000-frame checkpoint interval
		// at the largest page size. SQLite applies the limit on safe reuse
		// or final close, so active readers can still retain pending frames.
		"journal_size_limit(67108864)",
		"synchronous(NORMAL)",
		"foreign_keys(1)",
	} {
		q.Add("_pragma", p)
	}
	if filepath.Separator == '/' {
		return (&url.URL{Scheme: "file", Path: dbPath}).String() + "?" + q.Encode()
	}
	return dbPath + "?" + q.Encode()
}

var walSwitchRetryBackoffs = []time.Duration{
	10 * time.Millisecond,
	25 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
	200 * time.Millisecond,
}

// primeConnection opens the first physical connection with a bounded retry
// while concurrent cold starts race the rollback-journal-to-WAL conversion.
func primeConnection(ctx context.Context, db *sql.DB) error {
	var conn *sql.Conn
	var lastErr error
	trace := startupTraceFrom(ctx)
	for attempt := 0; attempt <= len(walSwitchRetryBackoffs); attempt++ {
		conn, lastErr = db.Conn(ctx)
		if lastErr == nil {
			break
		}
		trace.markSQLiteLock("sqlite-prime-lock-result", lastErr)
		if !isRetryableSQLiteLockError(lastErr) || attempt == len(walSwitchRetryBackoffs) {
			return fmt.Errorf("engram: open initial connection: %w", lastErr)
		}
		timer := time.NewTimer(walSwitchRetryBackoffs[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	defer conn.Close()

	return conn.Raw(func(driverConn any) error {
		fc, ok := driverConn.(sqlite.FileControl)
		if !ok {
			return fmt.Errorf("engram: driver connection %T does not implement sqlite.FileControl", driverConn)
		}
		mode, err := fc.FileControlPersistWAL("main", 1)
		if err != nil {
			return fmt.Errorf("engram: enable persistent WAL: %w", err)
		}
		if mode != 1 {
			return fmt.Errorf("engram: persistent WAL not active (file control returned mode %d)", mode)
		}
		return nil
	})
}

const schemaVersion = 1

var migrateRunCount atomic.Int64
var acquireStartupMigrationLock = acquireMigrationLockOnContention

// runStartupMigrations serializes migrations and the every-open repair. It
// never writes a database with a schema version newer than this binary.
func (s *Store) runStartupMigrations(ctx context.Context, startupLockHeld bool) error {
	return s.generation.withStartupChecks(func() error {
		current, err := s.readUserVersion()
		if err != nil {
			return fmt.Errorf("engram: read user_version: %w", err)
		}
		if isFutureSchemaVersion(current) {
			return nil
		}
		var checked *observationNormalizationCheck
		if !startupLockHeld {
			var onContention func()
			if current == schemaVersion {
				onContention = func() {
					checked = s.checkObservationNormalization(ctx)
					if checked != nil {
						startupTraceFrom(ctx).Mark("observation-normalization-checked")
					}
				}
			}
			unlock, err := acquireStartupMigrationLock(ctx, filepath.Join(s.cfg.DataDir, ".migrate.lock"), onContention)
			if checked != nil {
				defer func(conn *sql.Conn) { _ = conn.Close() }(checked.conn)
			}
			if err != nil {
				return fmt.Errorf("engram: acquire migration lock: %w", err)
			}
			defer unlock()
		}
		if err := s.generation.check(); err != nil {
			return fmt.Errorf("engram: check database generation after migration lock: %w", err)
		}

		// Re-read under the lock before deciding whether any startup write is safe:
		// another process may have migrated this database, or a newer binary may
		// have replaced it, while this process waited for the lock.
		current, err = s.readUserVersion()
		if err != nil {
			return fmt.Errorf("engram: re-read user_version: %w", err)
		}
		if isFutureSchemaVersion(current) {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		needsVersionStamp := current < schemaVersion
		if needsVersionStamp {
			migrateRunCount.Add(1)
			checked = nil
		}
		trace := startupTraceFrom(ctx)
		trace.Mark("migration-work")
		if err := s.migrateWithObservationCheck(ctx, checked); err != nil {
			trace.markSQLiteLock("sqlite-migration-lock-result", err)
			return fmt.Errorf("engram: migration: %w", err)
		}
		trace.Mark("migration-work-complete")
		if needsVersionStamp {
			if err := s.setUserVersion(schemaVersion); err != nil {
				return fmt.Errorf("engram: set user_version: %w", err)
			}
		}
		s.compatibilityReady = true
		return nil
	})
}

func isFutureSchemaVersion(current int) bool {
	if current > schemaVersion {
		log.Printf("[store] database schema version %d is newer than this binary's %d — skipping migrations (upgrade engram to manage this database)", current, schemaVersion)
		return true
	}
	return false
}

func (s *Store) readUserVersion() (int, error) {
	var v int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return 0, err
	}
	return v, nil
}

func (s *Store) setUserVersion(v int) error {
	_, err := s.execHook(s.db, fmt.Sprintf("PRAGMA user_version = %d", v))
	return err
}

// manualSessionIDPrefix is the literal prefix of the manual-save session
// identity convention.
const manualSessionIDPrefix = "manual-save-"

// manualSaveOwnerProject reports whether a session id names project under the
// manual-save convention. Both sides are canonicalized, so a suffix that
// normalizes to the project qualifies even when it is not byte-identical. The
// prefix itself stays exact, matching the manual-name rule the diagnostic
// applies in internal/diagnostic/checks.go.
func manualSaveOwnerProject(id, project string) bool {
	suffix, ok := strings.CutPrefix(id, manualSessionIDPrefix)
	if !ok {
		return false
	}
	canonicalProject, _ := NormalizeProject(project)
	if canonicalProject == "" {
		return false
	}
	canonicalSuffix, _ := NormalizeProject(suffix)
	return canonicalSuffix == canonicalProject
}

// backfillLegacySessionOwnershipModes classifies rows that predate the
// ownership column. The non-manual branch stays one set-based statement so
// SQLite's case-insensitive LIKE keeps deciding what "not a manual-save id"
// means; only the owner test needs canonicalization, which SQL cannot express.
// Both phases are idempotent and keyed on a still-NULL mode, so an interrupted
// backfill is completed by the next migration run.
func (s *Store) backfillLegacySessionOwnershipModes() error {
	if _, err := s.execHook(s.db, `
		UPDATE sessions SET ownership_mode = ?
		WHERE ownership_mode IS NULL
			AND id NOT LIKE 'manual-save-%'
			AND ifnull(trim(project), '') <> ''`, SessionOwnershipShared); err != nil {
		return err
	}
	rows, err := s.db.Query(`
		SELECT id, ifnull(project, '')
		FROM sessions
		WHERE ownership_mode IS NULL AND ifnull(trim(project), '') <> ''`)
	if err != nil {
		return err
	}
	// Owners are collected before any write: the read cursor holds the
	// connection open, so executing the stamp while it is still live would
	// contend with it.
	var owners []string
	for rows.Next() {
		var id, project string
		if err := rows.Scan(&id, &project); err != nil {
			_ = rows.Close()
			return err
		}
		if manualSaveOwnerProject(id, project) {
			owners = append(owners, id)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range owners {
		if _, err := s.execHook(s.db, `UPDATE sessions SET ownership_mode = ? WHERE id = ? AND ownership_mode IS NULL`, SessionOwnershipProjectOwned, id); err != nil {
			return err
		}
	}
	return nil
}

// backfillLegacySyncMutationProjects preserves payload-first recovery followed
// by session fallback, without updating rows whose project would remain blank.
// CASE keeps added JSON evaluation inside the original eligibility conditions.
func (s *Store) backfillLegacySyncMutationProjects() error {
	// Backfill: extract project from JSON payload for existing rows with empty project.
	if _, err := s.execHook(s.db, `
		UPDATE sync_mutations
		SET project = COALESCE(json_extract(payload, '$.project'), '')
		WHERE project = '' AND payload != ''
		  AND CASE WHEN project = '' AND payload != ''
		      THEN COALESCE(json_extract(payload, '$.project'), '') != ''
		      ELSE 0 END
	`); err != nil {
		return err
	}
	if _, err := s.execHook(s.db, `
		UPDATE sync_mutations
		SET project = COALESCE((
			SELECT sessions.project
			FROM sessions
			WHERE sessions.id = json_extract(sync_mutations.payload, '$.session_id')
		), '')
		WHERE project = ''
		  AND payload != ''
		  AND ifnull(json_extract(payload, '$.session_id'), '') != ''
		  AND CASE WHEN project = '' AND payload != ''
		      THEN COALESCE((
		          SELECT sessions.project FROM sessions
		          WHERE sessions.id = json_extract(sync_mutations.payload, '$.session_id')
		      ), '') != ''
		      ELSE 0 END
	`); err != nil {
		return err
	}

	return nil
}

func (s *Store) migrate() error {
	return s.migrateWithObservationCheck(context.Background(), nil)
}

func (s *Store) migrateWithObservationCheck(ctx context.Context, checked *observationNormalizationCheck) error {
	// Existing and partially migrated schemas can have triggers that need FTS
	// before the legacy data migrations run. Only an empty schema can defer
	// creation to migrateFTS, which installs tables and triggers together.
	var existingSchema bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master)`).Scan(&existingSchema); err != nil {
		return fmt.Errorf("inspect initial schema: %w", err)
	}
	const baseSchema = `
		CREATE TABLE IF NOT EXISTS project_aliases (
			kind TEXT NOT NULL CHECK (kind IN ('key', 'cwd')),
			alias_key TEXT NOT NULL,
			project TEXT NOT NULL,
			PRIMARY KEY (kind, alias_key)
		);
			CREATE TABLE IF NOT EXISTS sessions (
				id         TEXT PRIMARY KEY,
			project    TEXT NOT NULL,
			ownership_mode TEXT,
			directory  TEXT NOT NULL,
			started_at TEXT NOT NULL DEFAULT (datetime('now')),
			ended_at   TEXT,
			summary    TEXT,
			runtime_lease_expires_at TEXT,
			local_creation_project TEXT
		);
		CREATE INDEX IF NOT EXISTS idx_sessions_project ON sessions(project);

		-- Local-only retry journal; deliberately absent from export and sync payloads.
		CREATE TABLE IF NOT EXISTS capture_project_provenance (
 entity_kind TEXT NOT NULL,
 entity_id TEXT NOT NULL,
 source TEXT NOT NULL,
 directory TEXT NOT NULL DEFAULT '',
 raw_project TEXT NOT NULL DEFAULT '',
 PRIMARY KEY (entity_kind, entity_id)
 );
 CREATE TABLE IF NOT EXISTS session_finalizations (
			session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
			summary_id INTEGER NOT NULL,
			summary_sync_id TEXT NOT NULL
		);

			CREATE TABLE IF NOT EXISTS observations (
				id         INTEGER PRIMARY KEY AUTOINCREMENT,
				sync_id    TEXT,
				session_id TEXT    NOT NULL,
			type       TEXT    NOT NULL,
			title      TEXT    NOT NULL,
			content    TEXT    NOT NULL,
			tool_name  TEXT,
			project    TEXT,
			scope      TEXT    NOT NULL DEFAULT 'project',
			topic_key  TEXT,
			normalized_hash TEXT,
			revision_count INTEGER NOT NULL DEFAULT 1,
			duplicate_count INTEGER NOT NULL DEFAULT 1,
			last_seen_at TEXT,
			pinned     BOOLEAN NOT NULL DEFAULT 0,
			created_at TEXT    NOT NULL DEFAULT (datetime('now')),
			updated_at TEXT    NOT NULL DEFAULT (datetime('now')),
			deleted_at TEXT,
			review_after TEXT,
			superseded_by_sync_id TEXT,
			expires_at TEXT,
			embedding BLOB,
			embedding_model TEXT,
			embedding_created_at TEXT,
			org TEXT,
			FOREIGN KEY (session_id) REFERENCES sessions(id)
		);

		CREATE INDEX IF NOT EXISTS idx_obs_session  ON observations(session_id);
		CREATE INDEX IF NOT EXISTS idx_obs_type     ON observations(type);
		CREATE INDEX IF NOT EXISTS idx_obs_project  ON observations(project);
		CREATE INDEX IF NOT EXISTS idx_obs_created  ON observations(created_at DESC);

		CREATE TABLE IF NOT EXISTS observation_versions (
			id             INTEGER PRIMARY KEY AUTOINCREMENT,
			observation_id INTEGER NOT NULL REFERENCES observations(id) ON DELETE CASCADE,
			title          TEXT,
			content        TEXT NOT NULL,
			version        INTEGER NOT NULL,
			created_at     DATETIME DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(observation_id, version)
		);

			CREATE TABLE IF NOT EXISTS user_prompts (
				id         INTEGER PRIMARY KEY AUTOINCREMENT,
				sync_id    TEXT,
				source_inbox_id TEXT,
				local_creation_session_id TEXT,
				local_creation_inbox_id TEXT,
				local_creation_project TEXT,
				session_id TEXT    NOT NULL,
			content    TEXT    NOT NULL,
			project    TEXT,
			created_at TEXT    NOT NULL DEFAULT (datetime('now')),
			FOREIGN KEY (session_id) REFERENCES sessions(id)
		);

			CREATE TABLE IF NOT EXISTS prompt_tombstones (
				sync_id    TEXT PRIMARY KEY,
                source_inbox_id TEXT,
                local_creation_session_id TEXT,
                local_creation_inbox_id TEXT,
                local_creation_project TEXT,
				session_id TEXT,
				project    TEXT,
				deleted_at TEXT NOT NULL DEFAULT (datetime('now'))
			);

			-- Local-only human/server confirmation; never part of sync or backup payloads.
			CREATE TABLE IF NOT EXISTS prompt_source_confirmations (
				remote_target TEXT NOT NULL CHECK(length(trim(remote_target)) > 0),
				sync_id TEXT NOT NULL,
				session_id TEXT NOT NULL,
				source_inbox_id TEXT NOT NULL,
				prompt_project TEXT NOT NULL,
				kind TEXT NOT NULL CHECK(kind IN ('live','deleted')),
				asserted_owner_project TEXT NOT NULL,
				remote_attestation_id INTEGER NOT NULL CHECK(remote_attestation_id > 0),
				confirmed_at TEXT NOT NULL DEFAULT (datetime('now')),
				PRIMARY KEY (remote_target, sync_id)
			);

			CREATE TABLE IF NOT EXISTS sync_delete_tombstones (
				entity      TEXT NOT NULL,
				entity_key  TEXT NOT NULL,
				session_id  TEXT,
				project     TEXT NOT NULL DEFAULT '',
				deleted_at        TEXT NOT NULL DEFAULT (datetime('now')),
				hard_delete       BOOLEAN NOT NULL DEFAULT 1,
				active                   BOOLEAN NOT NULL DEFAULT 1,
				last_mutation_seq        INTEGER NOT NULL DEFAULT 0,
				last_remote_mutation_seq INTEGER,
				superseded_by_sync_id    TEXT,
				PRIMARY KEY (entity, entity_key)
			);

			CREATE TABLE IF NOT EXISTS sync_delete_tombstone_remote_floors (
				target_key        TEXT NOT NULL,
				entity            TEXT NOT NULL,
				entity_key        TEXT NOT NULL,
				last_mutation_seq INTEGER NOT NULL,
				PRIMARY KEY (target_key, entity, entity_key)
			);

		CREATE INDEX IF NOT EXISTS idx_prompts_session ON user_prompts(session_id);
		CREATE INDEX IF NOT EXISTS idx_prompts_project ON user_prompts(project);
		CREATE INDEX IF NOT EXISTS idx_prompts_created ON user_prompts(created_at DESC);

			-- Local Git clear intent is independent of enrollment and cloud acks.
			-- Retain events; manifest history owns export deduplication.
			CREATE TABLE IF NOT EXISTS review_clear_events (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				event_key TEXT NOT NULL UNIQUE,
				sync_id TEXT NOT NULL
			);

			CREATE TABLE IF NOT EXISTS sync_chunks (
				target_key  TEXT NOT NULL DEFAULT 'local',
				chunk_id    TEXT NOT NULL,
				imported_at TEXT NOT NULL DEFAULT (datetime('now')),
				PRIMARY KEY (target_key, chunk_id)
			);

			-- Local derived evidence, never exported as memory or sync data.
			CREATE TABLE IF NOT EXISTS sync_chunk_delete_evidence (
				target_key TEXT NOT NULL,
				scope TEXT NOT NULL,
				manifest_version INTEGER NOT NULL,
				chunk_id TEXT NOT NULL,
				deleted_ids TEXT NOT NULL,
				PRIMARY KEY (target_key, scope, manifest_version, chunk_id),
				FOREIGN KEY (target_key, chunk_id) REFERENCES sync_chunks(target_key, chunk_id) ON DELETE CASCADE
			);

			CREATE TABLE IF NOT EXISTS sync_state (
				target_key           TEXT PRIMARY KEY,
				lifecycle            TEXT NOT NULL DEFAULT 'idle',
				last_enqueued_seq    INTEGER NOT NULL DEFAULT 0,
				last_acked_seq       INTEGER NOT NULL DEFAULT 0,
				last_pulled_seq      INTEGER NOT NULL DEFAULT 0,
				consecutive_failures INTEGER NOT NULL DEFAULT 0,
				backoff_until        TEXT,
				lease_owner          TEXT,
				lease_until          TEXT,
				last_error           TEXT,
				last_success_at      TEXT,
				updated_at           TEXT NOT NULL DEFAULT (datetime('now')),
				reason_code          TEXT,
				reason_message       TEXT
			);

			CREATE TABLE IF NOT EXISTS sync_mutations (
				seq         INTEGER PRIMARY KEY AUTOINCREMENT,
				target_key  TEXT NOT NULL,
				entity      TEXT NOT NULL,
				entity_key  TEXT NOT NULL,
				op          TEXT NOT NULL,
				payload     TEXT NOT NULL,
				source      TEXT NOT NULL DEFAULT 'local',
				occurred_at TEXT NOT NULL DEFAULT (datetime('now')),
				acked_at    TEXT,
				disposition TEXT NOT NULL DEFAULT 'pending',
				disposition_reason TEXT,
				disposition_evidence TEXT,
				disposition_at TEXT,
				project TEXT NOT NULL DEFAULT '',
				FOREIGN KEY (target_key) REFERENCES sync_state(target_key)
			);

			CREATE TABLE IF NOT EXISTS cloud_upgrade_state (
				project            TEXT PRIMARY KEY,
				stage              TEXT NOT NULL DEFAULT 'planned',
				repair_class       TEXT NOT NULL DEFAULT 'none',
				snapshot_json      TEXT NOT NULL DEFAULT '{}',
				last_error_code    TEXT,
				last_error_message TEXT,
				findings_json      TEXT,
				applied_actions    TEXT,
				updated_at         TEXT NOT NULL DEFAULT (datetime('now'))
			);
		`
	schema := baseSchema
	if existingSchema {
		schema = baseSchema + `
		CREATE VIRTUAL TABLE IF NOT EXISTS observations_fts USING fts5(
			title,
			content,
			tool_name,
			type,
			project,
			topic_key,
			tokenize='trigram remove_diacritics 1',
			content='observations',
			content_rowid='id'
		);

		CREATE VIRTUAL TABLE IF NOT EXISTS prompts_fts USING fts5(
			content,
			project,
			tokenize='trigram remove_diacritics 1',
			content='user_prompts',
			content_rowid='id'
		);
		`
	}

	if _, err := s.execHook(s.db, schema); err != nil {
		return err
	}
	if err := s.redactCloudUpgradeSnapshots(); err != nil {
		return err
	}

	observationColumns := []migrationColumn{
		{name: "sync_id", definition: "TEXT"},
		{name: "scope", definition: "TEXT NOT NULL DEFAULT 'project'"},
		// org-grouping-axis (#776): a second grouping axis orthogonal to scope,
		// additive nullable, empty/NULL by default. Treated exactly like scope —
		// present in the fresh CREATE TABLE, in this primary upgrade batch, and in
		// the legacy observations rebuild — so it is NOT part of the memory-
		// conflict batch (which has its own asserted ALTER count) and needs no
		// extra observations metadata read.
		{name: "org", definition: "TEXT"},
		{name: "topic_key", definition: "TEXT"},
		{name: "normalized_hash", definition: "TEXT"},
		{name: "revision_count", definition: "INTEGER NOT NULL DEFAULT 1"},
		{name: "duplicate_count", definition: "INTEGER NOT NULL DEFAULT 1"},
		{name: "last_seen_at", definition: "TEXT"},
		{name: "pinned", definition: "BOOLEAN NOT NULL DEFAULT 0"},
		{name: "updated_at", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "deleted_at", definition: "TEXT"},
	}
	if err := s.addColumnsIfNotExists("observations", observationColumns...); err != nil {
		return err
	}

	if err := s.migrateLegacyObservationsTable(); err != nil {
		return err
	}
	if err := s.addColumnsIfNotExists("sessions",
		migrationColumn{"ownership_mode", "TEXT"},
		migrationColumn{"runtime_lease_expires_at", "TEXT"},
		migrationColumn{"local_creation_project", "TEXT"},
	); err != nil {
		return err
	}
	// Legacy rows remain unclassified unless their persisted identity proves a
	// deterministic manual-save owner. Never infer ownership from an ID alone.
	if err := s.backfillLegacySessionOwnershipModes(); err != nil {
		return err
	}

	if err := s.addColumnsIfNotExists("user_prompts",
		migrationColumn{"sync_id", "TEXT"},
		migrationColumn{"source_inbox_id", "TEXT"},
		migrationColumn{"local_creation_session_id", "TEXT"},
		migrationColumn{"local_creation_inbox_id", "TEXT"},
		migrationColumn{"local_creation_project", "TEXT"},
	); err != nil {
		return err
	}
	if err := s.addColumnsIfNotExists("prompt_tombstones",
		migrationColumn{"source_inbox_id", "TEXT"},
		migrationColumn{"local_creation_session_id", "TEXT"},
		migrationColumn{"local_creation_inbox_id", "TEXT"},
		migrationColumn{"local_creation_project", "TEXT"},
	); err != nil {
		return err
	}
	if err := s.addColumnsIfNotExists("sync_delete_tombstones",
		migrationColumn{"superseded_by_sync_id", "TEXT"},
		migrationColumn{"last_remote_mutation_seq", "INTEGER"},
	); err != nil {
		return err
	}
	if err := s.migrateFTS(); err != nil {
		return err
	}

	if _, err := s.execHook(s.db, `
		CREATE INDEX IF NOT EXISTS idx_obs_scope ON observations(scope);
		CREATE INDEX IF NOT EXISTS idx_obs_sync_id ON observations(sync_id);
		CREATE INDEX IF NOT EXISTS idx_obs_project_lower ON observations(LOWER(project));
		CREATE INDEX IF NOT EXISTS idx_sessions_project_lower ON sessions(LOWER(project));
		CREATE INDEX IF NOT EXISTS idx_prompts_project_lower ON user_prompts(LOWER(project));
		CREATE INDEX IF NOT EXISTS idx_obs_topic ON observations(topic_key, project, scope, updated_at DESC);
		CREATE INDEX IF NOT EXISTS idx_obs_deleted ON observations(deleted_at);
		CREATE INDEX IF NOT EXISTS idx_obs_dedupe ON observations(normalized_hash, project, scope, type, title, created_at DESC);
		CREATE INDEX IF NOT EXISTS idx_prompts_sync_id ON user_prompts(sync_id);
		CREATE UNIQUE INDEX IF NOT EXISTS idx_prompts_source_inbox ON user_prompts(session_id, source_inbox_id) WHERE source_inbox_id IS NOT NULL;
		CREATE INDEX IF NOT EXISTS idx_prompt_tombstones_project ON prompt_tombstones(project, deleted_at DESC);
        CREATE INDEX IF NOT EXISTS idx_prompt_tombstones_inbox ON prompt_tombstones(session_id, source_inbox_id) WHERE source_inbox_id IS NOT NULL;
		CREATE INDEX IF NOT EXISTS idx_sync_delete_tombstones_project ON sync_delete_tombstones(project, deleted_at DESC);
		CREATE INDEX IF NOT EXISTS idx_sync_mutations_target_seq ON sync_mutations(target_key, seq);
		CREATE INDEX IF NOT EXISTS idx_sync_mutations_pending ON sync_mutations(target_key, acked_at, seq);
	`); err != nil {
		return err
	}

	// Project-scoped sync: add project column to sync_mutations and enrollment table.
	if err := s.addColumnsIfNotExists("sync_mutations", []migrationColumn{
		{"project", "TEXT NOT NULL DEFAULT ''"},
		{"disposition", "TEXT NOT NULL DEFAULT 'pending'"},
		{"disposition_reason", "TEXT"},
		{"disposition_evidence", "TEXT"},
		{"disposition_at", "TEXT"},
	}...); err != nil {
		return err
	}
	// Selecting keys inside the UPDATE lets SQLite scan the covering transport
	// index, when present, and visit journal table rows only when repair is needed.
	if _, err := s.execHook(s.db, `
		UPDATE sync_mutations SET disposition = 'pending'
		WHERE seq IN (SELECT seq FROM sync_mutations WHERE disposition IS NULL OR disposition = '')
	`); err != nil {
		return err
	}
	if err := s.addColumnsIfNotExists("sync_state",
		migrationColumn{"reason_code", "TEXT"},
		migrationColumn{"reason_message", "TEXT"},
		migrationColumn{"last_success_at", "TEXT"},
	); err != nil {
		return err
	}
	if err := s.migrateSyncChunksTable(); err != nil {
		return err
	}

	// ── Phase: memory-conflict-surfacing — B.1 ──────────────────────────────
	// Additive nullable columns on observations for conflict surfacing, decay,
	// and embedding reservation. Applied as a fresh schema batch so that
	// running migrate() on a fresh DB (where CREATE TABLE already added these
	// columns) is a no-op.
	memConflictObsCols := []migrationColumn{
		{name: "review_after", definition: "TEXT"},
		{name: "superseded_by_sync_id", definition: "TEXT"},
		{name: "expires_at", definition: "TEXT"},
		{name: "embedding", definition: "BLOB"},
		{name: "embedding_model", definition: "TEXT"},
		{name: "embedding_created_at", definition: "TEXT"},
	}
	if err := s.addColumnsIfNotExists("observations", memConflictObsCols...); err != nil {
		return err
	}

	// ── Phase: memory-conflict-surfacing — B.2 ──────────────────────────────
	// Create the memory_relations table (idempotent via IF NOT EXISTS).
	// source_id / target_id are TEXT sync_id keys (cross-machine portable).
	// NO UNIQUE on (source_id, target_id) — multi-actor disagreement allowed.
	if _, err := s.execHook(s.db, `
		CREATE TABLE IF NOT EXISTS memory_relations (
			id                        INTEGER PRIMARY KEY AUTOINCREMENT,
			sync_id                   TEXT    NOT NULL UNIQUE,
			source_id                 TEXT,
			target_id                 TEXT,
			relation                  TEXT    NOT NULL DEFAULT 'pending',
			reason                    TEXT,
			evidence                  TEXT,
			confidence                REAL,
			judgment_status           TEXT    NOT NULL DEFAULT 'pending',
			marked_by_actor           TEXT,
			marked_by_kind            TEXT,
			marked_by_model           TEXT,
			session_id                TEXT,
			superseded_at             TEXT,
			superseded_by_relation_id INTEGER REFERENCES memory_relations(id) ON DELETE SET NULL,
			created_at                TEXT    NOT NULL DEFAULT (datetime('now')),
			updated_at                TEXT    NOT NULL DEFAULT (datetime('now'))
		);
	`); err != nil {
		return err
	}

	// ── Phase: memory-conflict-surfacing — B.3 ──────────────────────────────
	// Indexes for memory_relations (all idempotent via IF NOT EXISTS).
	if _, err := s.execHook(s.db, `
		CREATE INDEX IF NOT EXISTS idx_memrel_source    ON memory_relations(source_id, judgment_status);
		CREATE INDEX IF NOT EXISTS idx_memrel_target    ON memory_relations(target_id, judgment_status);
		CREATE INDEX IF NOT EXISTS idx_memrel_supersede ON memory_relations(superseded_by_relation_id);
	`); err != nil {
		return err
	}

	// ── Phase: org-grouping-axis (#776) ─────────────────────────────────────
	// The org column is added with the primary observations batch above (like
	// scope); here we only index it for grouping/filtering queries. Created after
	// the memory_relations table so it stays outside the observation column-batch
	// window asserted by TestObservationSchemaInitialColumnBatch.
	if _, err := s.execHook(s.db, `CREATE INDEX IF NOT EXISTS idx_obs_org ON observations(org)`); err != nil {
		return err
	}

	if _, err := s.execHook(s.db, `
		CREATE TABLE IF NOT EXISTS sync_enrolled_projects (
			project     TEXT PRIMARY KEY,
			enrolled_at TEXT NOT NULL DEFAULT (datetime('now'))
		);
		CREATE INDEX IF NOT EXISTS idx_sync_mutations_project ON sync_mutations(project);
	`); err != nil {
		return err
	}
	if err := s.backfillLegacySyncMutationProjects(); err != nil {
		return err
	}

	if checked.unchanged(ctx, s.generation) {
		startupTraceFrom(ctx).Mark("observation-normalization-reused")
	} else if err := s.normalizeLegacyObservations(); err != nil {
		return err
	}

	if _, err := s.execHook(s.db, `UPDATE user_prompts SET project = '' WHERE project IS NULL`); err != nil {
		return err
	}
	if _, err := s.execHook(s.db, `UPDATE prompt_tombstones SET project = '' WHERE project IS NULL`); err != nil {
		return err
	}
	if _, err := s.execHook(s.db, `UPDATE user_prompts SET sync_id = 'prompt-' || lower(hex(randomblob(16))) WHERE sync_id IS NULL OR sync_id = ''`); err != nil {
		return err
	}
	if _, err := s.execHook(s.db, `INSERT OR IGNORE INTO sync_state (target_key, lifecycle, updated_at) VALUES ('cloud', 'idle', datetime('now'))`); err != nil {
		return err
	}
	// The reserved cloud inbox target owns a permanent sync_state row pinned to
	// the inbox lifecycle; every lifecycle transition on it is a no-op.
	if _, err := s.execHook(s.db, `INSERT OR IGNORE INTO sync_state (target_key, lifecycle, updated_at) VALUES (?, ?, datetime('now'))`, SyncInboxTargetKey, SyncLifecycleInbox); err != nil {
		return err
	}
	// Repair a legacy cloud:inbox row that an older version may have minted by
	// enrolling a project named "inbox" before the name was reserved: pin the
	// lifecycle and reset the delivery cursors the reserved target must never
	// carry. The WHERE guard keeps the repair a no-op on already-clean state.
	if _, err := s.execHook(s.db, `
		UPDATE sync_state
		SET lifecycle = ?, last_enqueued_seq = 0, last_acked_seq = 0, last_pulled_seq = 0
		WHERE target_key = ?
		  AND (lifecycle <> ? OR last_enqueued_seq <> 0 OR last_acked_seq <> 0 OR last_pulled_seq <> 0)`,
		SyncLifecycleInbox, SyncInboxTargetKey, SyncLifecycleInbox); err != nil {
		return err
	}
	if _, err := s.execHook(s.db, `
		CREATE INDEX IF NOT EXISTS idx_cloud_upgrade_state_stage ON cloud_upgrade_state(stage);
			CREATE INDEX IF NOT EXISTS idx_sync_mutations_lookup ON sync_mutations(target_key, entity, entity_key, source);
			CREATE INDEX IF NOT EXISTS idx_sync_mutations_transport ON sync_mutations(target_key, disposition, acked_at, seq);
	`); err != nil {
		return err
	}

	if err := s.withTx(func(tx *sql.Tx) error {
		// X'' is the smallest BLOB, and SQLite sorts BLOBs after other
		// storage classes. This bound lets the existing project index seek.
		_, err := s.execHook(tx, `
			UPDATE observations SET project = CAST(project AS TEXT)
			WHERE typeof(project) = 'blob' AND project >= X''
		`)
		return err
	}); err != nil {
		return err
	}

	// Phase 3: add republish CLI, surface dead rows via mem_status.
	if _, err := s.execHook(s.db, `
		CREATE TABLE IF NOT EXISTS sync_apply_deferred (
			sync_id           TEXT    PRIMARY KEY,
			entity            TEXT    NOT NULL,
			payload           TEXT    NOT NULL,
			target_key        TEXT    NOT NULL DEFAULT '',
			remote_seq        INTEGER NOT NULL DEFAULT 0,
			entity_key        TEXT    NOT NULL DEFAULT '',
			op                TEXT    NOT NULL DEFAULT '',
			reason_code       TEXT    NOT NULL DEFAULT '',
			project           TEXT    NOT NULL DEFAULT '',
			scope_class       TEXT    NOT NULL DEFAULT 'legacy_unscoped',
			apply_status      TEXT    NOT NULL DEFAULT 'deferred',
			retry_count       INTEGER NOT NULL DEFAULT 0,
			payload_sync_id   TEXT    NOT NULL DEFAULT '',
			last_error        TEXT,
			last_attempted_at TEXT,
			first_seen_at     TEXT    NOT NULL DEFAULT (datetime('now'))
		);
		CREATE INDEX IF NOT EXISTS idx_sad_status_seen
			ON sync_apply_deferred(apply_status, first_seen_at);
	`); err != nil {
		return err
	}
	deferredColumns := []migrationColumn{
		{name: "target_key", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "remote_seq", definition: "INTEGER NOT NULL DEFAULT 0"},
		{name: "entity_key", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "op", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "reason_code", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "project", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "scope_class", definition: "TEXT NOT NULL DEFAULT 'legacy_unscoped'"},
		// payload_sync_id records the entity identity the row's own payload
		// claims, which is not always the key the row is stored under. The
		// success-path cleanup needs that identity, and reading it from a stored
		// column keeps a JSON extract out of the apply write transaction. It stays
		// blank for payloads that carry no sync_id of their own — pulled session
		// payloads are keyed on `id`, and an undecodable payload has no identity
		// at all, which is itself one of the reasons its row is dead.
		{name: "payload_sync_id", definition: "TEXT NOT NULL DEFAULT ''"},
	}
	if err := s.addColumnsIfNotExists("sync_apply_deferred", deferredColumns...); err != nil {
		return err
	}
	if _, err := s.execHook(s.db, `
		CREATE INDEX IF NOT EXISTS idx_sad_scope_status_seen
			ON sync_apply_deferred(target_key, project, apply_status, first_seen_at);
		CREATE INDEX IF NOT EXISTS idx_sad_payload_sync
			ON sync_apply_deferred(payload_sync_id, entity);
	`); err != nil {
		return err
	}
	// Rows written before payload_sync_id existed carry their relation identity
	// only inside the payload, so derive it here rather than parsing JSON on every
	// apply.
	//
	// This runs on every open rather than only in the open that added the column.
	// The ALTER above and this UPDATE are separate auto-committed statements, so a
	// transient SQLITE_BUSY, an I/O error, or the process dying between them leaves
	// a database whose column exists while every legacy row is still blank. An open
	// that derived only what it had just added would skip such a database forever,
	// and a schema-version marker advanced past this point would skip it too. It is
	// also what repairs rows an older binary writes into the same database once the
	// column exists. That matters beyond migration hygiene: a blank identity is
	// what lets relationApplyCleanupSQL delete a row by the key it is stored under,
	// so a blank that means "not yet derived" is a route to deleting evidence about
	// a different relation.
	//
	// Running it unconditionally is cheap because it converges. The two equality
	// terms are the exact leading prefix of idx_sad_payload_sync(payload_sync_id,
	// entity), so this is a point lookup rather than a scan of the backlog, and the
	// CASE excludes every row whose identity cannot be derived — after one
	// successful run no row matches at all. CASE is used instead of a
	// `json_valid(...) AND json_extract(...)` conjunction because only CASE
	// guarantees the extract is never evaluated for a payload that is not valid
	// JSON. The value is trimmed so a derived identity is byte-identical to the one
	// recordRelationApplyFailureTx stores for the same payload.
	if _, err := s.execHook(s.db, `
		UPDATE sync_apply_deferred
		SET payload_sync_id = trim(json_extract(payload, '$.sync_id'))
		WHERE payload_sync_id = ''
		  AND entity = 'relation'
		  AND CASE
			WHEN json_valid(payload) THEN trim(ifnull(json_extract(payload, '$.sync_id'), ''))
			ELSE ''
		  END <> ''
	`); err != nil {
		return err
	}

	// Phase 3b: composite index for conflict-audit list/count queries.
	if _, err := s.execHook(s.db, `
		CREATE INDEX IF NOT EXISTS idx_memrel_status_created
			ON memory_relations(judgment_status, created_at DESC);
	`); err != nil {
		return err
	}

	// ── Phase: replay-safe observation saves ────────────────────────────────
	// Durable idempotency ledger for observation writes. Each row binds an
	// operation ID (generated by the client) to the canonical fingerprint of
	// the save and the committed observation ID. Replays with the same ID and
	// equivalent fingerprint return the original result; mismatched payloads
	// are rejected as conflicts. observation_id is nullable and the foreign
	// key uses ON DELETE SET NULL so that deleting an observation turns the
	// ledger row into a tombstone instead of silently allowing the same
	// operation ID to be replayed against a different payload later.
	if _, err := s.execHook(s.db, `
		CREATE TABLE IF NOT EXISTS observation_save_operations (
			operation_id     TEXT    NOT NULL PRIMARY KEY,
			fingerprint      TEXT    NOT NULL,
			observation_id   INTEGER,
			created_at       TEXT    NOT NULL DEFAULT (datetime('now')),
			FOREIGN KEY (observation_id) REFERENCES observations(id) ON DELETE SET NULL
		);
		CREATE INDEX IF NOT EXISTS idx_obs_save_op_created
			ON observation_save_operations(created_at);
	`); err != nil {
		return err
	}

	return nil
}

// normalizeLegacyObservations preserves the ordered repair statements, while
// healthy databases need only one check. Keep the guard predicates equivalent
// to the repairs below; do not cache the result between migration runs.
func (s *Store) normalizeLegacyObservations() error {
	var needsNormalization bool
	if err := s.db.QueryRow(observationNormalizationNeeded).Scan(&needsNormalization); err != nil {
		return fmt.Errorf("inspect legacy observations: %w", err)
	}
	if !needsNormalization {
		return nil
	}
	if _, err := s.execHook(s.db, `UPDATE observations SET scope = 'project' WHERE scope IS NULL OR scope = ''`); err != nil {
		return err
	}
	if _, err := s.execHook(s.db, `UPDATE observations SET topic_key = NULL WHERE topic_key = ''`); err != nil {
		return err
	}
	if _, err := s.execHook(s.db, `UPDATE observations SET revision_count = 1 WHERE revision_count IS NULL OR revision_count < 1`); err != nil {
		return err
	}
	if _, err := s.execHook(s.db, `UPDATE observations SET duplicate_count = 1 WHERE duplicate_count IS NULL OR duplicate_count < 1`); err != nil {
		return err
	}
	if _, err := s.execHook(s.db, `UPDATE observations SET updated_at = created_at WHERE updated_at IS NULL OR updated_at = ''`); err != nil {
		return err
	}
	if _, err := s.execHook(s.db, `UPDATE observations SET sync_id = 'obs-' || lower(hex(randomblob(16))) WHERE sync_id IS NULL OR sync_id = ''`); err != nil {
		return err
	}

	return nil
}

func (s *Store) redactCloudUpgradeSnapshots() error {
	_, err := s.execHook(s.db, `
		UPDATE cloud_upgrade_state
		SET snapshot_json = CASE json_valid(snapshot_json)
			WHEN 1 THEN CASE
				WHEN json_type(snapshot_json, '$.cloud_config_present') IS NOT NULL
					OR json_type(snapshot_json, '$.cloud_config_json') IS NOT NULL
					THEN CASE
						WHEN stage IN ('planned', 'doctor_ready', 'doctor_blocked', 'repair_applied', 'bootstrap_enrolled', 'bootstrap_pushed')
							AND (
								json_extract(snapshot_json, '$.cloud_config_present') = 1
								OR ifnull(json_extract(snapshot_json, '$.cloud_config_json'), '') != ''
								OR json_extract(snapshot_json, '$.project_enrolled') = 1
							)
							THEN '{"captured":true,"project_enrolled":' ||
								CASE json_extract(snapshot_json, '$.project_enrolled') WHEN 1 THEN 'true' ELSE 'false' END || '}'
						ELSE '{"captured":false,"project_enrolled":false}'
					END
				ELSE '{"captured":' ||
					CASE json_extract(snapshot_json, '$.captured') WHEN 1 THEN 'true' ELSE 'false' END ||
					',"project_enrolled":' ||
					CASE json_extract(snapshot_json, '$.project_enrolled') WHEN 1 THEN 'true' ELSE 'false' END || '}'
			END
			ELSE '{"captured":false,"project_enrolled":false}'
		END
	`)
	return err
}

func (s *Store) SaveCloudUpgradeState(state CloudUpgradeState) error {
	project, _ := NormalizeProject(state.Project)
	project = strings.TrimSpace(project)
	if project == "" {
		return fmt.Errorf("cloud upgrade project must not be empty")
	}
	state.Project = project
	state.Stage = normalizeUpgradeStage(state.Stage)
	state.RepairClass = normalizeUpgradeRepairClass(state.RepairClass)

	snapshotJSON, err := json.Marshal(state.Snapshot)
	if err != nil {
		return fmt.Errorf("marshal cloud upgrade snapshot: %w", err)
	}

	_, err = s.execHook(s.db, `
		INSERT INTO cloud_upgrade_state (
			project, stage, repair_class, snapshot_json, last_error_code, last_error_message, findings_json, applied_actions, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, datetime('now'))
		ON CONFLICT(project) DO UPDATE SET
			stage = excluded.stage,
			repair_class = excluded.repair_class,
			snapshot_json = CASE
				WHEN json_extract(excluded.snapshot_json, '$.captured') = 0
					AND json_extract(cloud_upgrade_state.snapshot_json, '$.captured') = 1
					THEN cloud_upgrade_state.snapshot_json
				ELSE excluded.snapshot_json
			END,
			last_error_code = excluded.last_error_code,
			last_error_message = excluded.last_error_message,
			findings_json = excluded.findings_json,
			applied_actions = excluded.applied_actions,
			updated_at = datetime('now')
	`, state.Project, state.Stage, state.RepairClass, string(snapshotJSON), nullableString(state.LastErrorCode), nullableString(state.LastErrorMessage), nullableString(state.FindingsJSON), nullableString(state.AppliedActions))
	return err
}

func (s *Store) GetCloudUpgradeState(project string) (*CloudUpgradeState, error) {
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return nil, nil
	}

	row := s.db.QueryRow(`
		SELECT project, stage, repair_class, snapshot_json, ifnull(last_error_code, ''), ifnull(last_error_message, ''), ifnull(findings_json, ''), ifnull(applied_actions, ''), updated_at
		FROM cloud_upgrade_state
		WHERE project = ?
	`, project)

	var state CloudUpgradeState
	var snapshotJSON string
	if err := row.Scan(&state.Project, &state.Stage, &state.RepairClass, &snapshotJSON, &state.LastErrorCode, &state.LastErrorMessage, &state.FindingsJSON, &state.AppliedActions, &state.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if strings.TrimSpace(snapshotJSON) != "" {
		if err := json.Unmarshal([]byte(snapshotJSON), &state.Snapshot); err != nil {
			return nil, fmt.Errorf("parse cloud upgrade snapshot: %w", err)
		}
	}
	state.Stage = normalizeUpgradeStage(state.Stage)
	state.RepairClass = normalizeUpgradeRepairClass(state.RepairClass)
	return &state, nil
}

func (s *Store) ClearCloudUpgradeState(project string) error {
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return nil
	}
	_, err := s.execHook(s.db, `DELETE FROM cloud_upgrade_state WHERE project = ?`, project)
	return err
}

func (s *Store) CanRollbackCloudUpgrade(project string) (bool, error) {
	state, err := s.GetCloudUpgradeState(project)
	if err != nil {
		return false, err
	}
	if state == nil {
		return false, nil
	}
	return state.Snapshot.Captured && state.Stage != UpgradeStageBootstrapVerified, nil
}

func (s *Store) RollbackCloudUpgrade(project string) (CloudUpgradeState, error) {
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return CloudUpgradeState{}, fmt.Errorf("cloud upgrade rollback requires project")
	}

	state, err := s.GetCloudUpgradeState(project)
	if err != nil {
		return CloudUpgradeState{}, fmt.Errorf("read cloud upgrade rollback state: %w", err)
	}
	if state == nil {
		return CloudUpgradeState{}, fmt.Errorf("rollback requires existing upgrade checkpoint state")
	}
	if !state.Snapshot.Captured {
		return CloudUpgradeState{}, fmt.Errorf("rollback requires a captured pre-bootstrap snapshot")
	}
	if state.Stage == UpgradeStageBootstrapVerified {
		return CloudUpgradeState{}, fmt.Errorf("rollback is unavailable post-bootstrap; use explicit disconnect/unenroll flows")
	}

	if state.Snapshot.ProjectEnrolled {
		if err := s.EnrollProject(project); err != nil {
			return CloudUpgradeState{}, fmt.Errorf("restore project enrollment from rollback snapshot: %w", err)
		}
	} else {
		if err := s.UnenrollProject(project); err != nil {
			return CloudUpgradeState{}, fmt.Errorf("restore project unenrollment from rollback snapshot: %w", err)
		}
	}

	state.Stage = UpgradeStageRolledBack
	state.LastErrorCode = ""
	state.LastErrorMessage = ""
	state.FindingsJSON = ""
	state.AppliedActions = ""
	if err := s.SaveCloudUpgradeState(*state); err != nil {
		return CloudUpgradeState{}, fmt.Errorf("persist rolled back upgrade state: %w", err)
	}

	rolledBack, err := s.GetCloudUpgradeState(project)
	if err != nil {
		return CloudUpgradeState{}, fmt.Errorf("load rolled back cloud upgrade state: %w", err)
	}
	if rolledBack == nil {
		return CloudUpgradeState{}, fmt.Errorf("rolled back cloud upgrade state not found")
	}
	return *rolledBack, nil
}

func (s *Store) RepairCloudUpgrade(project string, apply bool) (CloudUpgradeRepairReport, error) {
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return CloudUpgradeRepairReport{
			Class:      UpgradeRepairClassBlocked,
			ReasonCode: "upgrade_blocked_project_required",
			Message:    "project is required for cloud upgrade repair",
		}, nil
	}

	if blocked, report, err := s.cloudUpgradeManualActionReport(project); err != nil {
		return CloudUpgradeRepairReport{}, err
	} else if blocked {
		return report, nil
	}

	enrolled, err := s.IsProjectEnrolled(project)
	if err != nil {
		return CloudUpgradeRepairReport{}, fmt.Errorf("check project enrollment: %w", err)
	}
	if !enrolled {
		return CloudUpgradeRepairReport{
			Class:      UpgradeRepairClassBlocked,
			ReasonCode: "upgrade_blocked_manual",
			Message:    fmt.Sprintf("project %q is not enrolled; run doctor/bootstrap guidance first", project),
		}, nil
	}

	legacyReport, err := s.DiagnoseCloudUpgradeLegacyMutations(project)
	if err != nil {
		return CloudUpgradeRepairReport{}, fmt.Errorf("diagnose legacy cloud upgrade mutations: %w", err)
	}
	// When both repairable and blocked mutations coexist we must not hold the
	// entire repair pass hostage to the non-repairable entries. Apply the
	// repairable subset first, then surface the residual blockers.
	appliedRepairs := false
	if apply && legacyReport.RepairableCount > 0 {
		if err := s.applyCloudUpgradeLegacyMutationRepairs(project); err != nil {
			return CloudUpgradeRepairReport{}, fmt.Errorf("apply cloud upgrade legacy mutation repairs: %w", err)
		}
		appliedRepairs = true
	}

	if legacyReport.BlockedCount > 0 {
		// Scan for the first non-repairable finding so the operator sees the
		// actual blocker. Findings[0] is ordered by seq and may be a repairable
		// entry, which previously produced a misleading error message (#446).
		var blocked CloudUpgradeLegacyMutationFinding
		for _, f := range legacyReport.Findings {
			if !f.Repairable {
				blocked = f
				break
			}
		}
		var msg string
		switch {
		case appliedRepairs:
			msg = fmt.Sprintf("applied %d repairable payload(s); %d remain blocked: manual-action-required: %s (seq=%d entity=%s entity_key=%q op=%s)",
				legacyReport.RepairableCount, legacyReport.BlockedCount, blocked.Message, blocked.Seq, blocked.Entity, blocked.EntityKey, blocked.Op)
		case legacyReport.RepairableCount > 0:
			msg = fmt.Sprintf("%d repairable payload(s) would apply; %d would remain blocked: manual-action-required: %s (seq=%d entity=%s entity_key=%q op=%s)",
				legacyReport.RepairableCount, legacyReport.BlockedCount, blocked.Message, blocked.Seq, blocked.Entity, blocked.EntityKey, blocked.Op)
		default:
			msg = fmt.Sprintf("manual-action-required: %s (seq=%d entity=%s entity_key=%q op=%s)",
				blocked.Message, blocked.Seq, blocked.Entity, blocked.EntityKey, blocked.Op)
		}
		return CloudUpgradeRepairReport{
			Class:      UpgradeRepairClassBlocked,
			ReasonCode: UpgradeReasonBlockedLegacyMutationManual,
			Message:    msg,
			Applied:    appliedRepairs,
		}, nil
	}

	if legacyReport.RepairableCount > 0 {
		if !appliedRepairs {
			return CloudUpgradeRepairReport{
				Class:         UpgradeRepairClassRepairable,
				ReasonCode:    UpgradeReasonRepairableLegacyMutationPayload,
				Message:       fmt.Sprintf("project %q has %d repairable legacy mutation payload issue(s)", project, legacyReport.RepairableCount),
				PlannedAction: "repair_legacy_mutation_payloads",
				Applied:       false,
			}, nil
		}
		_ = s.SaveCloudUpgradeState(CloudUpgradeState{
			Project:     project,
			Stage:       UpgradeStageRepairApplied,
			RepairClass: UpgradeRepairClassRepairable,
		})
		return CloudUpgradeRepairReport{
			Class:         UpgradeRepairClassRepairable,
			ReasonCode:    UpgradeReasonRepairableLegacyMutationPayload,
			Message:       fmt.Sprintf("applied deterministic legacy mutation payload repairs for project %q", project),
			PlannedAction: "repair_legacy_mutation_payloads",
			Applied:       true,
		}, nil
	}

	requiresBackfill, err := s.projectSyncBackfillRequired(project)
	if err != nil {
		return CloudUpgradeRepairReport{}, err
	}
	if !requiresBackfill {
		return CloudUpgradeRepairReport{
			Class:      UpgradeRepairClassReady,
			ReasonCode: "upgrade_repair_noop",
			Message:    fmt.Sprintf("project %q has no deterministic local repairs to apply", project),
		}, nil
	}

	report := CloudUpgradeRepairReport{
		Class:         UpgradeRepairClassRepairable,
		ReasonCode:    "upgrade_repair_backfill_sync_journal",
		Message:       fmt.Sprintf("project %q has deterministic local sync metadata gaps", project),
		PlannedAction: "backfill_sync_journal",
		Applied:       false,
	}
	if !apply {
		return report, nil
	}

	if err := s.withTx(func(tx *sql.Tx) error {
		return s.backfillProjectSyncMutationsTx(tx, project)
	}); err != nil {
		return CloudUpgradeRepairReport{}, fmt.Errorf("apply cloud upgrade repair: %w", err)
	}
	report.Applied = true
	_ = s.SaveCloudUpgradeState(CloudUpgradeState{
		Project:     project,
		Stage:       UpgradeStageRepairApplied,
		RepairClass: UpgradeRepairClassRepairable,
	})
	return report, nil
}

type cloudUpgradeLegacyMutationEvaluation struct {
	finding         CloudUpgradeLegacyMutationFinding
	hasIssue        bool
	repairedPayload string
	canRepair       bool
}

func (s *Store) DiagnoseCloudUpgradeLegacyMutations(project string) (CloudUpgradeLegacyMutationReport, error) {
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return CloudUpgradeLegacyMutationReport{Project: project}, nil
	}

	evaluations, err := s.evaluateCloudUpgradeLegacyMutations(project)
	if err != nil {
		return CloudUpgradeLegacyMutationReport{}, err
	}
	report := CloudUpgradeLegacyMutationReport{Project: project}
	for _, eval := range evaluations {
		if !eval.hasIssue {
			continue
		}
		report.Findings = append(report.Findings, eval.finding)
		if eval.canRepair {
			report.RepairableCount++
		} else {
			report.BlockedCount++
		}
	}
	return report, nil
}

// SyncMutationDirectoryRepairAction identifies a pending session payload repaired from local state.
type SyncMutationDirectoryRepairAction struct {
	Seq       int64  `json:"seq"`
	Project   string `json:"project"`
	EntityKey string `json:"entity_key"`
}

// RepairPendingSessionDirectories plans or applies only session directory backfills.
// It does not require cloud enrollment and leaves journal metadata unchanged.
func (s *Store) RepairPendingSessionDirectories(project string, apply bool) ([]SyncMutationDirectoryRepairAction, error) {
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	actions := make([]SyncMutationDirectoryRepairAction, 0)
	run := func(tx *sql.Tx) error {
		// Discover raw spellings even for a canonical --project filter. Exact
		// journal lookups must retain those spellings; ownership checks must not.
		var projects []string
		{
			rows, err := tx.Query(`SELECT DISTINCT project FROM sync_mutations WHERE target_key = ? AND disposition = ? AND acked_at IS NULL AND project != '' UNION SELECT DISTINCT s.project FROM sessions s JOIN sync_mutations m ON m.entity_key = s.id WHERE m.target_key = ? AND m.project = '' AND m.entity = 'session' AND m.op = 'upsert' AND m.disposition = ? AND m.acked_at IS NULL AND s.project != ''`, DefaultSyncTargetKey, SyncMutationDispositionPending, DefaultSyncTargetKey, SyncMutationDispositionPending)
			if err != nil {
				return err
			}
			for rows.Next() {
				var name string
				if err := rows.Scan(&name); err != nil {
					return errors.Join(err, rows.Close())
				}
				projects = append(projects, name)
			}
			err = rows.Err()
			if closeErr := rows.Close(); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
			if err != nil {
				return err
			}
		}
		// Blank journal owners are selected by their normalized local project
		// in listPendingProjectMutationsTx, so include each canonical spelling once.
		seen := make(map[string]bool, len(projects))
		for _, name := range projects {
			seen[name] = true
		}
		for _, name := range projects {
			canonical, _ := NormalizeProject(name)
			if canonical != "" && !seen[canonical] {
				projects = append(projects, canonical)
				seen[canonical] = true
			}
		}
		for _, name := range projects {
			canonical, _ := NormalizeProject(name)
			if canonical == "" || (project != "" && canonical != project) {
				continue
			}
			mutations, err := s.listPendingProjectMutationsTx(tx, name)
			if err != nil {
				return err
			}
			for _, mutation := range mutations {
				if mutation.Entity != SyncEntitySession || mutation.Op != SyncOpUpsert {
					continue
				}
				var body syncSessionPayload
				if decodeSyncPayload([]byte(mutation.Payload), &body) != nil || strings.TrimSpace(body.Directory) != "" || strings.TrimSpace(body.ID) == "" || body.ID != mutation.EntityKey {
					continue
				}
				if strings.TrimSpace(body.OwnershipMode) == SessionOwnershipProjectOwned {
					continue
				}
				var localProject, localMode string
				err := tx.QueryRow(`SELECT project, ifnull(ownership_mode, '') FROM sessions WHERE id = ?`, body.ID).Scan(&localProject, &localMode)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil {
					return err
				}
				if strings.TrimSpace(localMode) == SessionOwnershipProjectOwned {
					continue
				}
				normalizedLocalProject, _ := NormalizeProject(localProject)
				normalizedMutationProject, _ := NormalizeProject(mutation.Project)
				if normalizedLocalProject != canonical || (mutation.Project != "" && normalizedMutationProject != canonical) {
					continue
				}
				eval, err := s.evaluateCloudUpgradeLegacyMutationTx(tx, mutation)
				if err != nil {
					return err
				}
				if !eval.canRepair || eval.repairedPayload == "" {
					continue
				}
				if apply {
					if _, err := s.execHook(tx, `UPDATE sync_mutations SET payload = ?, project = ? WHERE seq = ? AND target_key = ? AND project = ? AND acked_at IS NULL AND disposition = ?`, eval.repairedPayload, canonical, mutation.Seq, DefaultSyncTargetKey, mutation.Project, SyncMutationDispositionPending); err != nil {
						return err
					}
				}
				actions = append(actions, SyncMutationDirectoryRepairAction{Seq: mutation.Seq, Project: canonical, EntityKey: mutation.EntityKey})
			}
		}
		return nil
	}
	var err error
	if apply {
		err = s.withTx(run)
	} else {
		err = s.withReadTx(run)
	}
	return actions, err
}

func (s *Store) applyCloudUpgradeLegacyMutationRepairs(project string) error {
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return nil
	}
	return s.withTx(func(tx *sql.Tx) error {
		mutations, err := s.listPendingProjectMutationsTx(tx, project)
		if err != nil {
			return err
		}
		for _, mutation := range mutations {
			eval, err := s.evaluateCloudUpgradeLegacyMutationTx(tx, mutation)
			if err != nil {
				return err
			}
			if !eval.hasIssue || !eval.canRepair || strings.TrimSpace(eval.repairedPayload) == "" {
				continue
			}
			if _, err := s.execHook(tx,
				`UPDATE sync_mutations SET payload = ?, project = ? WHERE target_key = ? AND project = ? AND seq = ? AND acked_at IS NULL AND disposition = ?`,
				eval.repairedPayload,
				project,
				DefaultSyncTargetKey,
				mutation.Project,
				mutation.Seq,
				SyncMutationDispositionPending,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) evaluateCloudUpgradeLegacyMutations(project string) ([]cloudUpgradeLegacyMutationEvaluation, error) {
	var evaluations []cloudUpgradeLegacyMutationEvaluation
	err := s.withReadTx(func(tx *sql.Tx) error {
		mutations, err := s.listPendingProjectMutationsTx(tx, project)
		if err != nil {
			return err
		}
		evaluations = make([]cloudUpgradeLegacyMutationEvaluation, 0, len(mutations))
		for _, mutation := range mutations {
			eval, err := s.evaluateCloudUpgradeLegacyMutationTx(tx, mutation)
			if err != nil {
				return err
			}
			evaluations = append(evaluations, eval)
		}
		return nil
	})
	return evaluations, err
}

// listPendingProjectMutationsTx returns the transportable pending journal rows a
// cloud upgrade still has to account for. Quarantined rows are excluded: they are
// already dispositioned local evidence, so counting them would keep the upgrade
// blocked forever with no remaining action an operator could take.
func (s *Store) listPendingProjectMutationsTx(tx *sql.Tx, project string) ([]SyncMutation, error) {
	rows, err := s.queryItHook(tx, `
		SELECT seq, target_key, entity, entity_key, op, payload, source, project, occurred_at, acked_at
		FROM sync_mutations
		WHERE target_key = ? AND project = ? AND acked_at IS NULL AND disposition = ?
		ORDER BY seq ASC
	`, DefaultSyncTargetKey, project, SyncMutationDispositionPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	mutations := make([]SyncMutation, 0)
	for rows.Next() {
		var m SyncMutation
		if err := rows.Scan(&m.Seq, &m.TargetKey, &m.Entity, &m.EntityKey, &m.Op, &m.Payload, &m.Source, &m.Project, &m.OccurredAt, &m.AckedAt); err != nil {
			return nil, err
		}
		mutations = append(mutations, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	// A blank journal project is attributable only through a matching local session.
	blankRows, err := tx.Query(`SELECT seq, target_key, entity, entity_key, op, payload, source, project, occurred_at, acked_at FROM sync_mutations WHERE target_key = ? AND project = '' AND entity = ? AND op = ? AND acked_at IS NULL AND disposition = ? ORDER BY seq`, DefaultSyncTargetKey, SyncEntitySession, SyncOpUpsert, SyncMutationDispositionPending)
	if err != nil {
		return nil, err
	}
	defer func() { _ = blankRows.Close() }()
	for blankRows.Next() {
		var m SyncMutation
		if err := blankRows.Scan(&m.Seq, &m.TargetKey, &m.Entity, &m.EntityKey, &m.Op, &m.Payload, &m.Source, &m.Project, &m.OccurredAt, &m.AckedAt); err != nil {
			return nil, err
		}
		var owner string
		err := tx.QueryRow(`SELECT project FROM sessions WHERE id = ?`, m.EntityKey).Scan(&owner)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		normalized, _ := NormalizeProject(owner)
		if strings.TrimSpace(normalized) == project {
			mutations = append(mutations, m)
			continue
		}
		if err == nil && strings.TrimSpace(normalized) != "" {
			continue
		}
		var body syncSessionPayload
		if decodeSyncPayload([]byte(m.Payload), &body) == nil {
			payloadProject, _ := NormalizeProject(body.Project)
			if strings.TrimSpace(payloadProject) == project {
				mutations = append(mutations, m)
			}
		}
	}
	if err := blankRows.Err(); err != nil {
		return nil, err
	}
	if err := blankRows.Close(); err != nil {
		return nil, err
	}
	sort.Slice(mutations, func(i, j int) bool { return mutations[i].Seq < mutations[j].Seq })
	return mutations, nil
}

func (s *Store) evaluateCloudUpgradeLegacyMutationTx(tx *sql.Tx, mutation SyncMutation) (cloudUpgradeLegacyMutationEvaluation, error) {
	entity := strings.TrimSpace(mutation.Entity)
	op := strings.TrimSpace(mutation.Op)
	payload := strings.TrimSpace(mutation.Payload)
	base := CloudUpgradeLegacyMutationFinding{
		Seq:       mutation.Seq,
		Entity:    entity,
		Op:        op,
		EntityKey: strings.TrimSpace(mutation.EntityKey),
		TargetKey: strings.TrimSpace(mutation.TargetKey),
		Project:   strings.TrimSpace(mutation.Project),
	}

	repairable := func(msg, hint string, repairedPayload string) cloudUpgradeLegacyMutationEvaluation {
		finding := base
		finding.Repairable = true
		finding.ReasonCode = UpgradeReasonRepairableLegacyMutationPayload
		finding.Message = msg
		finding.RepairHint = hint
		return cloudUpgradeLegacyMutationEvaluation{finding: finding, hasIssue: true, canRepair: true, repairedPayload: repairedPayload}
	}
	blocked := func(code, msg string) cloudUpgradeLegacyMutationEvaluation {
		finding := base
		finding.Repairable = false
		finding.ReasonCode = code
		finding.Message = msg
		return cloudUpgradeLegacyMutationEvaluation{finding: finding, hasIssue: true, canRepair: false}
	}
	ownerProject := base.Project
	if base.Project == "" {
		if entity != SyncEntitySession || op != SyncOpUpsert || base.EntityKey == "" {
			return blocked(UpgradeReasonBlockedLegacyMutationManual, "mutation project must be non-empty and canonical for cloud transport and cannot be inferred from authoritative local state"), nil
		}
		var owner string
		err := tx.QueryRow(`SELECT project FROM sessions WHERE id = ?`, base.EntityKey).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) || strings.TrimSpace(owner) == "" {
			return blocked(UpgradeReasonBlockedLegacyMutationManual, "mutation project must be non-empty and canonical for cloud transport and cannot be inferred from authoritative local state"), nil
		}
		if err != nil {
			return cloudUpgradeLegacyMutationEvaluation{}, err
		}
		ownerProject, _ = NormalizeProject(owner)
		ownerProject = strings.TrimSpace(ownerProject)
		if ownerProject == "" {
			return blocked(UpgradeReasonBlockedLegacyMutationManual, "mutation project must be non-empty and canonical for cloud transport and cannot be inferred from authoritative local state"), nil
		}
	} else if base.Project != mutation.Project {
		return blocked(UpgradeReasonBlockedLegacyMutationManual, "mutation project must be canonical"), nil
	}

	if payload == "" {
		return blocked(UpgradeReasonBlockedLegacyMutationManual, "legacy mutation payload is empty"), nil
	}

	supported := (entity == SyncEntitySession && (op == SyncOpUpsert || op == SyncOpDelete)) ||
		((entity == SyncEntityObservation || entity == SyncEntityPrompt) && (op == SyncOpUpsert || op == SyncOpDelete)) ||
		(entity == SyncEntityRelation && op == SyncOpUpsert)
	if !supported {
		return blocked(UpgradeReasonBlockedLegacyMutationManual, fmt.Sprintf("unsupported legacy mutation %q/%q", entity, op)), nil
	}

	switch entity {
	case SyncEntitySession:
		var body syncSessionPayload
		if err := decodeSyncPayload([]byte(payload), &body); err != nil {
			return blocked(UpgradeReasonBlockedLegacyMutationManual, fmt.Sprintf("decode session payload: %v", err)), nil
		}
		body.ID = strings.TrimSpace(body.ID)
		body.Directory = strings.TrimSpace(body.Directory)
		changed := false
		if mutation.Project == "" {
			if strings.TrimSpace(body.Project) != "" && strings.TrimSpace(body.Project) != ownerProject {
				return blocked(UpgradeReasonBlockedLegacyMutationManual, "session payload project conflicts with local session project"), nil
			}
			body.Project = ownerProject
			changed = true
		}
		if body.ID == "" && strings.TrimSpace(mutation.EntityKey) != "" {
			body.ID = strings.TrimSpace(mutation.EntityKey)
			changed = true
		}
		if body.ID == "" {
			return blocked(UpgradeReasonBlockedLegacyMutationManual, "session payload id is required"), nil
		}
		if strings.TrimSpace(mutation.EntityKey) != "" && strings.TrimSpace(mutation.EntityKey) != body.ID {
			return blocked(UpgradeReasonBlockedLegacyMutationManual, fmt.Sprintf("session entity_key %q does not match payload id %q", mutation.EntityKey, body.ID)), nil
		}
		if mutation.Project == "" && op == SyncOpUpsert && body.Directory != "" {
			var directory string
			if err := tx.QueryRow(`SELECT ifnull(directory, '') FROM sessions WHERE id = ?`, body.ID).Scan(&directory); err != nil {
				return cloudUpgradeLegacyMutationEvaluation{}, err
			}
			if strings.TrimSpace(directory) != body.Directory {
				return blocked(UpgradeReasonBlockedLegacyMutationManual, "session payload directory conflicts with local session directory"), nil
			}
		}
		if op == SyncOpUpsert && body.OwnershipMode == "" {
			var fields map[string]json.RawMessage
			if err := decodeSyncPayload([]byte(payload), &fields); err != nil {
				return cloudUpgradeLegacyMutationEvaluation{}, err
			}
			if _, explicit := fields["ownership_mode"]; !explicit {
				var dbMode, dbProject string
				err := tx.QueryRow(`SELECT ifnull(ownership_mode, ''), ifnull(project, '') FROM sessions WHERE id = ?`, body.ID).Scan(&dbMode, &dbProject)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return cloudUpgradeLegacyMutationEvaluation{}, err
				}
				if dbMode == SessionOwnershipProjectOwned {
					localProject, _ := NormalizeProject(dbProject)
					if localProject != ownerProject || (body.Project != "" && body.Project != ownerProject) {
						return blocked(UpgradeReasonBlockedLegacyMutationManual, "session payload project conflicts with local session project"), nil
					}
					body.OwnershipMode = dbMode
					changed = true
				}
			}
		}
		if op == SyncOpUpsert && body.OwnershipMode == SessionOwnershipProjectOwned {
			// Validate the raw directory so inferred ownership cannot turn null into blank.
			if err := validatePulledSessionDirectoryLocal([]byte(payload)); err != nil {
				return blocked(UpgradeReasonBlockedLegacyMutationManual, err.Error()), nil
			}
		}
		if op == SyncOpUpsert && body.Directory == "" && body.OwnershipMode != SessionOwnershipProjectOwned {
			var directory string
			err := tx.QueryRow(`SELECT ifnull(directory, '') FROM sessions WHERE id = ?`, body.ID).Scan(&directory)
			if errors.Is(err, sql.ErrNoRows) || strings.TrimSpace(directory) == "" {
				return blocked(UpgradeReasonBlockedLegacyMutationManual, "session payload directory is required and cannot be inferred from local state"), nil
			}
			if err != nil {
				return cloudUpgradeLegacyMutationEvaluation{}, err
			}
			body.Directory = strings.TrimSpace(directory)
			changed = true
		}
		if !changed {
			return cloudUpgradeLegacyMutationEvaluation{}, nil
		}
		encoded, err := json.Marshal(body)
		if err != nil {
			return cloudUpgradeLegacyMutationEvaluation{}, err
		}
		return repairable("session payload is missing required fields", "repair fills session id/directory from local sessions table", string(encoded)), nil

	case SyncEntityObservation:
		var body syncObservationPayload
		if err := decodeSyncPayload([]byte(payload), &body); err != nil {
			return blocked(UpgradeReasonBlockedLegacyMutationManual, fmt.Sprintf("decode observation payload: %v", err)), nil
		}
		body.SyncID = strings.TrimSpace(body.SyncID)
		body.SessionID = strings.TrimSpace(body.SessionID)
		body.Type = strings.TrimSpace(body.Type)
		body.Title = strings.TrimSpace(body.Title)
		body.Content = strings.TrimSpace(body.Content)
		body.Scope = strings.TrimSpace(body.Scope)
		changed := false
		if body.SyncID == "" && strings.TrimSpace(mutation.EntityKey) != "" {
			body.SyncID = strings.TrimSpace(mutation.EntityKey)
			changed = true
		}
		if body.SyncID == "" {
			return blocked(UpgradeReasonBlockedLegacyMutationManual, "observation payload sync_id is required"), nil
		}
		if strings.TrimSpace(mutation.EntityKey) != "" && strings.TrimSpace(mutation.EntityKey) != body.SyncID {
			return blocked(UpgradeReasonBlockedLegacyMutationManual, fmt.Sprintf("observation entity_key %q does not match payload sync_id %q", mutation.EntityKey, body.SyncID)), nil
		}
		if op == SyncOpUpsert {
			obs, err := s.getObservationBySyncIDTx(tx, body.SyncID, true)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return cloudUpgradeLegacyMutationEvaluation{}, err
			}
			if strings.TrimSpace(body.SessionID) == "" && obs != nil && strings.TrimSpace(obs.SessionID) != "" {
				body.SessionID = strings.TrimSpace(obs.SessionID)
				changed = true
			}
			if strings.TrimSpace(body.Type) == "" && obs != nil && strings.TrimSpace(obs.Type) != "" {
				body.Type = strings.TrimSpace(obs.Type)
				changed = true
			}
			if strings.TrimSpace(body.Title) == "" && obs != nil && strings.TrimSpace(obs.Title) != "" {
				body.Title = strings.TrimSpace(obs.Title)
				changed = true
			}
			if strings.TrimSpace(body.Content) == "" && obs != nil && strings.TrimSpace(obs.Content) != "" {
				body.Content = strings.TrimSpace(obs.Content)
				changed = true
			}
			if strings.TrimSpace(body.Scope) == "" && obs != nil && strings.TrimSpace(obs.Scope) != "" {
				body.Scope = strings.TrimSpace(obs.Scope)
				changed = true
			}
			missing := []string{}
			if strings.TrimSpace(body.SessionID) == "" {
				missing = append(missing, "session_id")
			}
			if strings.TrimSpace(body.Type) == "" {
				missing = append(missing, "type")
			}
			if strings.TrimSpace(body.Title) == "" {
				missing = append(missing, "title")
			}
			if strings.TrimSpace(body.Content) == "" {
				missing = append(missing, "content")
			}
			if strings.TrimSpace(body.Scope) == "" {
				missing = append(missing, "scope")
			}
			if len(missing) > 0 {
				return blocked(UpgradeReasonBlockedLegacyMutationManual, fmt.Sprintf("observation payload missing required upsert fields: %s", strings.Join(missing, ", "))), nil
			}
		}
		if !changed {
			return cloudUpgradeLegacyMutationEvaluation{}, nil
		}
		encoded, err := json.Marshal(body)
		if err != nil {
			return cloudUpgradeLegacyMutationEvaluation{}, err
		}
		return repairable("observation payload is missing required fields for canonical bootstrap", "repair fills missing observation fields from local observations table", string(encoded)), nil

	case SyncEntityPrompt:
		var body syncPromptPayload
		if err := decodeSyncPayload([]byte(payload), &body); err != nil {
			return blocked(UpgradeReasonBlockedLegacyMutationManual, fmt.Sprintf("decode prompt payload: %v", err)), nil
		}
		body.SyncID = strings.TrimSpace(body.SyncID)
		body.SessionID = strings.TrimSpace(body.SessionID)
		body.Content = strings.TrimSpace(body.Content)
		changed := false
		if body.SyncID == "" && strings.TrimSpace(mutation.EntityKey) != "" {
			body.SyncID = strings.TrimSpace(mutation.EntityKey)
			changed = true
		}
		if body.SyncID == "" {
			return blocked(UpgradeReasonBlockedLegacyMutationManual, "prompt payload sync_id is required"), nil
		}
		if strings.TrimSpace(mutation.EntityKey) != "" && strings.TrimSpace(mutation.EntityKey) != body.SyncID {
			return blocked(UpgradeReasonBlockedLegacyMutationManual, fmt.Sprintf("prompt entity_key %q does not match payload sync_id %q", mutation.EntityKey, body.SyncID)), nil
		}
		if op == SyncOpUpsert {
			var local syncPromptPayload
			err := tx.QueryRow(
				`SELECT sync_id, session_id, content, project, created_at, ifnull(source_inbox_id, '') FROM user_prompts WHERE sync_id = ? ORDER BY id DESC LIMIT 1`,
				body.SyncID,
			).Scan(&local.SyncID, &local.SessionID, &local.Content, &local.Project, &local.CreatedAt, &local.SourceInboxID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return cloudUpgradeLegacyMutationEvaluation{}, err
			}
			if strings.TrimSpace(body.SessionID) == "" && err == nil && strings.TrimSpace(local.SessionID) != "" {
				body.SessionID = strings.TrimSpace(local.SessionID)
				changed = true
			}
			if strings.TrimSpace(body.Content) == "" && err == nil && strings.TrimSpace(local.Content) != "" {
				body.Content = strings.TrimSpace(local.Content)
				changed = true
			}
			if body.SourceInboxID == "" && err == nil && local.SourceInboxID != "" {
				body.SourceInboxID = local.SourceInboxID
				changed = true
			}
			missing := []string{}
			if strings.TrimSpace(body.SessionID) == "" {
				missing = append(missing, "session_id")
			}
			if strings.TrimSpace(body.Content) == "" {
				missing = append(missing, "content")
			}
			if len(missing) > 0 {
				return blocked(UpgradeReasonBlockedLegacyMutationManual, fmt.Sprintf("prompt payload missing required upsert fields: %s", strings.Join(missing, ", "))), nil
			}
		}
		if !changed {
			return cloudUpgradeLegacyMutationEvaluation{}, nil
		}
		encoded, err := json.Marshal(body)
		if err != nil {
			return cloudUpgradeLegacyMutationEvaluation{}, err
		}
		return repairable("prompt payload is missing required fields for canonical bootstrap", "repair fills missing prompt fields from local prompts table", string(encoded)), nil

	case SyncEntityRelation:
		var body syncRelationPayload
		if err := decodeSyncPayload([]byte(payload), &body); err != nil {
			return blocked(UpgradeReasonBlockedLegacyMutationManual, fmt.Sprintf("decode relation payload: %v", err)), nil
		}
		body.SyncID = strings.TrimSpace(body.SyncID)
		body.SourceID = strings.TrimSpace(body.SourceID)
		body.TargetID = strings.TrimSpace(body.TargetID)
		body.Relation = strings.TrimSpace(body.Relation)
		body.JudgmentStatus = strings.TrimSpace(body.JudgmentStatus)
		body.Project = strings.TrimSpace(body.Project)
		changed := false
		if body.SyncID == "" && strings.TrimSpace(mutation.EntityKey) != "" {
			body.SyncID = strings.TrimSpace(mutation.EntityKey)
			changed = true
		}
		if body.SyncID == "" {
			return blocked(UpgradeReasonBlockedLegacyMutationManual, "relation payload sync_id is required"), nil
		}
		if strings.TrimSpace(mutation.EntityKey) != "" && strings.TrimSpace(mutation.EntityKey) != body.SyncID {
			return blocked(UpgradeReasonBlockedLegacyMutationManual, fmt.Sprintf("relation entity_key %q does not match payload sync_id %q", mutation.EntityKey, body.SyncID)), nil
		}

		type localRelationPayload struct {
			SyncID         string
			SourceID       string
			TargetID       string
			Relation       string
			Reason         sql.NullString
			Evidence       sql.NullString
			Confidence     sql.NullFloat64
			JudgmentStatus string
			MarkedByActor  sql.NullString
			MarkedByKind   sql.NullString
			MarkedByModel  sql.NullString
			SessionID      sql.NullString
			CreatedAt      string
			UpdatedAt      string
		}
		var local localRelationPayload
		err := tx.QueryRow(`
			SELECT ifnull(sync_id, ''), ifnull(source_id, ''), ifnull(target_id, ''), ifnull(relation, ''),
			       reason, evidence, confidence, ifnull(judgment_status, ''), marked_by_actor,
			       marked_by_kind, marked_by_model, session_id, ifnull(created_at, ''), ifnull(updated_at, '')
			FROM memory_relations
			WHERE sync_id = ?
			ORDER BY id DESC LIMIT 1
		`, body.SyncID).Scan(
			&local.SyncID, &local.SourceID, &local.TargetID, &local.Relation,
			&local.Reason, &local.Evidence, &local.Confidence, &local.JudgmentStatus,
			&local.MarkedByActor, &local.MarkedByKind, &local.MarkedByModel, &local.SessionID,
			&local.CreatedAt, &local.UpdatedAt,
		)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return cloudUpgradeLegacyMutationEvaluation{}, err
		}
		if err == nil {
			if body.SourceID == "" && strings.TrimSpace(local.SourceID) != "" {
				body.SourceID = strings.TrimSpace(local.SourceID)
				changed = true
			}
			if body.TargetID == "" && strings.TrimSpace(local.TargetID) != "" {
				body.TargetID = strings.TrimSpace(local.TargetID)
				changed = true
			}
			if body.Relation == "" && strings.TrimSpace(local.Relation) != "" {
				body.Relation = strings.TrimSpace(local.Relation)
				changed = true
			}
			if body.Reason == nil && local.Reason.Valid {
				v := local.Reason.String
				body.Reason = &v
				changed = true
			}
			if body.Evidence == nil && local.Evidence.Valid {
				v := local.Evidence.String
				body.Evidence = &v
				changed = true
			}
			if body.Confidence == nil && local.Confidence.Valid {
				v := local.Confidence.Float64
				body.Confidence = &v
				changed = true
			}
			if body.JudgmentStatus == "" && strings.TrimSpace(local.JudgmentStatus) != "" {
				body.JudgmentStatus = strings.TrimSpace(local.JudgmentStatus)
				changed = true
			}
			if (body.MarkedByActor == nil || strings.TrimSpace(*body.MarkedByActor) == "") && local.MarkedByActor.Valid && strings.TrimSpace(local.MarkedByActor.String) != "" {
				v := strings.TrimSpace(local.MarkedByActor.String)
				body.MarkedByActor = &v
				changed = true
			}
			if (body.MarkedByKind == nil || strings.TrimSpace(*body.MarkedByKind) == "") && local.MarkedByKind.Valid && strings.TrimSpace(local.MarkedByKind.String) != "" {
				v := strings.TrimSpace(local.MarkedByKind.String)
				body.MarkedByKind = &v
				changed = true
			}
			if body.MarkedByModel == nil && local.MarkedByModel.Valid {
				v := local.MarkedByModel.String
				body.MarkedByModel = &v
				changed = true
			}
			if body.SessionID == nil && local.SessionID.Valid {
				v := local.SessionID.String
				body.SessionID = &v
				changed = true
			}
			if strings.TrimSpace(body.CreatedAt) == "" && strings.TrimSpace(local.CreatedAt) != "" {
				body.CreatedAt = strings.TrimSpace(local.CreatedAt)
				changed = true
			}
			if strings.TrimSpace(body.UpdatedAt) == "" && strings.TrimSpace(local.UpdatedAt) != "" {
				body.UpdatedAt = strings.TrimSpace(local.UpdatedAt)
				changed = true
			}
		}
		if body.Project == "" && strings.TrimSpace(mutation.Project) != "" {
			body.Project = strings.TrimSpace(mutation.Project)
			changed = true
		}
		missing := []string{}
		if body.SourceID == "" {
			missing = append(missing, "source_id")
		}
		if body.TargetID == "" {
			missing = append(missing, "target_id")
		}
		if body.Relation == "" {
			missing = append(missing, "relation")
		}
		if body.JudgmentStatus == "" {
			missing = append(missing, "judgment_status")
		}
		if body.MarkedByActor == nil || strings.TrimSpace(*body.MarkedByActor) == "" {
			missing = append(missing, "marked_by_actor")
		}
		if body.MarkedByKind == nil || strings.TrimSpace(*body.MarkedByKind) == "" {
			missing = append(missing, "marked_by_kind")
		}
		if body.Project == "" {
			missing = append(missing, "project")
		}
		if len(missing) > 0 {
			return blocked(UpgradeReasonBlockedLegacyMutationManual, fmt.Sprintf("relation payload missing required upsert fields: %s", strings.Join(missing, ", "))), nil
		}
		if !changed {
			return cloudUpgradeLegacyMutationEvaluation{}, nil
		}
		encoded, err := json.Marshal(body)
		if err != nil {
			return cloudUpgradeLegacyMutationEvaluation{}, err
		}
		return repairable("relation payload is missing required fields for canonical bootstrap", "repair fills missing relation fields from local memory_relations table and mutation project", string(encoded)), nil
	}

	return cloudUpgradeLegacyMutationEvaluation{}, nil
}

func (s *Store) cloudUpgradeManualActionReport(project string) (bool, CloudUpgradeRepairReport, error) {
	targetKey := DefaultSyncTargetKey
	if project != "" {
		targetKey = fmt.Sprintf("%s:%s", DefaultSyncTargetKey, project)
	}
	state, err := s.GetSyncState(targetKey)
	if err != nil {
		return false, CloudUpgradeRepairReport{}, fmt.Errorf("read sync state for cloud upgrade repair: %w", err)
	}
	if state == nil {
		return false, CloudUpgradeRepairReport{}, nil
	}
	reasonCode := strings.TrimSpace(derefString(state.ReasonCode))
	if reasonCode == "" {
		return false, CloudUpgradeRepairReport{}, nil
	}

	reasonMap := map[string]string{
		"auth_required":      "upgrade_policy_auth_required",
		"policy_forbidden":   "upgrade_policy_forbidden",
		"cloud_config_error": "upgrade_policy_cloud_config_error",
	}
	repairReasonCode, requiresManualAction := reasonMap[reasonCode]
	if !requiresManualAction {
		return false, CloudUpgradeRepairReport{}, nil
	}
	reasonMessage := strings.TrimSpace(derefString(state.ReasonMessage))
	if reasonMessage == "" {
		reasonMessage = "cloud policy/auth precondition must be resolved before repair"
	}
	return true, CloudUpgradeRepairReport{
		Class:      UpgradeRepairClassPolicy,
		ReasonCode: repairReasonCode,
		Message:    fmt.Sprintf("manual-action-required: %s", reasonMessage),
		Applied:    false,
	}, nil
}

func (s *Store) projectSyncBackfillRequired(project string) (bool, error) {
	var missing int
	err := s.db.QueryRow(`
		SELECT EXISTS(
			SELECT 1
			FROM sessions sess
			WHERE sess.project = ?
			  AND NOT EXISTS (
				SELECT 1 FROM sync_mutations sm
				WHERE sm.target_key = ?
				  AND sm.entity = ?
				  AND sm.entity_key = sess.id
				  AND sm.source = ?
				  AND sm.disposition IN ('pending', 'quarantined')
			  )
			UNION ALL
			SELECT 1
			FROM observations obs
			LEFT JOIN sessions sess ON sess.id = obs.session_id
			WHERE (
				ifnull(obs.project, '') = ?
				OR (ifnull(obs.project, '') = '' AND ifnull(sess.project, '') = ?)
			)
			  AND obs.deleted_at IS NULL
			  AND NOT EXISTS (
				SELECT 1 FROM sync_mutations sm
				WHERE sm.target_key = ?
				  AND sm.entity = ?
				  AND sm.entity_key = obs.sync_id
				  AND sm.source = ?
				  AND sm.disposition IN ('pending', 'quarantined')
			  )
			UNION ALL
			SELECT 1
			FROM sync_delete_tombstones tombstone
			WHERE tombstone.project = ? AND `+syncDeleteTombstoneNeedsBackfill("tombstone")+`
		)
	`, project, DefaultSyncTargetKey, SyncEntitySession, SyncSourceLocal, project, project, DefaultSyncTargetKey, SyncEntityObservation, SyncSourceLocal, project, DefaultSyncTargetKey, SyncOpDelete, SyncSourceLocal).Scan(&missing)
	if err != nil {
		return false, fmt.Errorf("detect project sync metadata gaps: %w", err)
	}
	return missing == 1, nil
}

func normalizeUpgradeStage(stage string) string {
	stage = strings.TrimSpace(strings.ToLower(stage))
	switch stage {
	case UpgradeStagePlanned,
		UpgradeStageDoctorReady,
		UpgradeStageDoctorBlocked,
		UpgradeStageRepairApplied,
		UpgradeStageBootstrapEnrolled,
		UpgradeStageBootstrapPushed,
		UpgradeStageBootstrapVerified,
		UpgradeStageRolledBack:
		return stage
	default:
		return UpgradeStagePlanned
	}
}

func normalizeUpgradeRepairClass(class string) string {
	class = strings.TrimSpace(strings.ToLower(class))
	switch class {
	case UpgradeRepairClassNone,
		UpgradeRepairClassReady,
		UpgradeRepairClassRepairable,
		UpgradeRepairClassBlocked,
		UpgradeRepairClassPolicy:
		return class
	default:
		return UpgradeRepairClassNone
	}
}

const observationsFTSDefinition = `
	CREATE VIRTUAL TABLE observations_fts USING fts5(
		title,
		content,
		tool_name,
		type,
		project,
		topic_key,
		tokenize='trigram remove_diacritics 1',
		content='observations',
		content_rowid='id'
	);
`

const promptsFTSDefinition = `
	CREATE VIRTUAL TABLE prompts_fts USING fts5(
		content,
		project,
		tokenize='trigram remove_diacritics 1',
		content='user_prompts',
		content_rowid='id'
	);
`

const observationsFTSTriggers = `
	CREATE TRIGGER obs_fts_insert AFTER INSERT ON observations
	WHEN new.deleted_at IS NULL BEGIN
		INSERT INTO observations_fts(rowid, title, content, tool_name, type, project, topic_key)
		VALUES (new.id, new.title, new.content, new.tool_name, new.type, new.project, new.topic_key);
	END;

	CREATE TRIGGER obs_fts_delete BEFORE DELETE ON observations
	WHEN old.deleted_at IS NULL BEGIN
		DELETE FROM observations_fts WHERE rowid = old.id;
	END;

	CREATE TRIGGER obs_fts_update BEFORE UPDATE ON observations
	WHEN old.deleted_at IS NULL BEGIN
		DELETE FROM observations_fts WHERE rowid = old.id;
	END;

	CREATE TRIGGER obs_fts_update_insert AFTER UPDATE ON observations
	WHEN new.deleted_at IS NULL BEGIN
		INSERT INTO observations_fts(rowid, title, content, tool_name, type, project, topic_key)
		VALUES (new.id, new.title, new.content, new.tool_name, new.type, new.project, new.topic_key);
	END;
`

const promptsFTSTriggers = `
	CREATE TRIGGER prompt_fts_insert AFTER INSERT ON user_prompts BEGIN
		INSERT INTO prompts_fts(rowid, content, project)
		VALUES (new.id, new.content, new.project);
	END;

	CREATE TRIGGER prompt_fts_delete BEFORE DELETE ON user_prompts BEGIN
		DELETE FROM prompts_fts WHERE rowid = old.id;
	END;

	CREATE TRIGGER prompt_fts_update BEFORE UPDATE ON user_prompts BEGIN
		DELETE FROM prompts_fts WHERE rowid = old.id;
	END;

	CREATE TRIGGER prompt_fts_update_insert AFTER UPDATE ON user_prompts BEGIN
		INSERT INTO prompts_fts(rowid, content, project)
		VALUES (new.id, new.content, new.project);
	END;
`

// migrateFTS upgrades older FTS tables and trigger definitions together. The
// external-content rows must be removed before their source rows change; using
// ordinary DELETE statements in BEFORE triggers avoids the trigram tokenizer's
// unsafe special FTS5 'delete' command on recent SQLite versions.
func (s *Store) migrateFTS() error {
	return s.withTx(func(tx *sql.Tx) error {
		observationsOK, err := ftsTableMatches(tx, "observations_fts", []string{"title", "content", "tool_name", "type", "project", "topic_key"}, "observations")
		if err != nil {
			return fmt.Errorf("inspect observations fts: %w", err)
		}
		promptsOK, err := ftsTableMatches(tx, "prompts_fts", []string{"content", "project"}, "user_prompts")
		if err != nil {
			return fmt.Errorf("inspect prompts fts: %w", err)
		}

		triggerDefinitions := s.readFTSTriggerDefinitions(tx)
		observationsRebuild := !observationsOK || !ftsTriggersMatch(triggerDefinitions, map[string][]string{
			"obs_fts_insert":        {"afterinsertonobservations", "whennew.deleted_atisnull"},
			"obs_fts_delete":        {"beforedeleteonobservations", "whenold.deleted_atisnull", "deletefromobservations_ftswhererowid=old.id"},
			"obs_fts_update":        {"beforeupdateonobservations", "whenold.deleted_atisnull", "deletefromobservations_ftswhererowid=old.id"},
			"obs_fts_update_insert": {"afterupdateonobservations", "whennew.deleted_atisnull"},
		})
		promptsRebuild := !promptsOK || !ftsTriggersMatch(triggerDefinitions, map[string][]string{
			"prompt_fts_insert":        {"afterinsertonuser_prompts"},
			"prompt_fts_delete":        {"beforedeleteonuser_prompts", "deletefromprompts_ftswhererowid=old.id"},
			"prompt_fts_update":        {"beforeupdateonuser_prompts", "deletefromprompts_ftswhererowid=old.id"},
			"prompt_fts_update_insert": {"afterupdateonuser_prompts"},
		})

		if observationsRebuild {
			if _, err := s.execHook(tx, `
				DROP TRIGGER IF EXISTS obs_fts_insert;
				DROP TRIGGER IF EXISTS obs_fts_update_insert;
				DROP TRIGGER IF EXISTS obs_fts_update;
				DROP TRIGGER IF EXISTS obs_fts_delete;
				DROP TABLE IF EXISTS observations_fts;
			`+observationsFTSDefinition+observationsFTSTriggers+`
				INSERT INTO observations_fts(rowid, title, content, tool_name, type, project, topic_key)
				SELECT id, title, content, tool_name, type, project, topic_key
				FROM observations
				WHERE deleted_at IS NULL;
			`); err != nil {
				return fmt.Errorf("rebuild observations fts: %w", err)
			}
		}

		if promptsRebuild {
			if _, err := s.execHook(tx, `
				DROP TRIGGER IF EXISTS prompt_fts_insert;
				DROP TRIGGER IF EXISTS prompt_fts_update_insert;
				DROP TRIGGER IF EXISTS prompt_fts_update;
				DROP TRIGGER IF EXISTS prompt_fts_delete;
				DROP TABLE IF EXISTS prompts_fts;
			`+promptsFTSDefinition+promptsFTSTriggers+`
				INSERT INTO prompts_fts(rowid, content, project)
				SELECT id, content, project FROM user_prompts;
			`); err != nil {
				return fmt.Errorf("rebuild prompts fts: %w", err)
			}
		}
		return nil
	})
}

func ftsTableMatches(tx *sql.Tx, table string, expectedColumns []string, contentTable string) (bool, error) {
	var ddl string
	err := tx.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&ddl)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	rows, err := tx.Query(`SELECT name FROM pragma_table_xinfo(?) WHERE hidden = 0 ORDER BY cid`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		columns = append(columns, name)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if !slices.Equal(columns, expectedColumns) {
		return false, nil
	}

	normalized := normalizeFTSSQL(ddl)
	return strings.Contains(normalized, "createvirtualtable"+table+"usingfts5(") &&
		strings.Contains(normalized, "tokenize='trigramremove_diacritics1'") &&
		strings.Contains(normalized, "content='"+contentTable+"'") &&
		strings.Contains(normalized, "content_rowid='id'"), nil
}

// readFTSTriggerDefinitions snapshots both trigger groups in the migration
// transaction. An unreadable or partial snapshot is invalid, retaining the
// existing mismatch-and-repair behavior for trigger inspection failures.
func (s *Store) readFTSTriggerDefinitions(tx *sql.Tx) map[string]string {
	rows, err := s.queryItHook(tx, `SELECT name, sql FROM sqlite_master
		WHERE type = 'trigger' AND (name GLOB 'obs_fts_*' OR name GLOB 'prompt_fts_*')`)
	if err != nil {
		return nil
	}
	definitions := make(map[string]string, 8)
	for rows.Next() {
		var name, ddl string
		if err := rows.Scan(&name, &ddl); err != nil {
			_ = rows.Close()
			return nil
		}
		definitions[name] = ddl
	}
	if err := closeRowsWithError(rows, rows.Err()); err != nil {
		return nil
	}
	return definitions
}

func ftsTriggersMatch(definitions map[string]string, expected map[string][]string) bool {
	for name, fragments := range expected {
		ddl, ok := definitions[name]
		if !ok {
			return false
		}
		normalized := normalizeFTSSQL(ddl)
		for _, fragment := range fragments {
			if !strings.Contains(normalized, fragment) {
				return false
			}
		}
	}
	return true
}

func normalizeFTSSQL(ddl string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, ddl)
}

// ─── Sessions ────────────────────────────────────────────────────────────────

// LocalSessionProvenance returns the persisted owner and whether this store
// independently created the session. An unknown or absent row is never eligible
// for automatic cloud registration; project ownership alone is not proof.
func (s *Store) LocalSessionProvenance(id string) (owner string, eligible bool, err error) {
	var creationProject sql.NullString
	err = s.db.QueryRow(`SELECT ifnull(project,''), local_creation_project FROM sessions WHERE id=?`, id).Scan(&owner, &creationProject)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return owner, creationProject.Valid && creationProject.String != "" && owner == creationProject.String, nil
}

func (s *Store) CreateSession(id, project, directory string) error {
	return s.CreateSessionWithOwnershipMode(id, project, directory, SessionOwnershipShared)
}

// CreateSessionWithOwnershipMode creates a session with an explicit persisted
// ownership policy. CreateSession remains the compatibility wrapper for shared
// runtime sessions.
func (s *Store) CreateSessionWithOwnershipMode(id, project, directory, mode string, evidence ...*ProjectProvenance) error {
	var provenance *ProjectProvenance
	if len(evidence) != 0 {
		provenance = evidence[0]
	}
	if err := provenance.Validate(); err != nil {
		return err
	}
	if err := validateSessionID(id); err != nil {
		return err
	}
	if !validSessionOwnershipMode(mode) {
		return fmt.Errorf("%w %q", ErrInvalidSessionOwnershipMode, mode)
	}
	// Normalize project name before storing
	project, _ = NormalizeProject(project)
	if strings.TrimSpace(project) == "" {
		return ErrProjectRequired
	}

	return s.withTx(func(tx *sql.Tx) error {
		existingProject, existingMode, found, err := sessionOwnershipTx(tx, id)
		if err != nil {
			return err
		}
		if found {
			if mode == SessionOwnershipProjectOwned && existingProject != "" && existingProject != project {
				return &SessionProjectConflictError{SessionID: id, OwnerProject: existingProject, RequestedProject: project}
			}
			if err := sessionProjectWriteError(id, existingProject, existingMode, project); err != nil {
				return err
			}
		}
		if err := s.createSessionTx(tx, id, project, directory, mode); err != nil {
			return err
		}
		if !found {
			if err := captureProjectProvenanceTx(tx, "session", id, provenance); err != nil {
				return err
			}
		}
		var persisted Session
		// sessions.project is read through ifnull() because a database upgraded from
		// the schema where the column was nullable still carries rows that identify no
		// project, and no migration rewrites them.
		if err := tx.QueryRow(`SELECT id, ifnull(project, ''), ifnull(ownership_mode, ''), directory, started_at, ended_at, summary FROM sessions WHERE id = ?`, id).Scan(
			&persisted.ID, &persisted.Project, &persisted.OwnershipMode, &persisted.Directory, &persisted.StartedAt, &persisted.EndedAt, &persisted.Summary,
		); err != nil {
			return err
		}
		return s.enqueueSyncMutationTx(tx, SyncEntitySession, persisted.ID, SyncOpUpsert, syncSessionPayload{
			ID:            persisted.ID,
			Project:       persisted.Project,
			OwnershipMode: persisted.OwnershipMode,
			Directory:     persisted.Directory,
			StartedAt:     persisted.StartedAt,
			EndedAt:       persisted.EndedAt,
			Summary:       persisted.Summary,
		})
	})
}

// ResolveManualSession registers an independent project-owned fallback session.
// Keep the legacy ID when possible, but never claim a session owned by another
// project. A separate deterministic namespace avoids interpreting the hash as
// a legacy manual-save project suffix in diagnostics and ownership backfills.
func (s *Store) ResolveManualSession(project, directory string, evidence ...*ProjectProvenance) (string, error) {
	project, _ = NormalizeProject(project)
	id := manualSessionIDPrefix + project
	err := s.CreateSessionWithOwnershipMode(id, project, directory, SessionOwnershipProjectOwned, evidence...)
	if err == nil {
		return id, nil
	}
	var conflict *SessionProjectConflictError
	if !errors.As(err, &conflict) {
		return "", err
	}
	digest := sha256.Sum256([]byte(project))
	id = "manual-fallback-" + hex.EncodeToString(digest[:])
	if err := s.CreateSessionWithOwnershipMode(id, project, directory, SessionOwnershipProjectOwned, evidence...); err != nil {
		return "", err
	}
	return id, nil
}

// runtimeSessionLeaseDuration bounds local runtime-session liveness. It is not
// synchronized and never changes a session's terminal state.
const runtimeSessionLeaseDuration = "+30 minutes"

// StartSession registers a shared runtime session or renews its local lease.
func (s *Store) StartSession(id, project, directory string) error {
	return s.StartSessionWithOwnershipMode(id, project, directory, SessionOwnershipShared)
}

// StartSessionWithOwnershipMode registers a runtime session or renews its local
// lease. It preserves the existing session identity and refuses to reopen an
// ended session; EndSession remains terminal truth.
func (s *Store) StartSessionWithOwnershipMode(id, project, directory, mode string) error {
	return s.startSessionRegistration(id, project, directory, mode, false, nil, false, nil, nil, nil)
}

// StartSessionWithOwnershipModeTimed records database-stage timings without
// changing session-registration behavior.
func (s *Store) StartSessionWithOwnershipModeTimed(id, project, directory, mode string, timings *WriteTimings) error {
	return s.startSessionRegistration(id, project, directory, mode, false, nil, false, timings, nil, nil)
}

// ResumeSessionWithOwnershipMode atomically selects and registers a live runtime
// identity. Ended rows remain terminal; ordinary and MCP registrations do not opt in.
func (s *Store) ResumeSessionWithOwnershipMode(id, project, directory, mode string) (string, error) {
	return s.ResumeSessionWithOwnershipModeTimed(id, project, directory, mode, nil)
}

// ResumeSessionWithOwnershipModeTimed records database-stage timings without
// changing runtime-session continuation selection.
func (s *Store) ResumeSessionWithOwnershipModeTimed(id, project, directory, mode string, timings *WriteTimings) (string, error) {
	effective := id
	err := s.startSessionRegistration(id, project, directory, mode, true, &effective, false, timings, nil, nil)
	if err != nil {
		return "", err
	}
	return effective, nil
}

// ErrSessionIsolationConflict refuses reuse of a runtime-bound or shared identity as a satellite.
var ErrSessionIsolationConflict = errors.New("isolated session registration requires an empty directory; existing runtime-bound sessions cannot be reused")

// RegisterIsolatedSession atomically validates the root and selected continuation
// before any ownership repair, sync mutation, or lease renewal. It never clears
// a nonblank directory and uses project-owned registration rules with no directory.
// An existing shared row is refused whatever produced it (runtime registration,
// Cloud pull or local import), because isolated registration never changes a
// persisted ownership mode and a shared lease would accept cross-project writes.
func (s *Store) RegisterIsolatedSession(id, project string, resume bool) (string, error) {
	return s.RegisterIsolatedSessionTimed(id, project, resume, nil)
}

// RegisterIsolatedSessionTimed records database-stage timings without changing
// isolated-session validation or persistence.
func (s *Store) RegisterIsolatedSessionTimed(id, project string, resume bool, timings *WriteTimings) (string, error) {
	effective := id
	if err := s.startSessionRegistration(id, project, "", SessionOwnershipProjectOwned, resume, &effective, true, timings, nil, nil); err != nil {
		return "", err
	}
	return effective, nil
}

// sessions.id uses SQLite's default BINARY collation: ':' follows ASCII '9'.
const continuationSessionsQuery = `SELECT id, ended_at FROM sessions WHERE id >= ? AND id < ? ORDER BY id`
const liveContinuationSessionsQuery = `SELECT id, ended_at FROM sessions WHERE id >= ? AND id < ? AND ended_at IS NULL ORDER BY id`

// continuationSessionTx selects the lowest numeric live continuation, or the
// next ordinal after all numeric suffixes if the caller can allocate one.
// Literal prefix comparison avoids SQL wildcard interpretation. Arbitrary
// precision ordinals impose no restart cap.
func continuationSessionTx(ctx context.Context, tx *sql.Tx, root string, allocate bool) (string, error) {
	var endedAt *string
	err := tx.QueryRowContext(ctx, `SELECT ended_at FROM sessions WHERE id = ?`, root).Scan(&endedAt)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && endedAt == nil) {
		return root, nil
	}
	if err != nil {
		return "", err
	}
	prefix := root + ":resume:"
	query := liveContinuationSessionsQuery
	if allocate {
		query = continuationSessionsQuery
	}
	rows, err := tx.QueryContext(ctx, query, prefix+"0", prefix+":")
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	max := big.NewInt(1)
	var liveOrdinal *big.Int
	liveID := ""
	for rows.Next() {
		var id string
		var ended *string
		if err := rows.Scan(&id, &ended); err != nil {
			return "", err
		}
		if !strings.HasPrefix(id, prefix) {
			continue
		}
		suffix := strings.TrimPrefix(id, prefix)
		if suffix == "" || strings.IndexFunc(suffix, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
			continue
		}
		n, ok := new(big.Int).SetString(suffix, 10)
		if !ok {
			continue
		}
		if allocate && n.Cmp(max) > 0 {
			max.Set(n)
		}
		if ended == nil && (liveOrdinal == nil || n.Cmp(liveOrdinal) < 0) {
			liveOrdinal, liveID = n, id
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if liveID != "" {
		// The normal registration checks this selected identity's ownership;
		// a conflict must be returned, never skipped by advancing the ordinal.
		return liveID, nil
	}
	if !allocate {
		return "", sql.ErrNoRows
	}
	return prefix + max.Add(max, big.NewInt(1)).String(), nil
}

var errSessionRegistrationNeedsDirectory = errors.New("session registration needs directory resolution")

// TryRefreshProjectOwnedSession renews a complete, live project-owned registration.
// A false result leaves registration to the caller's normal directory-aware path.
func (s *Store) TryRefreshProjectOwnedSession(ctx context.Context, id, project string, timings *WriteTimings) (bool, error) {
	project, _ = NormalizeProject(project)
	if validateSessionID(id) != nil || project == "" {
		return false, nil
	}
	const eligible = `SELECT directory FROM sessions
		WHERE id = ? AND project = ? AND ownership_mode = ? AND ended_at IS NULL
		AND ifnull(trim(directory, ?), '') <> ''`
	args := []any{id, project, SessionOwnershipProjectOwned, sqlWhitespaceTrimSet}
	var directory string
	// This read avoids reserving a writer for requests that need Git. The row
	// can change before the writer lock is acquired, so check it again there.
	if err := s.db.QueryRowContext(ctx, eligible, args...).Scan(&directory); err != nil || strings.TrimSpace(directory) == "" {
		return false, ctx.Err()
	}
	err := s.withWriteTimings(timings, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, eligible, args...).Scan(&directory); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errSessionRegistrationNeedsDirectory
			}
			return err
		}
		if strings.TrimSpace(directory) == "" {
			return errSessionRegistrationNeedsDirectory
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// The UPSERT preserves the eligible row's nonblank identity, so
		// there is no caller directory to resolve or identity repair to sync.
		return s.startSessionTx(tx, id, project, "", SessionOwnershipProjectOwned)
	})
	if errors.Is(err, errSessionRegistrationNeedsDirectory) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) startSessionRegistration(id, project, directory, mode string, resume bool, effective *string, isolated bool, timings *WriteTimings, provenance *ProjectProvenance, managed *managedRuntimeAdmission) error {
	if err := provenance.Validate(); err != nil {
		return err
	}
	if err := validateSessionID(id); err != nil {
		return err
	}
	if !validSessionOwnershipMode(mode) {
		return fmt.Errorf("%w %q", ErrInvalidSessionOwnershipMode, mode)
	}
	project, _ = NormalizeProject(project)
	if strings.TrimSpace(project) == "" {
		return ErrProjectRequired
	}

	claimed := false
	root := id
	err := s.withWriteTimings(timings, func(tx *sql.Tx) error {
		// withTx may retry its callback. Only the outcome of a committed
		// attempt may become the terminal response.
		claimed = false
		id = root
		var resumeScope *Session
		validateIsolation := func(sessionID string) error {
			if !isolated {
				return nil
			}
			var existingDirectory, existingMode string
			err := tx.QueryRow(`SELECT ifnull(directory, ''), ifnull(ownership_mode, '') FROM sessions WHERE id = ?`, sessionID).Scan(&existingDirectory, &existingMode)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if strings.TrimSpace(existingDirectory) != "" {
				return fmt.Errorf("%w: %q", ErrSessionIsolationConflict, sessionID)
			}
			if strings.TrimSpace(existingMode) == SessionOwnershipShared {
				return fmt.Errorf("%w: %q has shared ownership", ErrSessionIsolationConflict, sessionID)
			}
			return nil
		}
		if err := validateIsolation(root); err != nil {
			return err
		}
		if resume {
			// Validate terminal root ownership before looking up any continuation.
			// A compatible suffix cannot bypass the requested identity's owner.
			var endedAt *string
			var rootDirectory, rootMode string
			err := tx.QueryRow(`SELECT ended_at, ifnull(directory, ''), ifnull(ownership_mode, '') FROM sessions WHERE id = ?`, root).Scan(&endedAt, &rootDirectory, &rootMode)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil && endedAt != nil {
				owner, ownerMode, _, err := sessionOwnershipTx(tx, root)
				if err != nil {
					return err
				}
				if err := sessionRegistrationProjectError(root, owner, ownerMode, project, mode); err != nil {
					if errors.Is(err, ErrSessionOwnershipMismatch) {
						return &SessionProjectConflictError{SessionID: root, OwnerProject: owner, RequestedProject: project}
					}
					return err
				}
				// Preserve the root's binding for new continuations, but only after
				// validating the caller's original project and ownership request.
				// Incomplete legacy and isolated identities retain their old paths.
				if !isolated && owner != "" && strings.TrimSpace(rootDirectory) != "" && validSessionOwnershipMode(strings.TrimSpace(rootMode)) {
					resumeScope = &Session{Project: owner, Directory: rootDirectory, OwnershipMode: strings.TrimSpace(rootMode)}
				}
				if mode == SessionOwnershipProjectOwned && owner == "" {
					_, foreignOwner, err := foreignRecordOwnerTx(tx, root, project)
					if err != nil {
						return err
					}
					if foreignOwner != "" {
						return &SessionProjectConflictError{SessionID: root, OwnerProject: foreignOwner, RequestedProject: project}
					}
				}
			}
			id, err = continuationSessionTx(context.Background(), tx, root, true)
			if err != nil {
				return err
			}
			*effective = id
		}
		if managed != nil && managed.scope.EffectiveID != "" && id != managed.scope.EffectiveID {
			return ErrRuntimeSessionEffectiveIDMismatch
		}
		if id != root {
			if err := validateIsolation(id); err != nil {
				return err
			}
		}
		existingProject, existingMode, found, err := sessionOwnershipTx(tx, id)
		if err != nil {
			return err
		}
		identityRepaired := !found
		if found && mode == SessionOwnershipProjectOwned && existingProject == "" {
			var endedAt *string
			if err := tx.QueryRow(`SELECT ended_at FROM sessions WHERE id = ?`, id).Scan(&endedAt); err != nil {
				return err
			}
			if endedAt != nil {
				if managed != nil {
					return ErrSessionAlreadyEnded
				}
				// Preserve the same child-ownership invariant as write adoption.
				_, foreignOwner, err := foreignRecordOwnerTx(tx, id, project)
				if err != nil {
					return err
				}
				if foreignOwner != "" {
					return &SessionProjectConflictError{SessionID: id, OwnerProject: foreignOwner, RequestedProject: project}
				}
				// This transaction already holds the writer reservation. Commit
				// ownership and its audit mutation before reporting terminality.
				res, err := s.execHook(tx, `UPDATE sessions SET project = ?, ownership_mode = ? WHERE id = ? AND ended_at IS NOT NULL AND ifnull(trim(project, ?), '') = ''`, project, mode, id, sqlWhitespaceTrimSet)
				if err != nil {
					return err
				}
				rows, err := res.RowsAffected()
				if err != nil {
					return err
				}
				if rows != 1 {
					return fmt.Errorf("ended legacy session ownership claim lost for %q", id)
				}
				var persisted Session
				if err := tx.QueryRow(`SELECT id, ifnull(project, ''), ifnull(ownership_mode, ''), directory, started_at, ended_at, summary FROM sessions WHERE id = ?`, id).Scan(
					&persisted.ID, &persisted.Project, &persisted.OwnershipMode, &persisted.Directory, &persisted.StartedAt, &persisted.EndedAt, &persisted.Summary,
				); err != nil {
					return err
				}
				if err := s.enqueueSyncMutationTx(tx, SyncEntitySession, id, SyncOpUpsert, syncSessionPayload{
					ID: persisted.ID, Project: persisted.Project, OwnershipMode: persisted.OwnershipMode,
					Directory: persisted.Directory, StartedAt: persisted.StartedAt,
					EndedAt: persisted.EndedAt, Summary: persisted.Summary,
				}); err != nil {
					return err
				}
				claimed = true
				return nil
			}
		}
		if found {
			if err := sessionRegistrationProjectError(id, existingProject, existingMode, project, mode); err != nil {
				if resume && id != root {
					return &SessionProjectConflictError{SessionID: id, OwnerProject: existingProject, RequestedProject: project}
				}
				return err
			}
			var existingDirectory string
			if err := tx.QueryRow(`SELECT ifnull(directory, '') FROM sessions WHERE id = ?`, id).Scan(&existingDirectory); err != nil {
				return err
			}
			identityRepaired = existingProject == "" || existingMode == "" || (existingMode != SessionOwnershipProjectOwned && strings.TrimSpace(existingDirectory) == "") || (strings.TrimSpace(existingDirectory) == "" && strings.TrimSpace(directory) != "")
		}
		// Never rewrite or skip an already-selected continuation. Resolve/end
		// still reject any existing scope mismatch rather than repairing data.
		registrationProject, registrationDirectory, registrationMode := project, directory, mode
		if !found && resumeScope != nil {
			registrationProject, registrationDirectory, registrationMode = resumeScope.Project, resumeScope.Directory, resumeScope.OwnershipMode
		}
		if err := s.startSessionTx(tx, id, registrationProject, registrationDirectory, registrationMode); err != nil {
			return err
		}
		if managed != nil {
			selected := *managed
			selected.scope.EffectiveID = id
			if err := s.admitManagedRuntimeTx(tx, &selected); err != nil {
				return err
			}
			managed.generation = selected.generation
		}
		if !found && (provenance == nil || !provenance.rootRegistrationOnly || id == root) {
			if err := captureProjectProvenanceTx(tx, "session", id, provenance); err != nil {
				return err
			}
		}
		if !identityRepaired {
			return nil
		}
		var persisted Session
		// sessions.project is read through ifnull() because a database upgraded from
		// the schema where the column was nullable still carries rows that identify no
		// project, and no migration rewrites them.
		if err := tx.QueryRow(`SELECT id, ifnull(project, ''), ifnull(ownership_mode, ''), directory, started_at, ended_at, summary FROM sessions WHERE id = ?`, id).Scan(
			&persisted.ID, &persisted.Project, &persisted.OwnershipMode, &persisted.Directory, &persisted.StartedAt, &persisted.EndedAt, &persisted.Summary,
		); err != nil {
			return err
		}
		return s.enqueueSyncMutationTx(tx, SyncEntitySession, persisted.ID, SyncOpUpsert, syncSessionPayload{
			ID:            persisted.ID,
			Project:       persisted.Project,
			OwnershipMode: persisted.OwnershipMode,
			Directory:     persisted.Directory,
			StartedAt:     persisted.StartedAt,
			EndedAt:       persisted.EndedAt,
			Summary:       persisted.Summary,
		})
	})
	if err != nil {
		return err
	}
	if claimed {
		return ErrSessionAlreadyEnded
	}
	return nil
}

// ErrRuntimeSessionScopeConflict refuses runtime-root reuse outside its binding.
var ErrRuntimeSessionScopeConflict = errors.New("runtime session scope conflict")

// ErrRuntimeSessionEffectiveIDMismatch means the live session differs from the caller's expectation.
var ErrRuntimeSessionEffectiveIDMismatch = errors.New("runtime session effective ID mismatch")

var errRuntimeSessionNeedsWorktree = errors.New("runtime session needs worktree verification")

func runtimeSessionTx(ctx context.Context, tx *sql.Tx, root, project, directory, mode string) (string, error) {
	return runtimeSessionTxWithScopeCheck(ctx, tx, root, project, directory, mode, func(scope string, _ bool) error {
		matches := projectpkg.RuntimeWorktreeDirectoryContext(ctx, scope) == projectpkg.RuntimeWorktreeDirectoryContext(ctx, directory)
		if err := ctx.Err(); err != nil {
			return err
		}
		if !matches {
			return ErrRuntimeSessionScopeConflict
		}
		return nil
	})
}

func runtimeSessionTxWithScopeCheck(ctx context.Context, tx *sql.Tx, root, project, directory, mode string, checkScope func(string, bool) error) (string, error) {
	if err := validateSessionID(root); err != nil {
		return "", err
	}
	if !validSessionOwnershipMode(mode) {
		return "", ErrInvalidSessionOwnershipMode
	}
	project, _ = NormalizeProject(project)
	if project == "" {
		return "", ErrProjectRequired
	}
	validate := func(id string, live bool) error {
		var owner, ownership, scope string
		var ended *string
		if err := tx.QueryRowContext(ctx, `SELECT ifnull(project, ''), ifnull(ownership_mode, ''), ifnull(directory, ''), ended_at FROM sessions WHERE id = ?`, id).Scan(&owner, &ownership, &scope, &ended); err != nil {
			return err
		}
		owner, _ = NormalizeProject(strings.TrimSpace(owner))
		ownership = strings.TrimSpace(ownership)
		if sessionRegistrationProjectError(id, owner, ownership, project, mode) != nil || ownership != mode || strings.TrimSpace(directory) == "" || strings.TrimSpace(scope) == "" {
			return ErrRuntimeSessionScopeConflict
		}
		if err := checkScope(scope, live); err != nil {
			return err
		}
		if live && ended != nil {
			return sql.ErrNoRows
		}
		return nil
	}
	if err := validate(root, false); err != nil {
		return "", err
	}
	id, err := continuationSessionTx(ctx, tx, root, false)
	if err != nil {
		return "", err
	}
	if err := validate(id, true); err != nil {
		return "", err
	}
	return id, nil
}

// ResolveRuntimeSessionWithOwnershipMode reads the authoritative live binding;
// unlike resume registration it cannot create or advance a continuation.
func (s *Store) ResolveRuntimeSessionWithOwnershipMode(root, project, directory, mode string) (string, error) {
	var id string
	err := s.withTx(func(tx *sql.Tx) error {
		var err error
		id, err = runtimeSessionTx(context.Background(), tx, root, project, directory, mode)
		return err
	})
	return id, err
}

// ResolveRuntimeSessionFromDirectoryContext resolves a caller's directory
// before checking the stored scope. If Git confirms that the input is already
// a worktree root, reuse that proof for two identical scopes in one snapshot.
func (s *Store) ResolveRuntimeSessionFromDirectoryContext(ctx context.Context, root, project, directory, mode string) (string, error) {
	resolved, found := projectpkg.InspectRuntimeWorktreeDirectory(ctx, directory)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if found && resolved == directory {
		id, err := s.readRuntimeSessionSnapshot(ctx, root, project, directory, mode, func(scope string, _ bool) error {
			if scope != directory {
				return errRuntimeSessionNeedsWorktree
			}
			return nil
		})
		if err != errRuntimeSessionNeedsWorktree {
			return id, err
		}
	}
	return s.ResolveRuntimeSessionWithOwnershipModeContext(ctx, root, project, resolved, mode)
}

// ResolveRuntimeSessionWithOwnershipModeContext verifies filesystem scopes
// outside SQLite and returns the live binding from the final read snapshot.
func (s *Store) ResolveRuntimeSessionWithOwnershipModeContext(ctx context.Context, root, project, directory, mode string) (string, error) {
	type scopeCheck struct {
		directory string
		effective bool
	}
	worktrees := make(map[string]string, 3)
	verified := make(map[scopeCheck]bool, 2)
	resolve := func(path string) (string, bool) {
		if resolved, ok := worktrees[path]; ok {
			return resolved, true
		}
		resolved, found := projectpkg.InspectRuntimeWorktreeDirectory(ctx, path)
		// A Git timeout or failure may be transient. Keep the historical
		// fallback for this comparison without caching it for the next one.
		if found {
			worktrees[path] = resolved
		}
		return resolved, found
	}
	for checks := 0; ; checks++ {
		var pending scopeCheck
		id, err := s.readRuntimeSessionSnapshot(ctx, root, project, directory, mode, func(scope string, live bool) error {
			key := scopeCheck{directory: scope, effective: live}
			if verified[key] {
				return nil
			}
			pending = key
			return errRuntimeSessionNeedsWorktree
		})
		if err != errRuntimeSessionNeedsWorktree {
			return id, err
		}
		// Root scope comes first, before scanning any continuations. Reopen
		// the snapshot after checking a scope so concurrent ends or rebinds
		// cannot pass on an earlier SQLite view. At most two scopes can qualify.
		if checks == 2 {
			return "", ErrRuntimeSessionScopeConflict
		}
		storedRoot, storedFound := resolve(pending.directory)
		requestedRoot, requestedFound := resolve(directory)
		if cancellation := ctx.Err(); cancellation != nil {
			return "", cancellation
		}
		if storedRoot != requestedRoot {
			return "", ErrRuntimeSessionScopeConflict
		}
		verified[pending] = true
		if storedFound && requestedFound {
			pending.effective = !pending.effective
			verified[pending] = true
		}
	}
}

func (s *Store) readRuntimeSessionSnapshot(ctx context.Context, root, project, directory, mode string, checkScope func(string, bool) error) (string, error) {
	var id string
	err := s.withReadTxContext(ctx, func(tx *sql.Tx) error {
		var err error
		id, err = runtimeSessionTxWithScopeCheck(ctx, tx, root, project, directory, mode, checkScope)
		return err
	})
	if cancellation := ctx.Err(); cancellation != nil {
		return "", cancellation
	}
	return id, err
}

// EndRuntimeSession resolves and ends within one writer reservation. Generic
// EndSession retains its exact-ID behavior for all existing callers.
func (s *Store) EndRuntimeSession(root, project, directory, mode, summary string) (string, error) {
	return s.endRuntimeSession(root, project, directory, mode, summary, "")
}

// EndRuntimeSessionIfCurrent ends the authorized live session only if it matches expectedID.
func (s *Store) EndRuntimeSessionIfCurrent(root, project, directory, mode, summary, expectedID string) (string, error) {
	if err := validateSessionID(expectedID); err != nil {
		return "", err
	}
	return s.endRuntimeSession(root, project, directory, mode, summary, expectedID)
}

func (s *Store) endRuntimeSession(root, project, directory, mode, summary, expectedID string) (string, error) {
	var id string
	err := s.withTx(func(tx *sql.Tx) error {
		currentID, err := runtimeSessionTx(context.Background(), tx, root, project, directory, mode)
		if err != nil {
			return err
		}
		if expectedID != "" && currentID != expectedID {
			return ErrRuntimeSessionEffectiveIDMismatch
		}
		if err := requireUnmanagedRuntimeCloseTx(tx, currentID); err != nil {
			return err
		}
		id = currentID
		return s.endSessionOperation(id, summary)(tx)
	})
	return id, err
}

func (s *Store) EndSession(id string, summary string) error {
	if err := validateSessionID(id); err != nil {
		return err
	}
	return s.withTx(s.endSessionOperation(id, summary))
}

func (s *Store) endSessionOperation(id, summary string) func(*sql.Tx) error {
	return s.endSessionSummaryOperation(id, nullableString(summary))
}

// endSessionSummaryOperation also accepts a nullable persisted value so finalization
// can preserve the legacy summary column exactly, including an empty string.
func (s *Store) endSessionSummaryOperation(id string, summary any) func(*sql.Tx) error {
	return func(tx *sql.Tx) error {
		res, err := s.execHook(tx,
			`UPDATE sessions SET ended_at = datetime('now'), summary = ? WHERE id = ?`,
			summary, id,
		)
		if err != nil {
			return err
		}
		rows, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if rows == 0 {
			return nil
		}

		var startedAt, endedAt string
		var project, directory, mode string
		var storedSummary *string
		// sessions.project is read through ifnull() because a database upgraded from
		// the schema where the column was nullable still carries rows that identify no
		// project, and no migration rewrites them.
		if err := tx.QueryRow(
			`SELECT ifnull(project, ''), ifnull(ownership_mode, ''), directory, started_at, ended_at, summary FROM sessions WHERE id = ?`,
			id,
		).Scan(&project, &mode, &directory, &startedAt, &endedAt, &storedSummary); err != nil {
			return err
		}

		return s.enqueueSyncMutationTx(tx, SyncEntitySession, id, SyncOpUpsert, syncSessionPayload{
			ID:            id,
			Project:       project,
			OwnershipMode: mode,
			Directory:     directory,
			StartedAt:     startedAt,
			EndedAt:       &endedAt,
			Summary:       storedSummary,
		})
	}
}

func (s *Store) GetSession(id string) (*Session, error) {
	return s.GetSessionContext(context.Background(), id)
}

// GetSessionContext reads a session using the caller's context.
func (s *Store) GetSessionContext(ctx context.Context, id string) (*Session, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, project, ifnull(ownership_mode, ''), directory, started_at, ended_at, summary, runtime_lease_expires_at FROM sessions WHERE id = ?`, id,
	)
	var sess Session
	// A database upgraded from the schema where sessions.project was nullable
	// still carries NULL ownership, so the column must be read as nullable or
	// every caller that inspects a legacy session dies on an opaque scan error.
	var project sql.NullString
	if err := row.Scan(&sess.ID, &project, &sess.OwnershipMode, &sess.Directory, &sess.StartedAt, &sess.EndedAt, &sess.Summary, &sess.RuntimeLeaseExpiresAt); err != nil {
		return nil, err
	}
	sess.Project = project.String
	return &sess, nil
}

// activeRuntimeSessionWindow bounds how far back a session's last recorded
// activity may be before it stops counting as a resolution candidate. It is
// deliberately generous: excluding a session that is still in use would send
// its writes to the manual-save fallback, which is worse than briefly keeping
// a dead row as a candidate.
const activeRuntimeSessionWindow = "-7 days"

// MostRecentActiveSession resolves the active (un-ended) session for a project
// from the persisted sessions table. It returns the session ID and ok=true when
// such a session exists, or ok=false when none does.
//
// This is the cross-process resolution that fixes issue #386: the SessionStart
// hook registers a UUID session via the HTTP server (POST /sessions) in one
// process, while mem_save runs in the separate MCP (stdio) process. The two
// share only the SQLite store, so the active session must be read from disk —
// never from in-memory state.
//
// Candidate rules:
//   - Scope to the (normalized) project.
//   - Scope to the current runtime directory.
//   - Require ended_at IS NULL — ended sessions are never returned.
//   - A nonblank runtime lease is authoritative: return it only while it is
//     valid and unexpired. Expired or malformed leases are excluded.
//   - A live lease suppresses unleased legacy candidates in its directory only.
//     Where no live lease exists, preserve the legacy effective-activity window:
//     the latest observation, falling back to started_at, must be recent.
//   - Exclude manual-save and manual-fallback sessions; those
//     are created by the fallback path itself and must not be resolved as "the
//     active session", which would make resolution circular.
//
// ActiveRuntimeSessions returns active, non-manual sessions for a project and
// runtime directories. The directories narrow candidates; callers must not
// treat them as session identity. Selection is read-only: it never ends or
// repairs historical rows.
func (s *Store) ActiveRuntimeSessions(project string, directories ...string) ([]string, error) {
	project, _ = NormalizeProject(project)
	if project == "" {
		return nil, nil
	}
	directorySet := make(map[string]struct{}, len(directories))
	for _, directory := range directories {
		if directory != "" {
			directorySet[directory] = struct{}{}
		}
	}
	if len(directorySet) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(directorySet)+1)
	args = append(args, project)
	placeholders := make([]string, 0, len(directorySet))
	for directory := range directorySet {
		placeholders = append(placeholders, "?")
		args = append(args, directory)
	}

	rows, err := s.queryHook(s.db, `
		WITH runtime_candidates AS (
			SELECT s.id,
			       s.directory,
			       s.runtime_lease_expires_at,
			       COALESCE(MAX(o.created_at), s.started_at) AS effective_activity
			FROM sessions s
			LEFT JOIN observations o ON o.session_id = s.id
			WHERE LOWER(s.project) = ?
			  AND s.directory IN (`+strings.Join(placeholders, ", ")+`)
			  AND s.ended_at IS NULL
			  AND s.id NOT LIKE 'manual-save%'
			  AND s.id NOT LIKE 'manual-fallback-%'
			GROUP BY s.id
		), live_leased_directories AS (
			SELECT directory
			FROM runtime_candidates
			WHERE runtime_lease_expires_at IS NOT NULL
			  AND runtime_lease_expires_at <> ''
			  AND datetime(runtime_lease_expires_at) > datetime('now')
			GROUP BY directory
		)
		SELECT candidate.id
		FROM runtime_candidates candidate
		WHERE (candidate.runtime_lease_expires_at IS NOT NULL
		       AND candidate.runtime_lease_expires_at <> ''
		       AND datetime(candidate.runtime_lease_expires_at) > datetime('now'))
		   OR ((candidate.runtime_lease_expires_at IS NULL OR candidate.runtime_lease_expires_at = '')
		       AND candidate.effective_activity >= datetime('now', '`+activeRuntimeSessionWindow+`')
		       AND NOT EXISTS (
				SELECT 1
				FROM live_leased_directories live
				WHERE live.directory = candidate.directory
			   ))
		ORDER BY candidate.id
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

// A database upgraded from the schema where sessions.project was nullable still
// carries rows that identify no project, so the column is read through ifnull():
// an unscoped listing reads every session row and must not die on one of them.
func (s *Store) RecentSessions(project string, limit int) ([]SessionSummary, error) {
	return s.recentSessions(context.Background(), project, limit)
}

func (s *Store) recentSessions(ctx context.Context, project string, limit int) ([]SessionSummary, error) {
	// Normalize project filter for case-insensitive matching
	project, _ = NormalizeProject(project)

	if limit <= 0 {
		limit = 5
	}

	query := `
		SELECT s.id, ifnull(s.project, ''), s.started_at, s.ended_at, s.summary,
		       COUNT(o.id) as observation_count
		FROM sessions s
		LEFT JOIN observations o ON o.session_id = s.id AND o.deleted_at IS NULL
		WHERE 1=1
	`
	args := []any{}

	if project != "" {
		query += " AND LOWER(s.project) = ?"
		args = append(args, project)
	}

	query += " GROUP BY s.id ORDER BY MAX(datetime(COALESCE(o.created_at, s.started_at))) DESC, s.id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.queryContextSection(ctx, s.db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []SessionSummary
	for rows.Next() {
		var ss SessionSummary
		if err := rows.Scan(&ss.ID, &ss.Project, &ss.StartedAt, &ss.EndedAt, &ss.Summary, &ss.ObservationCount); err != nil {
			return nil, err
		}
		results = append(results, ss)
	}
	return results, rows.Err()
}

// AllSessions returns recent sessions ordered by most recent first (for TUI browsing).
// A database upgraded from the schema where sessions.project was nullable still
// carries rows that identify no project, so the column is read through ifnull():
// an unscoped listing reads every session row and must not die on one of them.
func (s *Store) AllSessions(project string, limit int) ([]SessionSummary, error) {
	if limit <= 0 {
		limit = 50
	}

	query := `
		SELECT s.id, ifnull(s.project, ''), s.started_at, s.ended_at, s.summary,
		       COUNT(o.id) as observation_count
		FROM sessions s
		LEFT JOIN observations o ON o.session_id = s.id AND o.deleted_at IS NULL
		WHERE 1=1
	`
	args := []any{}

	if project != "" {
		query += " AND s.project = ?"
		args = append(args, project)
	}

	query += " GROUP BY s.id ORDER BY MAX(datetime(COALESCE(o.created_at, s.started_at))) DESC, s.id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []SessionSummary
	for rows.Next() {
		var ss SessionSummary
		if err := rows.Scan(&ss.ID, &ss.Project, &ss.StartedAt, &ss.EndedAt, &ss.Summary, &ss.ObservationCount); err != nil {
			return nil, err
		}
		results = append(results, ss)
	}
	return results, rows.Err()
}

// AllObservations returns recent observations ordered by most recent first (for TUI browsing).
func (s *Store) AllObservations(project, scope string, limit int) ([]Observation, error) {
	if limit <= 0 {
		limit = s.cfg.MaxContextResults
	}

	query := `
		SELECT ` + observationSelectColumns + `
		FROM observations o
		WHERE o.deleted_at IS NULL
	`
	args := []any{}

	if project != "" {
		query += " AND o.project = ?"
		args = append(args, project)
	}
	if scope != "" {
		query += " AND o.scope = ?"
		args = append(args, normalizeScope(scope))
	}

	query += " ORDER BY datetime(o.created_at) DESC, o.id DESC LIMIT ?"
	args = append(args, limit)

	return s.queryObservations(query, args...)
}

// SessionObservations returns all observations for a specific session.
func (s *Store) SessionObservations(sessionID string, limit int) ([]Observation, error) {
	if limit <= 0 {
		limit = 200
	}

	query := `
		SELECT ` + observationSelectColumns + `
		FROM observations
		WHERE session_id = ? AND deleted_at IS NULL
		ORDER BY created_at ASC
		LIMIT ?
	`
	return s.queryObservations(query, sessionID, limit)
}

// ─── Observations ────────────────────────────────────────────────────────────

// ValidateObservationTitle is the one definition of "an observation has a
// usable title", shared by every write path so the CLI, MCP and HTTP entry
// points can reject a titleless write before they create a session or open a
// transaction. It mirrors what ValidateSyncMutationPayload requires of an
// observation upsert: cloud sync rejects a payload whose title is empty, and
// because the mutation queue is an ordered log, one rejected row blocks every
// later mutation for the same project.
func ValidateObservationTitle(title string) error {
	if strings.TrimSpace(title) == "" {
		return ErrObservationTitleRequired
	}
	return nil
}

// observationSaveFingerprint returns a stable, canonical fingerprint of the
// effect-bearing inputs for an observation save. It must include every input
// that would change the persisted state if it differed, and it must be
// computed from normalized request fields, before resolving session ownership.
func observationSaveFingerprint(p AddObservationParams, title, content, project, scope, topicKey string, extra ...string) string {
	h := sha256.New()
	var length [8]byte
	for _, v := range append([]string{p.SessionID, p.Type, title, content, p.ToolName, project, scope, topicKey}, extra...) {
		binary.BigEndian.PutUint64(length[:], uint64(len(v)))
		h.Write(length[:])
		h.Write([]byte(v))
	}
	return "v1:" + hex.EncodeToString(h.Sum(nil))
}

// GetObservationSaveResult returns the committed observation ID for a previous
// observation save operation, if any. It is intended for clients that lost the
// response and want to recover without replaying the write. A zero result with
// a nil error means no operation was recorded. ErrObservationOperationExpired
// means the operation is retained but its observation was deleted, so it must
// not be replayed.
func (s *Store) GetObservationSaveResult(operationID string) (observationID int64, err error) {
	if operationID == "" {
		return 0, nil
	}
	var nullableID sql.NullInt64
	err = s.db.QueryRow(
		`SELECT o.id
		 FROM observation_save_operations AS operation
		 LEFT JOIN observations AS o ON o.id = operation.observation_id AND o.deleted_at IS NULL
		 WHERE operation.operation_id = ?`,
		operationID,
	).Scan(&nullableID)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !nullableID.Valid {
		return 0, ErrObservationOperationExpired
	}
	return nullableID.Int64, nil
}

// ObservationOperationRecorded is a cheap existence probe for the operation
// ledger. It returns true when any row exists for the operation ID, including
// tombstones left by hard deletion, so callers can short-circuit session
// ownership pre-validation for committed operations.
func (s *Store) ObservationOperationRecorded(operationID string) (bool, error) {
	if operationID == "" {
		return false, nil
	}
	var exists bool
	err := s.db.QueryRow(
		`SELECT 1 FROM observation_save_operations WHERE operation_id = ? LIMIT 1`,
		operationID,
	).Scan(&exists)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// recordObservationSaveOperationTx persists the idempotent operation ledger row
// when an operation ID was supplied, then enqueues the sync mutation for the
// observation. It is called from every success path inside AddObservation so
// that the ledger is written in the same transaction as the observation.
func (s *Store) recordObservationSaveOperationTx(tx *sql.Tx, operationID, fingerprint string, observationID int64, obs *Observation) error {
	if operationID != "" {
		if _, err := s.execHook(tx,
			`INSERT INTO observation_save_operations (operation_id, fingerprint, observation_id)
				 VALUES (?, ?, ?)`,
			operationID, fingerprint, observationID,
		); err != nil {
			return fmt.Errorf("record observation save operation: %w", err)
		}
	}
	return s.enqueueSyncMutationTx(tx, SyncEntityObservation, obs.SyncID, SyncOpUpsert, observationPayloadFromObservation(obs))
}

// AddObservation preserves the legacy ID-only API for callers that do not need
// to distinguish a new save from an exact operation replay.
func (s *Store) AddObservation(p AddObservationParams) (int64, error) {
	result, err := s.AddObservationWithResult(p)
	return result.ID, err
}

func (s *Store) prepareObservationBody(p AddObservationParams) (string, string, error) {
	// Strip <private>...</private> tags before persisting ANYTHING.
	title := stripPrivateTags(p.Title)
	content, _ := s.prepareStoredContent(p.Content)

	// The title guard runs on the post-strip title so redaction cannot turn a
	// valid title into an empty one behind our back. Persisting a titleless
	// observation also enqueues a cloud upsert that the sync validators reject,
	// which blocks every later mutation for the project (#459).
	if err := ValidateObservationTitle(title); err != nil {
		return "", "", err
	}
	if content == "" {
		return "", "", ErrObservationContentRequired
	}
	return title, content, nil
}

// AddObservationWithResult persists an observation or returns an exact replay
// outcome from the operation ledger in the same transaction.
func (s *Store) AddObservationWithResult(p AddObservationParams) (AddObservationResult, error) {
	if err := p.ProjectProvenance.Validate(); err != nil {
		return AddObservationResult{}, err
	}
	p.Project, _ = NormalizeProject(p.Project)
	title, content, err := s.prepareObservationBody(p)
	if err != nil {
		return AddObservationResult{}, err
	}
	return s.addPreparedObservation(p, title, content)
}

func (s *Store) addPreparedObservation(p AddObservationParams, title, content string) (AddObservationResult, error) {
	scope := normalizeScope(p.Scope)
	normHash := hashNormalized(content)
	topicKey := normalizeTopicKey(p.TopicKey)
	fingerprint := observationSaveFingerprint(p, title, content, p.Project, scope, topicKey)

	var observationID int64
	replayed := false
	err := s.withWriteTimings(p.Timings, func(tx *sql.Tx) error {
		replayed = false
		var managedConfirmed bool
		if p.managedRuntime != nil {
			if err := s.ensureManagedRuntimeWriteColumns(tx); err != nil {
				return err
			}
			var err error
			managedConfirmed, err = p.managedRuntime.intentState(tx, p.OperationID, managedObservationFingerprint(p, title, content, scope, topicKey))
			if err != nil {
				return err
			}
		}
		// If the caller supplied an operation ID, check for a committed result first
		// so a replay can return the original outcome without repeating mutations.
		// The check runs inside the transaction so it races safely with concurrent
		// commits of the same operation.
		if p.OperationID != "" {
			var committedID sql.NullInt64
			var committedFingerprint string
			err := tx.QueryRow(
				`SELECT o.id, operation.fingerprint
				 FROM observation_save_operations AS operation
				 LEFT JOIN observations AS o ON o.id = operation.observation_id AND o.deleted_at IS NULL
				 WHERE operation.operation_id = ?`,
				p.OperationID,
			).Scan(&committedID, &committedFingerprint)
			if err == nil {
				if p.managedRuntime != nil && !managedConfirmed {
					return ErrObservationOperationConflict
				}
				if !strings.HasPrefix(committedFingerprint, "v1:") {
					return ErrObservationOperationExpired
				}
				if committedFingerprint == fingerprint {
					if !committedID.Valid {
						return ErrObservationOperationExpired
					}
					observationID = committedID.Int64
					replayed = true
					return nil
				}
				return ErrObservationOperationConflict
			}
			if err != sql.ErrNoRows {
				return err
			}
			if p.managedRuntime == nil {
				if err := rejectManagedUpdateOperation(tx, p.OperationID); err != nil {
					return err
				}
			}
		}
		if p.managedRuntime != nil {
			if _, err := s.execHook(tx, "UPDATE managed_runtime_writes SET confirmed=1, observation_payload=NULL WHERE operation_id=?", p.OperationID); err != nil {
				return err
			}
		}
		{
			// Only a genuinely new save may adopt an unowned legacy session.
			resolved, err := s.resolveWriteProjectTx(tx, p.SessionID, p.Project)
			if err != nil {
				return err
			}
			p.Project = resolved
		}
		var obs *Observation
		if topicKey != "" {
			var existingID int64
			err := tx.QueryRow(
				`SELECT id FROM observations
				 WHERE topic_key = ?
				   AND ifnull(project, '') = ifnull(?, '')
				   AND scope = ?
				   AND ifnull(org, '') = ifnull(?, '')
				   AND deleted_at IS NULL
				 ORDER BY datetime(updated_at) DESC, datetime(created_at) DESC
				 LIMIT 1`,
				topicKey, nullableString(p.Project), scope, nullableString(p.Org),
			).Scan(&existingID)
			if err == nil {
				// Capture the pre-overwrite state before the topic_key upsert
				// rewrites it in place (#184).
				prev, err := s.getObservationTx(tx, existingID)
				if err != nil {
					return err
				}
				if err := s.captureObservationVersionTx(tx, prev); err != nil {
					return err
				}
				if _, err := s.execHook(tx,
					`UPDATE observations
					 SET session_id = ?,
					     type = ?,
					     title = ?,
					     content = ?,
					     tool_name = ?,
					     org = ?,
					     topic_key = ?,
					     normalized_hash = ?,
					     revision_count = revision_count + 1,
					     last_seen_at = datetime('now'),
					     updated_at = ?
					 WHERE id = ?`,
					p.SessionID,
					p.Type,
					title,
					content,
					nullableString(p.ToolName),
					nullableString(p.Org),
					nullableString(topicKey),
					normHash,
					Now(),
					existingID,
				); err != nil {
					return err
				}
				obs, err = s.getObservationTx(tx, existingID)
				if err != nil {
					return err
				}
				observationID = existingID
				return s.recordObservationSaveOperationTx(tx, p.OperationID, fingerprint, observationID, obs)
			}
			if err != sql.ErrNoRows {
				return err
			}
		}

		window := dedupeWindowExpression(s.cfg.DedupeWindow)
		var existingID int64
		err := tx.QueryRow(
			`SELECT id FROM observations
			 WHERE normalized_hash = ?
			   AND ifnull(project, '') = ifnull(?, '')
			   AND scope = ?
			   AND ifnull(org, '') = ifnull(?, '')
			   AND type = ?
			   AND title = ?
			   AND deleted_at IS NULL
			   AND datetime(created_at) >= datetime('now', ?)
			 ORDER BY created_at DESC
			 LIMIT 1`,
			normHash, nullableString(p.Project), scope, nullableString(p.Org), p.Type, title, window,
		).Scan(&existingID)
		if err == nil {
			if _, err := s.execHook(tx,
				`UPDATE observations
				 SET duplicate_count = duplicate_count + 1,
				     last_seen_at = datetime('now'),
				     updated_at = ?
				 WHERE id = ?`,
				Now(),
				existingID,
			); err != nil {
				return err
			}
			obs, err = s.getObservationTx(tx, existingID)
			if err != nil {
				return err
			}
			observationID = existingID
			return s.recordObservationSaveOperationTx(tx, p.OperationID, fingerprint, observationID, obs)
		}
		if err != sql.ErrNoRows {
			return err
		}

		observationID, err = s.insertObservationTx(tx, p, title, content, scope, topicKey, normHash)
		if err != nil {
			return err
		}
		if err := captureProjectProvenanceTx(tx, "observation", strconv.FormatInt(observationID, 10), p.ProjectProvenance); err != nil {
			return err
		}

		obs, err = s.getObservationTx(tx, observationID)
		if err != nil {
			return err
		}
		return s.recordObservationSaveOperationTx(tx, p.OperationID, fingerprint, observationID, obs)
	})
	if err != nil {
		return AddObservationResult{}, err
	}
	return AddObservationResult{ID: observationID, Replayed: replayed}, nil
}

func (s *Store) RecentObservations(project, scope string, limit int) ([]Observation, error) {
	// Normalize project filter for case-insensitive matching
	project, _ = NormalizeProject(project)

	if limit <= 0 {
		limit = s.cfg.MaxContextResults
	}

	query := `
		SELECT ` + observationSelectColumns + `
		FROM observations o
		WHERE o.deleted_at IS NULL
	`
	args := []any{}

	if project != "" {
		query += " AND LOWER(o.project) = ?"
		args = append(args, project)
	}
	if scope != "" {
		query += " AND o.scope = ?"
		args = append(args, normalizeScope(scope))
	}

	query += " ORDER BY datetime(o.created_at) DESC, o.id DESC LIMIT ?"
	args = append(args, limit)

	return s.queryObservations(query, args...)
}

// PinnedObservations returns every pinned observation for project/scope,
// most-recent-first, with no row limit — pinning is an explicit, hand-bounded
// action, so returning all pinned rows has always been the legacy default.
// Callers that need a cap (e.g. FormatContextWithOptions via
// ContextOptions.Pinned) use the unexported pinnedObservationsLimit helper,
// which this delegates to with limit=0 ("no LIMIT clause", i.e. unbounded).
func (s *Store) PinnedObservations(project, scope string) ([]Observation, error) {
	return s.pinnedObservationsLimit(context.Background(), project, scope, 0, false)
}

// pinnedObservationsLimit is the shared query behind PinnedObservations. A
// limit <= 0 means "no LIMIT clause" (every pinned row, matching
// PinnedObservations' historical unbounded behavior); a positive limit caps
// the result via SQL LIMIT.
func (s *Store) pinnedObservationsLimit(ctx context.Context, project, scope string, limit int, compact bool) ([]Observation, error) {
	project, _ = NormalizeProject(project)

	query := `
		SELECT ` + contextObservationColumns(compact) + `
		FROM observations o
		WHERE o.deleted_at IS NULL AND o.pinned = 1
	`
	args := []any{}

	if project != "" {
		query += " AND LOWER(o.project) = ?"
		args = append(args, project)
	}
	if scope != "" {
		query += " AND o.scope = ?"
		args = append(args, normalizeScope(scope))
	}

	query += " ORDER BY datetime(o.created_at) DESC, o.id DESC"
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	return s.queryContextObservations(ctx, s.db, query, args, compact)
}

func (s *Store) PinObservation(id int64) error {
	return s.setObservationPinned(id, true)
}

func (s *Store) UnpinObservation(id int64) error {
	return s.setObservationPinned(id, false)
}

func (s *Store) setObservationPinned(id int64, pinned bool) error {
	value := 0
	if pinned {
		value = 1
	}
	res, err := s.execHook(s.db, `UPDATE observations SET pinned = ? WHERE id = ? AND deleted_at IS NULL`, value, id)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrObservationNotFound
	}
	return nil
}

func (s *Store) recentUnpinnedObservations(ctx context.Context, project, scope string, limit int, compact bool) ([]Observation, error) {
	project, _ = NormalizeProject(project)
	if limit <= 0 {
		limit = s.cfg.MaxContextResults
	}

	query := `
		SELECT ` + contextObservationColumns(compact) + `
		FROM observations o
		WHERE o.deleted_at IS NULL AND o.pinned = 0
	`
	args := []any{}
	if project != "" {
		query += " AND LOWER(o.project) = ?"
		args = append(args, project)
	}
	if scope != "" {
		query += " AND o.scope = ?"
		args = append(args, normalizeScope(scope))
	}
	query += " ORDER BY datetime(o.created_at) DESC, o.id DESC LIMIT ?"
	args = append(args, limit)
	return s.queryContextObservations(ctx, s.db, query, args, compact)
}

func (s *Store) compactionObservations(ctx context.Context, sessionID, project string, pinned bool, limit int) ([]Observation, error) {
	pinnedValue := 0
	if pinned {
		pinnedValue = 1
	}
	query := `
		SELECT ` + observationSelectColumns + `
		FROM observations o
		WHERE o.deleted_at IS NULL AND o.session_id = ? AND LOWER(o.project) = ? AND o.pinned = ?
		ORDER BY datetime(o.created_at) DESC, o.id DESC`
	args := []any{sessionID, project, pinnedValue}
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	return s.queryContextObservations(ctx, s.db, query, args, false)
}

// ObservationsNeedingReview returns non-deleted observations whose review_after has passed.
// An empty project searches all projects, matching existing browse/search conventions.
func (s *Store) ObservationsNeedingReview(project string, limit int) ([]Observation, error) {
	project, _ = NormalizeProject(project)
	if limit <= 0 {
		limit = s.cfg.MaxContextResults
	}
	query := `
		SELECT ` + observationSelectColumns + `
		FROM observations o
		WHERE o.deleted_at IS NULL
		  AND o.review_after IS NOT NULL
		  AND datetime(o.review_after) <= datetime('now')
	`
	args := []any{}
	if project != "" {
		query += " AND LOWER(o.project) = ?"
		args = append(args, project)
	}
	query += " ORDER BY datetime(o.review_after) ASC, o.id ASC LIMIT ?"
	args = append(args, limit)

	return s.queryObservations(query, args...)
}

// MarkReviewed resets an observation's review_after using its type's configured decay offset.
// Types without a decay offset return to a NULL review_after value.
// The reset and its sync upsert are committed atomically.
func (s *Store) MarkReviewed(id int64) error {
	return s.markReviewed(id, "")
}

// MarkReviewedForProject resets an observation's review lifecycle only when it
// remains owned by project at the mutation boundary.
func (s *Store) MarkReviewedForProject(id int64, project string) error {
	project, _ = NormalizeProject(project)
	if project == "" {
		return ErrProjectRequired
	}
	return s.markReviewed(id, project)
}

func (s *Store) markReviewed(id int64, project string) error {
	return s.withTx(func(tx *sql.Tx) error {
		query := `SELECT type, review_after FROM observations WHERE id = ? AND deleted_at IS NULL`
		args := []any{id}
		if project != "" {
			query += ` AND LOWER(project) = ?`
			args = append(args, project)
		}
		var observationType string
		var priorReviewAfter sql.NullString
		err := tx.QueryRow(query, args...).Scan(&observationType, &priorReviewAfter)
		if err == sql.ErrNoRows {
			return ErrObservationNotFound
		}
		if err != nil {
			return err
		}

		var reviewAfter any
		if months, ok := decayReviewAfterMonths[observationType]; ok {
			reviewAfter = time.Now().UTC().AddDate(0, months, 0).Format("2006-01-02 15:04:05")
		}
		update := `UPDATE observations SET review_after = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL`
		updateArgs := []any{reviewAfter, Now(), id}
		if project != "" {
			update += ` AND LOWER(project) = ?`
			updateArgs = append(updateArgs, project)
		}
		result, err := s.execHook(tx, update, updateArgs...)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return ErrObservationNotFound
		}
		obs, err := s.getObservationTx(tx, id)
		if err != nil {
			return err
		}
		payload := observationPayloadFromObservation(obs)
		if obs.ReviewAfter == nil && priorReviewAfter.Valid {
			payload.ReviewAfter = json.RawMessage("null")
			if _, err := s.execHook(tx, `INSERT INTO review_clear_events (event_key, sync_id) VALUES (?, ?)`, newSyncID("review-clear"), obs.SyncID); err != nil {
				return err
			}
		}
		return s.enqueueSyncMutationTx(tx, SyncEntityObservation, obs.SyncID, SyncOpUpsert, payload)
	})
}

// ReviewClearEvent is local-only intent; it is never part of cloud payloads.
type ReviewClearEvent struct {
	ID     int64
	Key    string
	SyncID string
}

// ExportReviewClearEvents returns retained events whose observation is still
// live and undated. Restoring a date or deleting the observation suppresses it.
func (s *Store) ExportReviewClearEvents() ([]ReviewClearEvent, error) {
	rows, err := s.queryItHook(s.db, `SELECT e.id, e.event_key, e.sync_id FROM review_clear_events e
		JOIN observations o ON o.sync_id = e.sync_id
		WHERE o.review_after IS NULL AND o.deleted_at IS NULL ORDER BY e.id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var events []ReviewClearEvent
	for rows.Next() {
		var event ReviewClearEvent
		if err := rows.Scan(&event.ID, &event.Key, &event.SyncID); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// ─── User Prompts ────────────────────────────────────────────────────────────

func (s *Store) AddPrompt(p AddPromptParams) (int64, error) {
	id, _, err := s.AddPromptWithResult(p)
	return id, err
}

// AddPromptWithResult reports whether a prompt was inserted rather than replayed.
func (s *Store) AddPromptWithResult(p AddPromptParams) (int64, bool, error) {
	if err := p.ProjectProvenance.Validate(); err != nil {
		return 0, false, err
	}
	p.Project, _ = NormalizeProject(p.Project)

	content, _ := s.prepareStoredContent(p.Content)
	if content == "" {
		return 0, false, ErrPromptContentRequired
	}

	var promptID int64
	inserted := false
	err := s.withTx(func(tx *sql.Tx) error {
		inserted = false
		{
			// Settle ownership first: an unowned legacy session adopts this
			// write's project rather than rejecting the write forever.
			resolved, err := s.resolveWriteProjectTx(tx, p.SessionID, p.Project)
			if err != nil {
				return err
			}
			p.Project = resolved
		}
		if p.SourceInboxID != "" {
			deleted, err := promptInboxDeletedTx(tx, p.SessionID, p.SourceInboxID)
			if err != nil {
				return err
			}
			if deleted {
				return ErrPromptInboxDeleted
			}
		}
		syncID := newSyncID("prompt")
		query := `INSERT INTO user_prompts (sync_id, session_id, content, project, source_inbox_id, local_creation_session_id, local_creation_inbox_id, local_creation_project) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`
		if p.SourceInboxID != "" {
			query += ` ON CONFLICT(session_id, source_inbox_id) WHERE source_inbox_id IS NOT NULL DO NOTHING`
		}
		var creationSession, creationProject any
		if p.SourceInboxID != "" {
			creationSession, creationProject = p.SessionID, nullableString(p.Project)
		}
		res, err := s.execHook(tx, query,
			syncID, p.SessionID, content, nullableString(p.Project), nullableString(p.SourceInboxID),
			creationSession, nullableString(p.SourceInboxID), creationProject)
		if err != nil {
			return err
		}
		if p.SourceInboxID != "" {
			affected, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if affected == 0 {
				return tx.QueryRow(`SELECT id FROM user_prompts WHERE session_id = ? AND source_inbox_id = ?`, p.SessionID, p.SourceInboxID).Scan(&promptID)
			}
		}
		promptID, err = res.LastInsertId()
		if err != nil {
			return err
		}
		inserted = true
		if err := captureProjectProvenanceTx(tx, "prompt", strconv.FormatInt(promptID, 10), p.ProjectProvenance); err != nil {
			return err
		}
		var createdAt string
		if err := tx.QueryRow(`SELECT created_at FROM user_prompts WHERE id = ?`, promptID).Scan(&createdAt); err != nil {
			return err
		}
		if _, err := s.execHook(tx, `DELETE FROM prompt_tombstones WHERE sync_id = ?`, syncID); err != nil {
			return err
		}
		return s.enqueueSyncMutationTx(tx, SyncEntityPrompt, syncID, SyncOpUpsert, syncPromptPayload{
			SyncID:        syncID,
			SessionID:     p.SessionID,
			Content:       content,
			Project:       nullableString(p.Project),
			CreatedAt:     createdAt,
			SourceInboxID: p.SourceInboxID,
		})
	})
	if err != nil {
		return 0, false, err
	}
	return promptID, inserted, nil
}

// PromptSourcePreview describes observed prompt data, not ownership or authority.
type PromptSourcePreview struct {
	SessionID     string
	SourceInboxID string
	Project       string
	SyncID        string
	Kind          string // live or deleted
}

// PreviewPromptSource reads one exact sync ID from live prompts or tombstones.
// Ambiguous or incomplete observations return no preview; project is prompt data only.
func (s *Store) PreviewPromptSource(syncID string) (PromptSourcePreview, bool, error) {
	if strings.TrimSpace(syncID) == "" {
		return PromptSourcePreview{}, false, nil
	}
	rows, err := s.db.Query(`SELECT ifnull(session_id,''), ifnull(source_inbox_id,''), ifnull(project,''), ifnull(sync_id,''), 'live'
		FROM user_prompts WHERE sync_id = ?
		UNION ALL
		SELECT ifnull(session_id,''), ifnull(source_inbox_id,''), ifnull(project,''), ifnull(sync_id,''), 'deleted'
		FROM prompt_tombstones WHERE sync_id = ? LIMIT 2`, syncID, syncID)
	if err != nil {
		return PromptSourcePreview{}, false, err
	}
	defer func() { _ = rows.Close() }()
	var preview PromptSourcePreview
	if !rows.Next() {
		return preview, false, rows.Err()
	}
	if err := rows.Scan(&preview.SessionID, &preview.SourceInboxID, &preview.Project, &preview.SyncID, &preview.Kind); err != nil {
		return PromptSourcePreview{}, false, err
	}
	if rows.Next() {
		return PromptSourcePreview{}, false, nil
	}
	if err := rows.Err(); err != nil {
		return PromptSourcePreview{}, false, err
	}
	if strings.TrimSpace(preview.SessionID) == "" || strings.TrimSpace(preview.SourceInboxID) == "" ||
		strings.TrimSpace(preview.Project) == "" || strings.TrimSpace(preview.SyncID) == "" {
		return PromptSourcePreview{}, false, nil
	}
	return preview, true, nil
}

// LocalPromptCreationIdentity returns verified local creation identity by exact sync ID.
// A tombstone is eligible only when its separately recorded local origin matches.
func (s *Store) LocalPromptCreationIdentity(syncID string) (session, inbox, project string, eligible bool, err error) {
	if syncID == "" {
		return "", "", "", false, nil
	}
	rows, err := s.db.Query(`SELECT local_creation_session_id, local_creation_inbox_id, local_creation_project,
		ifnull(session_id,''), ifnull(source_inbox_id,''), ifnull(project,'') FROM user_prompts WHERE sync_id=? LIMIT 2`, syncID)
	if err != nil {
		return "", "", "", false, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", "", "", false, err
		}
		var originalSession, originalInbox, originalProject sql.NullString
		err := s.db.QueryRow(`SELECT local_creation_session_id, local_creation_inbox_id, local_creation_project,
			ifnull(session_id,''), ifnull(source_inbox_id,''), ifnull(project,'') FROM prompt_tombstones WHERE sync_id=?`, syncID).
			Scan(&originalSession, &originalInbox, &originalProject, &session, &inbox, &project)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", "", false, nil
		}
		if err != nil {
			return "", "", "", false, err
		}
		if originalSession.String == "" || originalInbox.String == "" || originalProject.String == "" ||
			originalSession.String != session || originalInbox.String != inbox || originalProject.String != project {
			return "", "", "", false, nil
		}
		return session, inbox, project, true, nil
	}
	var originalSession, originalInbox, originalProject sql.NullString
	if err := rows.Scan(&originalSession, &originalInbox, &originalProject, &session, &inbox, &project); err != nil {
		return "", "", "", false, err
	}
	if rows.Next() {
		return "", "", "", false, nil
	}
	if err := rows.Err(); err != nil {
		return "", "", "", false, err
	}
	if originalSession.String == "" || originalInbox.String == "" || originalProject.String == "" ||
		originalSession.String != session || originalInbox.String != inbox || originalProject.String != project {
		return "", "", "", false, nil
	}
	return session, inbox, project, true, nil
}

func (s *Store) AddPromptIfMissing(p AddPromptParams) (int64, bool, error) {
	if err := p.ProjectProvenance.Validate(); err != nil {
		return 0, false, err
	}
	p.Project, _ = NormalizeProject(p.Project)
	content, _ := s.prepareStoredContent(p.Content)
	if content == "" {
		return 0, false, ErrPromptContentRequired
	}

	var promptID int64
	inserted := false
	err := s.withTx(func(tx *sql.Tx) error {
		{
			// Settle ownership first: an unowned legacy session adopts this
			// write's project rather than rejecting the write forever.
			resolved, err := s.resolveWriteProjectTx(tx, p.SessionID, p.Project)
			if err != nil {
				return err
			}
			p.Project = resolved
		}
		err := tx.QueryRow(
			`SELECT id FROM user_prompts WHERE session_id = ? AND ifnull(project, '') = ? AND content = ? ORDER BY id DESC LIMIT 1`,
			p.SessionID, p.Project, content,
		).Scan(&promptID)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		syncID := newSyncID("prompt")
		res, err := s.execHook(tx,
			`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES (?, ?, ?, ?)`,
			syncID, p.SessionID, content, nullableString(p.Project),
		)
		if err != nil {
			return err
		}
		promptID, err = res.LastInsertId()
		if err != nil {
			return err
		}
		var createdAt string
		if err := tx.QueryRow(`SELECT created_at FROM user_prompts WHERE id = ?`, promptID).Scan(&createdAt); err != nil {
			return err
		}
		if _, err := s.execHook(tx, `DELETE FROM prompt_tombstones WHERE sync_id = ?`, syncID); err != nil {
			return err
		}
		inserted = true
		if err := captureProjectProvenanceTx(tx, "prompt", strconv.FormatInt(promptID, 10), p.ProjectProvenance); err != nil {
			return err
		}
		return s.enqueueSyncMutationTx(tx, SyncEntityPrompt, syncID, SyncOpUpsert, syncPromptPayload{
			SyncID:    syncID,
			SessionID: p.SessionID,
			Content:   content,
			Project:   nullableString(p.Project),
			CreatedAt: createdAt,
		})
	})
	if err != nil {
		return 0, false, err
	}
	return promptID, inserted, nil
}

// ContentTruncation returns the byte-based truncation metadata used by storage writes.
func (s *Store) ContentTruncation(content string) TruncationMetadata {
	_, metadata := s.prepareStoredContent(content)
	return metadata
}

func (s *Store) prepareStoredContent(content string) (string, TruncationMetadata) {
	content = stripPrivateTags(content)
	metadata := TruncationMetadata{
		OriginalBytes: len(content),
		LimitBytes:    s.cfg.MaxObservationLength,
		Truncated:     len(content) > s.cfg.MaxObservationLength,
	}
	return truncateContent(content, s.cfg.MaxObservationLength), metadata
}

const observationTruncationMarker = "... [truncated]"

func truncateContent(content string, max int) string {
	if len(content) <= max {
		return content
	}

	end := max
	for end > 0 && !utf8.RuneStart(content[end]) {
		end--
	}
	return content[:end] + observationTruncationMarker
}

func (s *Store) RecentPrompts(project string, limit int) ([]Prompt, error) {
	return s.recentPrompts(context.Background(), project, limit)
}

func (s *Store) recentPrompts(ctx context.Context, project string, limit int) ([]Prompt, error) {
	// Normalize project filter for case-insensitive matching
	project, _ = NormalizeProject(project)

	if limit <= 0 {
		limit = 20
	}

	query := `SELECT id, ifnull(sync_id, '') as sync_id, session_id, content, ifnull(project, '') as project, created_at FROM user_prompts`
	args := []any{}

	if project != "" {
		query += " WHERE project = ?"
		args = append(args, project)
	}

	query += " ORDER BY created_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.queryContextSection(ctx, s.db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []Prompt
	for rows.Next() {
		var p Prompt
		if err := rows.Scan(&p.ID, &p.SyncID, &p.SessionID, &p.Content, &p.Project, &p.CreatedAt); err != nil {
			return nil, err
		}
		results = append(results, p)
	}
	return results, rows.Err()
}

func (s *Store) compactionPrompts(ctx context.Context, sessionID, project string, limit int) ([]Prompt, error) {
	if limit <= 0 {
		limit = 10
	}

	rows, err := s.queryContextSection(ctx, s.db, `
		SELECT id, ifnull(sync_id, '') as sync_id, session_id, content, ifnull(project, '') as project, created_at
		FROM user_prompts
		WHERE session_id = ? AND LOWER(ifnull(project, '')) = ?
		ORDER BY created_at DESC
		LIMIT ?`, sessionID, project, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []Prompt
	for rows.Next() {
		var p Prompt
		if err := rows.Scan(&p.ID, &p.SyncID, &p.SessionID, &p.Content, &p.Project, &p.CreatedAt); err != nil {
			return nil, err
		}
		results = append(results, p)
	}
	return results, rows.Err()
}

func (s *Store) SearchPrompts(query string, project string, limit int) ([]Prompt, error) {
	if err := validateFTSQueryLength(query); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 10
	}

	var sql string
	var args []any
	if hasShortFTSTerm(query) {
		if err := validateShortTermFTSQuery(query); err != nil {
			return nil, err
		}
		sql, args = buildPromptLIKEQuery(query, project, limit)
	} else {
		sql, args = buildSearchPromptsFTSQuery(sanitizeFTS(query), project, limit)
	}

	rows, err := s.queryItHook(s.db, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("search prompts: %w", err)
	}
	defer rows.Close()

	var results []Prompt
	for rows.Next() {
		var p Prompt
		if err := rows.Scan(&p.ID, &p.SyncID, &p.SessionID, &p.Content, &p.Project, &p.CreatedAt); err != nil {
			return nil, err
		}
		results = append(results, p)
	}
	return results, rows.Err()
}

// ─── Delete Session ──────────────────────────────────────────────────────────

// DeleteSession hard-deletes a session and its prompts.
// It returns ErrSessionHasObservations if the session has any observations
// (including soft-deleted ones) to prevent orphaned rows.
// It returns ErrSessionNotFound if no session with that ID exists.
//
// When the session belongs to an enrolled project, this operation also enqueues
// a session/delete mutation so cloud replicas can remove the session.
func (s *Store) DeleteSession(id string) error {
	if err := validateSessionID(id); err != nil {
		return err
	}
	return s.withTx(func(tx *sql.Tx) error {
		var project string
		// sessions.project is read through ifnull() because a database upgraded from
		// the schema where the column was nullable still carries rows that identify no
		// project, and no migration rewrites them.
		if err := tx.QueryRow(`SELECT ifnull(project, '') FROM sessions WHERE id = ?`, id).Scan(&project); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: %q", ErrSessionNotFound, id)
			}
			return fmt.Errorf("delete session: load session: %w", err)
		}
		project, _ = NormalizeProject(strings.TrimSpace(project))

		var enrolled int
		if err := tx.QueryRow(`SELECT 1 FROM sync_enrolled_projects WHERE project = ? LIMIT 1`, project).Scan(&enrolled); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("delete session: check enrollment: %w", err)
			}
		}
		// Count ALL observations for the session, including soft-deleted ones,
		// because the FK constraint on observations.session_id has no ON DELETE CASCADE.
		var count int
		rows, err := s.queryItHook(tx, `SELECT COUNT(*) FROM observations WHERE session_id = ?`, id)
		if err != nil {
			return fmt.Errorf("delete session: count observations: %w", err)
		}
		if rows.Next() {
			if err := rows.Scan(&count); err != nil {
				_ = rows.Close()
				return fmt.Errorf("delete session: count observations: %w", err)
			}
		}
		_ = rows.Close()
		if count > 0 {
			return fmt.Errorf("%w: session %q has %d observation(s)", ErrSessionHasObservations, id, count)
		}

		deletedAt := Now()
		promptRows, err := s.queryItHook(tx, `SELECT id, sync_id, session_id, ifnull(project, ''), ifnull(source_inbox_id, '') FROM user_prompts WHERE session_id = ? ORDER BY id ASC`, id)
		if err != nil {
			return fmt.Errorf("delete session: load prompts: %w", err)
		}
		var prompts []syncPromptPayload
		var promptIDs []int64
		for promptRows.Next() {
			var prompt syncPromptPayload
			var promptID int64
			if err := promptRows.Scan(&promptID, &prompt.SyncID, &prompt.SessionID, &prompt.Project, &prompt.SourceInboxID); err != nil {
				return closeRowsWithError(promptRows, fmt.Errorf("delete session: load prompts: %w", err))
			}
			if strings.TrimSpace(derefString(prompt.Project)) == "" {
				prompt.Project = nullableString(project)
			}
			prompts = append(prompts, prompt)
			promptIDs = append(promptIDs, promptID)
		}
		if err := promptRows.Close(); err != nil {
			return err
		}
		if err := promptRows.Err(); err != nil {
			return err
		}
		for i, prompt := range prompts {
			if err := s.recordLocalPromptTombstoneTx(tx, promptIDs[i], prompt.SyncID, prompt.SessionID, prompt.Project, prompt.SourceInboxID, deletedAt); err != nil {
				return fmt.Errorf("delete session: record prompt tombstone: %w", err)
			}
		}
		if err := s.recordSyncDeleteTombstoneTx(tx, SyncEntitySession, id, "", project, deletedAt); err != nil {
			return fmt.Errorf("delete session: record tombstone: %w", err)
		}
		if _, err := s.execHook(tx, `DELETE FROM user_prompts WHERE session_id = ?`, id); err != nil {
			return fmt.Errorf("delete session: remove prompts: %w", err)
		}

		res, err := s.execHook(tx, `DELETE FROM sessions WHERE id = ?`, id)
		if err != nil {
			var sqliteErr *sqlite.Error
			if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqliteConstraintForeignKey {
				return fmt.Errorf("%w: session %q has observation(s)", ErrSessionHasObservations, id)
			}
			return fmt.Errorf("delete session: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("delete session: rows affected: %w", err)
		}
		if n == 0 {
			return fmt.Errorf("%w: %q", ErrSessionNotFound, id)
		}

		if enrolled == 1 {
			for _, prompt := range prompts {
				prompt.Deleted = true
				prompt.HardDelete = true
				prompt.DeletedAt = &deletedAt
				if err := s.enqueueSyncMutationTx(tx, SyncEntityPrompt, prompt.SyncID, SyncOpDelete, prompt); err != nil {
					return fmt.Errorf("delete session: enqueue prompt mutation: %w", err)
				}
			}
			if err := s.enqueueSyncMutationTx(tx, SyncEntitySession, id, SyncOpDelete, syncSessionPayload{
				ID:         id,
				Project:    project,
				Deleted:    true,
				HardDelete: true,
				DeletedAt:  &deletedAt,
			}); err != nil {
				return fmt.Errorf("delete session: enqueue mutation: %w", err)
			}
			return nil
		}

		changed := false
		for _, prompt := range prompts {
			superseded, err := s.supersedeDeletedEntityMutationTx(tx, SyncEntityPrompt, prompt.SyncID, derefString(prompt.Project))
			if err != nil {
				return fmt.Errorf("delete session: supersede prompt mutation: %w", err)
			}
			changed = changed || superseded
		}
		superseded, err := s.supersedeDeletedEntityMutationTx(tx, SyncEntitySession, id, project)
		if err != nil {
			return fmt.Errorf("delete session: supersede mutation: %w", err)
		}
		return s.refreshSupersededProjectLifecycleTx(tx, project, changed || superseded)
	})
}

// ─── Delete Prompt ───────────────────────────────────────────────────────────

// DeletePrompt hard-deletes a single prompt by ID and records a sync tombstone.
// It returns ErrPromptNotFound if no prompt with that ID exists.
func (s *Store) DeletePrompt(id int64) error {
	return s.withTx(func(tx *sql.Tx) error {
		var payload syncPromptPayload
		var project string
		if err := tx.QueryRow(`SELECT sync_id, session_id, ifnull(project, ''), ifnull(source_inbox_id, '') FROM user_prompts WHERE id = ?`, id).Scan(&payload.SyncID, &payload.SessionID, &project, &payload.SourceInboxID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: prompt #%d", ErrPromptNotFound, id)
			}
			return fmt.Errorf("delete prompt: load row: %w", err)
		}
		project, _ = NormalizeProject(project)
		if project == "" {
			resolvedProject, err := s.resolveSessionProjectTx(tx, payload.SessionID)
			if err != nil {
				return fmt.Errorf("delete prompt: resolve project: %w", err)
			}
			project = resolvedProject
		}
		payload.Project = nullableString(project)
		now := Now()
		payload.Deleted = true
		payload.HardDelete = true
		payload.DeletedAt = &now

		if err := s.recordLocalPromptTombstoneTx(tx, id, payload.SyncID, payload.SessionID, payload.Project, payload.SourceInboxID, now); err != nil {
			return fmt.Errorf("delete prompt: record tombstone: %w", err)
		}
		res, err := s.execHook(tx, `DELETE FROM user_prompts WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("delete prompt: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("delete prompt: rows affected: %w", err)
		}
		if n == 0 {
			return fmt.Errorf("%w: prompt #%d", ErrPromptNotFound, id)
		}
		enrolled, err := isProjectEnrolledTx(tx, project)
		if err != nil {
			return fmt.Errorf("delete prompt: check enrollment: %w", err)
		}
		if !enrolled {
			changed, err := s.supersedeDeletedEntityMutationTx(tx, SyncEntityPrompt, payload.SyncID, project)
			if err != nil {
				return fmt.Errorf("delete prompt: supersede mutation: %w", err)
			}
			return s.refreshSupersededProjectLifecycleTx(tx, project, changed)
		}
		if err := s.enqueueSyncMutationTx(tx, SyncEntityPrompt, payload.SyncID, SyncOpDelete, payload); err != nil {
			return fmt.Errorf("delete prompt: enqueue mutation: %w", err)
		}
		return nil
	})
}

// ─── Get Single Observation ──────────────────────────────────────────────────

func (s *Store) GetObservation(id int64) (*Observation, error) {
	row := s.db.QueryRow(
		`SELECT `+observationSelectColumns+`
		 FROM observations WHERE id = ? AND deleted_at IS NULL`, id,
	)
	var o Observation
	if err := scanObservationRow(row, &o); err != nil {
		return nil, err
	}
	return &o, nil
}

// ValidateExpectedProject validates an explicit caller-owned assertion, never a default.
func ValidateExpectedProject(expected string) (string, error) {
	result, err := projectpkg.Resolve(projectpkg.ResolutionOptions{Mode: projectpkg.ResolutionExplicit, Explicit: expected})
	project := result.Project
	if err != nil || project == "" {
		return "", ErrExpectedProjectRequired
	}
	return project, nil
}

func checkExpectedObservationProject(obs *Observation, expected *string) error {
	if expected == nil {
		return nil
	}
	owner, _ := NormalizeProject(derefString(obs.Project))
	if owner != *expected {
		return ErrObservationProjectMismatch
	}
	return nil
}

// UpdateObservationForProject atomically asserts stored ownership and updates the row.
func (s *Store) UpdateObservationForProject(id int64, expected string, p UpdateObservationParams) (*Observation, error) {
	project, err := ValidateExpectedProject(expected)
	if err != nil {
		return nil, err
	}
	return s.updateObservation(id, p, &project)
}

func (s *Store) UpdateObservation(id int64, p UpdateObservationParams) (*Observation, error) {
	return s.updateObservation(id, p, nil)
}

func (s *Store) updateObservation(id int64, p UpdateObservationParams, expected *string) (*Observation, error) {
	if err := s.validateObservationUpdate(p); err != nil {
		return nil, err
	}
	var updated *Observation
	err := s.withTx(func(tx *sql.Tx) error {
		var err error
		updated, err = s.updateObservationTx(tx, id, p, expected)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (s *Store) validateObservationUpdate(p UpdateObservationParams) error {
	// Admission runs before the transaction so a rejected update opens no
	// transaction, touches no row and enqueues no sync mutation. The title is
	// checked post-strip so redaction cannot smuggle an empty one through.
	hasFindReplace := p.Find != nil || p.Replace != nil
	if hasFindReplace && (p.Find == nil || p.Replace == nil) {
		return ErrObservationFindReplacePairRequired
	}
	if hasFindReplace && p.Content != nil {
		return ErrObservationFindReplaceContentConflict
	}
	if hasFindReplace && (len(*p.Find) > s.cfg.MaxObservationLength || len(*p.Replace) > s.cfg.MaxObservationLength) {
		return ErrObservationFindReplaceInputTooLarge
	}
	if p.Title != nil {
		if err := ValidateObservationTitle(stripPrivateTags(*p.Title)); err != nil {
			return err
		}
	}
	if p.Content != nil && stripPrivateTags(*p.Content) == "" {
		return ErrObservationContentRequired
	}

	return nil
}

func (s *Store) updateObservationTx(tx *sql.Tx, id int64, p UpdateObservationParams, expected *string) (*Observation, error) {
	hasMetadata := p.Type != nil || p.Title != nil || p.Project != nil || p.Scope != nil || p.TopicKey != nil
	obs, err := s.getObservationTx(tx, id)
	if errors.Is(err, sql.ErrNoRows) && expected != nil {
		return nil, ErrObservationNotFound
	}
	if err != nil {
		return nil, err
	}

	if err := checkExpectedObservationProject(obs, expected); err != nil {
		return nil, err
	}

	typ := obs.Type
	title := obs.Title
	content := obs.Content
	project := derefString(obs.Project)
	if strings.TrimSpace(project) == "" {
		return nil, ErrProjectRequired
	}
	scope := obs.Scope
	topicKey := derefString(obs.TopicKey)

	if p.Type != nil {
		typ = *p.Type
	}
	if p.Title != nil {
		title = stripPrivateTags(*p.Title)
	}
	if p.Content != nil {
		content, _ = s.prepareStoredContent(*p.Content)
	}
	if p.Find != nil {
		var contentNoop bool
		content, contentNoop, err = replaceObservationContent(content, *p.Find, *p.Replace, s.cfg.MaxObservationLength)
		if err != nil {
			return nil, err
		}
		if contentNoop && !hasMetadata {
			return obs, nil
		}
	}
	if p.Project != nil {
		requestedProject, _ := NormalizeProject(*p.Project)
		if requestedProject != project {
			return nil, ErrObservationProjectImmutable
		}
	}
	if p.Scope != nil {
		scope = normalizeScope(*p.Scope)
	}
	if p.TopicKey != nil {
		topicKey = normalizeTopicKey(*p.TopicKey)
	}

	// Capture the pre-update state when the user-visible content (title or
	// body) actually changes (#184). Metadata-only updates (type, scope,
	// topic_key) do not create a version entry.
	if title != obs.Title || content != obs.Content {
		if err := s.captureObservationVersionTx(tx, obs); err != nil {
			return nil, err
		}
	}

	if _, err := s.execHook(tx,
		`UPDATE observations
		 SET type = ?,
		     title = ?,
		     content = ?,
		     project = CAST(? AS TEXT),
		     scope = ?,
		     topic_key = ?,
		     normalized_hash = ?,
		     revision_count = revision_count + 1,
		     updated_at = ?
		 WHERE id = ? AND deleted_at IS NULL`,
		typ,
		title,
		content,
		nullableString(project),
		scope,
		nullableString(topicKey),
		hashNormalized(content),
		Now(),
		id,
	); err != nil {
		return nil, err
	}

	updated, err := s.getObservationTx(tx, id)
	if err != nil {
		return nil, err
	}
	if err := s.enqueueSyncMutationTx(tx, SyncEntityObservation, updated.SyncID, SyncOpUpsert, observationPayloadFromObservation(updated)); err != nil {
		return nil, err
	}
	return updated, nil
}

// replaceObservationContent applies a bounded literal replacement to content.
// The growth proof runs before strings.ReplaceAll so an oversized result is
// rejected instead of being truncated or risking an overflowing allocation.
func replaceObservationContent(content, find, replacement string, max int) (string, bool, error) {
	if find == "" {
		return content, true, nil
	}

	prefix := content
	marker := ""
	oversized := len(content) > max
	if strings.HasSuffix(content, observationTruncationMarker) {
		marker = observationTruncationMarker
		prefix = strings.TrimSuffix(content, marker)
		oversized = len(prefix) > max
	}
	if !strings.Contains(prefix, find) {
		return content, true, nil
	}
	if oversized {
		return "", false, ErrObservationFindReplaceLegacyContentLarge
	}

	if growth := len(replacement) - len(find); growth > 0 {
		remaining := max - len(prefix)
		if remaining < 0 || strings.Count(prefix, find) > remaining/growth {
			return "", false, ErrObservationFindReplaceResultTooLarge
		}
	}
	prefix = stripPrivateTags(strings.ReplaceAll(prefix, find, replacement))
	if prefix == "" {
		return "", false, ErrObservationContentRequired
	}
	if len(prefix) > max {
		return "", false, ErrObservationFindReplaceResultTooLarge
	}
	result := prefix + marker
	return result, result == content, nil
}

// DeleteObservationForProject asserts ownership before soft or hard deletion in the same transaction.
func (s *Store) DeleteObservationForProject(id int64, expected string, hardDelete bool) error {
	project, err := ValidateExpectedProject(expected)
	if err != nil {
		return err
	}
	return s.deleteObservation(id, hardDelete, &project)
}

func (s *Store) DeleteObservation(id int64, hardDelete bool) error {
	return s.deleteObservation(id, hardDelete, nil)
}

func (s *Store) deleteObservation(id int64, hardDelete bool, expected *string) error {
	return s.withTx(func(tx *sql.Tx) error {
		var (
			obs *Observation
			err error
		)
		if hardDelete {
			obs, err = s.getObservationIncludingDeletedTx(tx, id)
		} else {
			obs, err = s.getObservationTx(tx, id)
		}
		if err == sql.ErrNoRows {
			return ErrObservationNotFound
		}
		if err != nil {
			return err
		}

		if err := checkExpectedObservationProject(obs, expected); err != nil {
			return err
		}

		project := derefString(obs.Project)
		if project == "" {
			project, err = s.resolveSessionProjectTx(tx, obs.SessionID)
			if err != nil {
				return err
			}
		}
		project, _ = NormalizeProject(project)
		obs.Project = nullableString(project)

		deletedAt := Now()
		if hardDelete {
			if err := s.recordSyncDeleteTombstoneTx(tx, SyncEntityObservation, obs.SyncID, obs.SessionID, project, deletedAt); err != nil {
				return fmt.Errorf("record hard observation tombstone: %w", err)
			}
			if err := s.preserveObservationDeleteProvenanceTx(tx, syncObservationPayload{SyncID: obs.SyncID, SessionID: obs.SessionID, Project: obs.Project, DeletedAt: &deletedAt, HardDelete: true, SupersededBySyncID: obs.SupersededBySyncID}, true); err != nil {
				return err
			}
			obs.Project = nullableString(project)
			if _, err := s.execHook(tx, `DELETE FROM observations WHERE id = ?`, id); err != nil {
				return err
			}
			// ── Phase: memory-conflict-surfacing — C.11 ──────────────────────
			// Orphan any memory_relations rows that reference this observation's
			// sync_id (as source or target). Relations are never cascade-deleted;
			// they become audit history with judgment_status='orphaned'.
			if obs.SyncID != "" {
				if _, err := s.execHook(tx, `
					UPDATE memory_relations
					SET judgment_status = 'orphaned',
					    updated_at      = datetime('now')
					WHERE source_id = ? OR target_id = ?
				`, obs.SyncID, obs.SyncID); err != nil {
					return fmt.Errorf("orphan memory_relations after hard-delete: %w", err)
				}
			}
		} else {
			if _, err := s.execHook(tx,
				`UPDATE observations
				 SET deleted_at = ?,
				     updated_at = ?
				 WHERE id = ? AND deleted_at IS NULL`,
				deletedAt,
				deletedAt,
				id,
			); err != nil {
				return err
			}
			if err := tx.QueryRow(`SELECT deleted_at FROM observations WHERE id = ?`, id).Scan(&deletedAt); err != nil {
				return err
			}
		}

		enrolled, err := isProjectEnrolledTx(tx, project)
		if err != nil {
			return err
		}
		if !enrolled {
			changed, err := s.supersedeDeletedEntityMutationTx(tx, SyncEntityObservation, obs.SyncID, project)
			if err != nil {
				return fmt.Errorf("supersede observation mutation: %w", err)
			}
			return s.refreshSupersededProjectLifecycleTx(tx, project, changed)
		}
		return s.enqueueSyncMutationTx(tx, SyncEntityObservation, obs.SyncID, SyncOpDelete, syncObservationPayload{
			SyncID:     obs.SyncID,
			SessionID:  obs.SessionID,
			Project:    obs.Project,
			Deleted:    true,
			DeletedAt:  &deletedAt,
			HardDelete: hardDelete,
		})
	})
}

// ─── Timeline ────────────────────────────────────────────────────────────────
//
// Timeline provides chronological context around a specific observation.
// Given an observation ID, it returns N observations before and M after,
// all within the same session. This is the "progressive disclosure" pattern
// from claude-mem — agents first search, then use timeline to drill into
// the chronological neighborhood of a result.

func init() {
	// SQLite's built-in LOWER and TRIM do not match Go's Unicode-aware
	// EqualFold/TrimSpace semantics, which legacy project values may require.
	if err := sqlite.RegisterDeterministicScalarFunction("engram_timeline_project_matches", 2,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			stored, storedOK := args[0].(string)
			requested, requestedOK := args[1].(string)
			if !storedOK || !requestedOK {
				return int64(0), nil
			}
			if timelineProjectMatches(stored, requested) {
				return int64(1), nil
			}
			return int64(0), nil
		}); err != nil {
		panic(err)
	}
}

func timelineProjectMatches(stored, requested string) bool {
	return strings.EqualFold(strings.TrimSpace(stored), requested)
}

func (s *Store) Timeline(observationID int64, before, after int) (*TimelineResult, error) {
	// 1. Get the focus observation
	focus, err := s.GetObservation(observationID)
	if err != nil {
		return nil, fmt.Errorf("timeline: observation #%d not found: %w", observationID, err)
	}

	return s.timelineFromFocus(focus, nil, before, after)
}

// TimelineForProject checks the focus before reading its session. A nil project
// selects all projects. Reuse the checked row for the returned timeline.
func (s *Store) TimelineForProject(id int64, project *string, before, after int) (*TimelineResult, error) {
	focus, err := s.GetObservation(id)
	if err != nil {
		return nil, errors.New("observation not found")
	}
	if project != nil && (focus.Project == nil || !timelineProjectMatches(*focus.Project, *project)) {
		return nil, errors.New("observation not found in resolved project")
	}
	return s.timelineFromFocus(focus, project, before, after)
}

func (s *Store) timelineFromFocus(focus *Observation, project *string, before, after int) (*TimelineResult, error) {
	observationID := focus.ID
	if before <= 0 {
		before = 5
	}
	if after <= 0 {
		after = 5
	}

	// 2. Get session info
	session, err := s.GetSession(focus.SessionID)
	if err != nil {
		// Session might be missing for manual-save observations — non-fatal
		session = nil
	}
	if session != nil && project != nil {
		// A shared session may contain observations from several projects. Its
		// summary and header can describe those other projects, so only expose
		// them when both the session owner and every historical observation agree.
		if !timelineProjectMatches(session.Project, *project) {
			session = nil
		} else {
			var hasOtherProject bool
			// idx_obs_session bounds this historical scan to one session; include
			// deleted rows because an old foreign observation can make the summary mixed.
			if err := s.db.QueryRow(`
				SELECT EXISTS (
					SELECT 1 FROM observations
					WHERE session_id = ?
					  AND engram_timeline_project_matches(project, ?) = 0
				)
			`, focus.SessionID, *project).Scan(&hasOtherProject); err != nil {
				return nil, fmt.Errorf("timeline: session project check: %w", err)
			}
			if hasOtherProject {
				session = nil
			}
		}
	}

	projectClause := ""
	projectArgs := []any(nil)
	if project != nil {
		// Apply the same Go TrimSpace/EqualFold comparison as the focus check
		// before LIMIT so foreign rows cannot displace neighbors.
		projectClause = " AND engram_timeline_project_matches(project, ?) = 1"
		projectArgs = []any{*project}
	}

	// 3. Get observations BEFORE the focus (same session, older, chronological order)
	beforeQuery := `
		SELECT id, session_id, type, title, content, tool_name, project,
		       scope, topic_key, revision_count, duplicate_count, last_seen_at, created_at, updated_at, deleted_at, superseded_by_sync_id
		FROM observations
		WHERE session_id = ? AND id < ? AND deleted_at IS NULL` + projectClause + `
		ORDER BY id DESC
		LIMIT ?
	`
	beforeArgs := []any{focus.SessionID, observationID}
	beforeArgs = append(beforeArgs, projectArgs...)
	beforeArgs = append(beforeArgs, before)
	beforeRows, err := s.queryItHook(s.db, beforeQuery, beforeArgs...)
	if err != nil {
		return nil, fmt.Errorf("timeline: before query: %w", err)
	}
	defer beforeRows.Close()

	var beforeEntries []TimelineEntry
	for beforeRows.Next() {
		var e TimelineEntry
		if err := beforeRows.Scan(
			&e.ID, &e.SessionID, &e.Type, &e.Title, &e.Content,
			&e.ToolName, &e.Project, &e.Scope, &e.TopicKey, &e.RevisionCount, &e.DuplicateCount, &e.LastSeenAt,
			&e.CreatedAt, &e.UpdatedAt, &e.DeletedAt, &e.SupersededBySyncID,
		); err != nil {
			return nil, err
		}
		beforeEntries = append(beforeEntries, e)
	}
	if err := beforeRows.Err(); err != nil {
		return nil, err
	}
	// Reverse to get chronological order (oldest first)
	for i, j := 0, len(beforeEntries)-1; i < j; i, j = i+1, j-1 {
		beforeEntries[i], beforeEntries[j] = beforeEntries[j], beforeEntries[i]
	}

	// 4. Get observations AFTER the focus (same session, newer, chronological order)
	afterQuery := `
		SELECT id, session_id, type, title, content, tool_name, project,
		       scope, topic_key, revision_count, duplicate_count, last_seen_at, created_at, updated_at, deleted_at, superseded_by_sync_id
		FROM observations
		WHERE session_id = ? AND id > ? AND deleted_at IS NULL` + projectClause + `
		ORDER BY id ASC
		LIMIT ?
	`
	afterArgs := []any{focus.SessionID, observationID}
	afterArgs = append(afterArgs, projectArgs...)
	afterArgs = append(afterArgs, after)
	afterRows, err := s.queryItHook(s.db, afterQuery, afterArgs...)
	if err != nil {
		return nil, fmt.Errorf("timeline: after query: %w", err)
	}
	defer afterRows.Close()

	var afterEntries []TimelineEntry
	for afterRows.Next() {
		var e TimelineEntry
		if err := afterRows.Scan(
			&e.ID, &e.SessionID, &e.Type, &e.Title, &e.Content,
			&e.ToolName, &e.Project, &e.Scope, &e.TopicKey, &e.RevisionCount, &e.DuplicateCount, &e.LastSeenAt,
			&e.CreatedAt, &e.UpdatedAt, &e.DeletedAt, &e.SupersededBySyncID,
		); err != nil {
			return nil, err
		}
		afterEntries = append(afterEntries, e)
	}
	if err := afterRows.Err(); err != nil {
		return nil, err
	}

	// 5. Count total observations in the session for context
	var totalInRange int
	totalQuery := `SELECT COUNT(*) FROM observations WHERE session_id = ? AND deleted_at IS NULL` + projectClause
	totalArgs := []any{focus.SessionID}
	totalArgs = append(totalArgs, projectArgs...)
	if err := s.db.QueryRow(totalQuery, totalArgs...).Scan(&totalInRange); err != nil {
		return nil, fmt.Errorf("timeline: count query: %w", err)
	}

	return &TimelineResult{
		Focus:        *focus,
		Before:       beforeEntries,
		After:        afterEntries,
		SessionInfo:  session,
		TotalInRange: totalInRange,
	}, nil
}

// ─── Search (FTS5) ───────────────────────────────────────────────────────────

// Search preserves the original non-context API for callers that do not need
// cancellation.
func (s *Store) Search(query string, opts SearchOptions) ([]SearchResult, error) {
	return s.SearchContext(context.Background(), query, opts)
}

// SearchContext searches observations while honoring cancellation from the
// caller, including while materializing rows.
func (s *Store) SearchContext(ctx context.Context, query string, opts SearchOptions) ([]SearchResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Validate match_mode early so invalid values always error regardless of query shape.
	switch opts.MatchMode {
	case "", "all", "any":
		// valid
	default:
		return nil, fmt.Errorf("invalid match_mode %q: must be \"all\" or \"any\"", opts.MatchMode)
	}

	if err := validateFTSQueryLength(query); err != nil {
		return nil, err
	}

	// Normalize project filter so "Engram" finds records stored as "engram"
	opts.Project, _ = NormalizeProject(opts.Project)

	limit := opts.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > s.cfg.MaxSearchResults {
		limit = s.cfg.MaxSearchResults
	}
	if opts.MatchMode == "" {
		return searchFullMatchesFirst(query, opts, limit, func(r SearchResult) int64 { return r.ID },
			func(query string, opts SearchOptions) ([]SearchResult, error) {
				return s.SearchContext(ctx, query, opts)
			})
	}

	var directResults []SearchResult
	if strings.Contains(query, "/") {
		tkSQL := `
			SELECT ` + observationSelectColumns + `
			FROM observations
			WHERE topic_key = ? AND deleted_at IS NULL
		`
		tkArgs := []any{query}

		if opts.Type != "" {
			tkSQL += " AND type = ?"
			tkArgs = append(tkArgs, opts.Type)
		}
		if opts.Project != "" {
			tkSQL += " AND LOWER(project) = ?"
			tkArgs = append(tkArgs, opts.Project)
		}
		if opts.Scope != "" {
			tkSQL += " AND scope = ?"
			tkArgs = append(tkArgs, normalizeScope(opts.Scope))
		}
		if opts.Org != "" {
			tkSQL += " AND org = ?"
			tkArgs = append(tkArgs, opts.Org)
		}

		tkSQL += " ORDER BY updated_at DESC LIMIT ?"
		tkArgs = append(tkArgs, limit)

		tkRows, err := s.db.QueryContext(ctx, tkSQL, tkArgs...)
		if err == nil {
			for tkRows.Next() {
				if ctx.Err() != nil {
					break
				}
				var sr SearchResult
				if err := tkRows.Scan(
					&sr.ID, &sr.SyncID, &sr.SessionID, &sr.Type, &sr.Title, &sr.Content,
					&sr.ToolName, &sr.Project, &sr.Scope, &sr.Org, &sr.TopicKey, &sr.RevisionCount, &sr.DuplicateCount,
					&sr.LastSeenAt, &sr.ReviewAfter, &sr.Pinned, &sr.CreatedAt, &sr.UpdatedAt, &sr.DeletedAt, &sr.SupersededBySyncID,
				); err != nil {
					break
				}
				if ctx.Err() != nil {
					break
				}
				sr.Rank = -1000
				directResults = append(directResults, sr)
			}
			// The full-text query needs the same connection, even if Scan stopped early.
			_ = tkRows.Close()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
	}

	var sqlQ string
	var args []any
	ftsQuery, shortTerms, onlyShort, err := planSearch(query, opts.MatchMode)
	if err != nil {
		return nil, err
	}
	if onlyShort {
		sqlQ, args = buildSearchLIKEQuery(shortTerms, opts, limit)
	} else {
		sqlQ, args = buildSearchFTSQuery(ftsQuery, shortTerms, opts, limit)
	}
	rows, err := s.queryItContextHook(ctx, sqlQ, args...)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("search: %w", err)
	}
	defer rows.Close()

	seen := make(map[int64]bool)
	for _, dr := range directResults {
		seen[dr.ID] = true
	}

	var results []SearchResult
	results = append(results, directResults...)
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var sr SearchResult
		if err := rows.Scan(
			&sr.ID, &sr.SyncID, &sr.SessionID, &sr.Type, &sr.Title, &sr.Content,
			&sr.ToolName, &sr.Project, &sr.Scope, &sr.Org, &sr.TopicKey, &sr.RevisionCount, &sr.DuplicateCount,
			&sr.LastSeenAt, &sr.ReviewAfter, &sr.Pinned, &sr.CreatedAt, &sr.UpdatedAt, &sr.DeletedAt, &sr.SupersededBySyncID,
			&sr.Rank,
		); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !seen[sr.ID] {
			results = append(results, sr)
		}
	}
	if err := rows.Err(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// SearchPreviewsContext searches using the same ranking and filters as
// SearchContext while selecting only a bounded Unicode-safe content preview.
func (s *Store) SearchPreviewsContext(ctx context.Context, query string, opts SearchOptions) ([]SearchPreviewResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	switch opts.MatchMode {
	case "", "all", "any":
	default:
		return nil, fmt.Errorf("invalid match_mode %q: must be \"all\" or \"any\"", opts.MatchMode)
	}
	if err := validateFTSQueryLength(query); err != nil {
		return nil, err
	}

	opts.Project, _ = NormalizeProject(opts.Project)
	limit := opts.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > s.cfg.MaxSearchResults {
		limit = s.cfg.MaxSearchResults
	}
	if opts.MatchMode == "" {
		return searchFullMatchesFirst(query, opts, limit, func(r SearchPreviewResult) int64 { return r.ID },
			func(query string, opts SearchOptions) ([]SearchPreviewResult, error) {
				return s.SearchPreviewsContext(ctx, query, opts)
			})
	}

	var directResults []SearchPreviewResult
	if strings.Contains(query, "/") {
		tkSQL := `
			SELECT id, ifnull(sync_id, '') as sync_id, type, title,
			       substr(content, 1, 300) as preview, length(content) > 300 as truncated,
			       project, topic_key, scope, org, review_after, pinned, created_at
			FROM observations
			WHERE topic_key = ? AND deleted_at IS NULL
		`
		tkArgs := []any{query}
		if opts.Type != "" {
			tkSQL += " AND type = ?"
			tkArgs = append(tkArgs, opts.Type)
		}
		if opts.Project != "" {
			tkSQL += " AND LOWER(project) = ?"
			tkArgs = append(tkArgs, opts.Project)
		}
		if opts.Scope != "" {
			tkSQL += " AND scope = ?"
			tkArgs = append(tkArgs, normalizeScope(opts.Scope))
		}
		if opts.Org != "" {
			tkSQL += " AND org = ?"
			tkArgs = append(tkArgs, opts.Org)
		}
		tkSQL += " ORDER BY updated_at DESC LIMIT ?"
		tkArgs = append(tkArgs, limit)

		tkRows, err := s.db.QueryContext(ctx, tkSQL, tkArgs...)
		if err == nil {
			for tkRows.Next() {
				if ctx.Err() != nil {
					break
				}
				var r SearchPreviewResult
				if err := scanSearchPreviewRow(tkRows, &r, false); err != nil {
					break
				}
				r.Rank = -1000
				directResults = append(directResults, r)
			}
			// The full-text query needs the same connection, even if Scan stopped early.
			_ = tkRows.Close()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
	}

	var sqlQ string
	var args []any
	ftsQuery, shortTerms, onlyShort, err := planSearch(query, opts.MatchMode)
	if err != nil {
		return nil, err
	}
	if onlyShort {
		sqlQ, args = buildSearchPreviewLIKEQuery(shortTerms, opts, limit)
	} else {
		sqlQ, args = buildSearchPreviewFTSQuery(ftsQuery, shortTerms, opts, limit)
	}
	rows, err := s.queryItContextHook(ctx, sqlQ, args...)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("search: %w", err)
	}
	defer func() { _ = rows.Close() }()

	seen := make(map[int64]bool)
	for _, r := range directResults {
		seen[r.ID] = true
	}
	results := append([]SearchPreviewResult{}, directResults...)
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var r SearchPreviewResult
		if err := scanSearchPreviewRow(rows, &r, true); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, err
		}
		if !seen[r.ID] {
			results = append(results, r)
		}
	}
	if err := rows.Err(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

func buildSearchPromptsFTSQuery(ftsQuery, project string, limit int) (string, []any) {
	sqlQ := `
		SELECT p.id, ifnull(p.sync_id, '') as sync_id, p.session_id, p.content, ifnull(p.project, '') as project, p.created_at
		FROM prompts_fts fts
		CROSS JOIN user_prompts p ON p.id = fts.rowid
		WHERE prompts_fts MATCH ?
	`
	args := []any{ftsQuery}

	if project != "" {
		sqlQ += " AND p.project = ?"
		args = append(args, project)
	}

	sqlQ += " ORDER BY fts.rank LIMIT ?"
	return sqlQ, append(args, limit)
}

func buildSearchFTSQuery(ftsQuery string, shortTerms []string, opts SearchOptions, limit int) (string, []any) {
	return buildSearchFTSQueryWithColumns(`o.id, ifnull(o.sync_id, '') as sync_id, o.session_id, o.type, o.title, o.content, o.tool_name, o.project,
	       o.scope, o.org, o.topic_key, o.revision_count, o.duplicate_count, o.last_seen_at, o.review_after, o.pinned, o.created_at, o.updated_at, o.deleted_at, o.superseded_by_sync_id`, ftsQuery, shortTerms, opts, limit)
}

func buildSearchPreviewFTSQuery(ftsQuery string, shortTerms []string, opts SearchOptions, limit int) (string, []any) {
	return buildSearchFTSQueryWithColumns(`o.id, ifnull(o.sync_id, '') as sync_id, o.type, o.title,
	       substr(o.content, 1, 300) as preview, length(o.content) > 300 as truncated,
	       o.project, o.topic_key, o.scope, o.org, o.review_after, o.pinned, o.created_at`, ftsQuery, shortTerms, opts, limit)
}

func buildSearchFTSQueryWithColumns(columns, ftsQuery string, shortTerms []string, opts SearchOptions, limit int) (string, []any) {
	rawRank := fmt.Sprintf(
		"bm25(observations_fts, %.1f, %.1f, 0.0, 0.0, 0.0, %.1f)",
		searchFTSTitleWeight,
		searchFTSContentWeight,
		searchFTSTopicKeyWeight,
	)
	compositeRank := fmt.Sprintf(`
		%s * (
			1.0 +
			CASE WHEN o.pinned THEN %.2f ELSE 0.0 END +
			%.2f * (1.0 / (1.0 + MAX(0.0, julianday('now') - COALESCE(julianday(o.last_seen_at), julianday(o.updated_at), julianday(o.created_at), julianday('now'))) / %.1f)) +
			%.2f * ((MAX(0, COALESCE(o.revision_count, 0)) + MAX(0, COALESCE(o.duplicate_count, 0))) / (MAX(0, COALESCE(o.revision_count, 0)) + MAX(0, COALESCE(o.duplicate_count, 0)) + %.1f))
		)`,
		rawRank,
		searchPinnedBoost,
		searchRecencyBoost,
		searchRecencyHalfScoreDays,
		searchStabilityBoost,
		searchStabilityDiminishingScale,
	)
	sqlQ := `
		SELECT ` + columns + `,
		       ` + rawRank + ` AS rank
		FROM observations_fts fts
		CROSS JOIN observations o ON o.id = fts.rowid
		WHERE observations_fts MATCH ? AND o.deleted_at IS NULL
	`
	args := []any{ftsQuery}

	if len(shortTerms) > 0 {
		groups, groupArgs := searchLIKETermGroups(shortTerms)
		sqlQ += " AND (" + strings.Join(groups, " AND ") + ")"
		args = append(args, groupArgs...)
	}
	if opts.Type != "" {
		sqlQ += " AND o.type = ?"
		args = append(args, opts.Type)
	}
	if opts.Project != "" {
		sqlQ += " AND LOWER(o.project) = ?"
		args = append(args, opts.Project)
	}
	if opts.Scope != "" {
		sqlQ += " AND o.scope = ?"
		args = append(args, normalizeScope(opts.Scope))
	}
	if opts.Org != "" {
		sqlQ += " AND o.org = ?"
		args = append(args, opts.Org)
	}

	sqlQ += " ORDER BY " + compositeRank + " ASC, COALESCE(NULLIF(o.sync_id, ''), printf('%020d', o.id)) ASC, o.id ASC LIMIT ?"
	return sqlQ, append(args, limit)
}

// searchFullMatchesFirst is the default search: any term matches, but relevance
// alone can rank partial matches above full ones, so the first half of the limit
// (rounded up) is reserved for what "all" returns for the query as written. The
// "any" ranking of its longest distinct terms fills the remaining places without
// repeating a memory.
func searchFullMatchesFirst[T any](query string, opts SearchOptions, limit int, id func(T) int64, search func(string, SearchOptions) ([]T, error)) ([]T, error) {
	terms := distinctTerms(relevanceTerms(query))
	if len(terms) == 0 {
		return []T{}, nil
	}
	if len(terms) > maxDefaultRelevanceTerms {
		slices.SortStableFunc(terms, func(a, b string) int {
			return utf8.RuneCountInString(b) - utf8.RuneCountInString(a)
		})
		terms = terms[:maxDefaultRelevanceTerms]
	}
	opts.Limit, opts.MatchMode = (limit+1)/2, "all"
	results, err := search(query, opts)
	if err != nil {
		return nil, err
	}
	opts.Limit, opts.MatchMode = limit, "any"
	ranked, err := search(strings.Join(terms, " "), opts)
	if err != nil {
		return nil, err
	}
	seen := make(map[int64]bool, len(results))
	for _, r := range results {
		seen[id(r)] = true
	}
	for _, r := range ranked {
		if len(results) >= limit {
			break
		}
		if !seen[id(r)] {
			results = append(results, r)
		}
	}
	return results, nil
}

// planSearch keeps ranked FTS for every query with a term trigram FTS5 can
// match. "any" needs one term, so it drops the shorter ones; "all" returns them
// in shortTerms as extra conditions. With onlyShort, FTS5 cannot serve the query
// and the LIKE fallback takes shortTerms.
func planSearch(query, matchMode string) (ftsQuery string, shortTerms []string, onlyShort bool, err error) {
	terms := searchTerms(query)
	if matchMode == "any" {
		terms = relevanceTerms(query)
	}
	if slices.ContainsFunc(terms, isShortFTSTerm) {
		if err := validateShortTermFTSQuery(query); err != nil {
			return "", nil, false, err
		}
		var ftsTerms []string
		for _, term := range terms {
			if isShortFTSTerm(term) {
				shortTerms = append(shortTerms, term)
			} else {
				ftsTerms = append(ftsTerms, term)
			}
		}
		if len(ftsTerms) == 0 {
			return "", shortTerms, true, nil
		}
		terms = ftsTerms
		query = strings.Join(ftsTerms, " ")
	}
	if matchMode != "any" {
		return sanitizeFTS(query), shortTerms, false, nil
	}
	if len(terms) == 0 && query != "" {
		// Only quotes or spaces: an empty phrase matches nothing, while an
		// empty FTS5 expression is a syntax error.
		return `""`, nil, false, nil
	}
	return sanitizeFTSCandidates(strings.Join(terms, " ")), nil, false, nil
}

// relevanceTerms are the search terms without the sentence punctuation around them.
func relevanceTerms(query string) []string {
	terms := searchTerms(query)
	for i, term := range terms {
		terms[i] = trimSentencePunctuation(term)
	}
	return terms
}

// distinctTerms drops repeated terms and keeps the first position of each.
func distinctTerms(terms []string) []string {
	seen := make(map[string]bool, len(terms))
	var distinct []string
	for _, term := range terms {
		if !seen[term] {
			seen[term] = true
			distinct = append(distinct, term)
		}
	}
	return distinct
}

// trimSentencePunctuation removes the punctuation a sentence puts around a
// word. A term that would become too short for FTS5 is returned unchanged, so
// "Go:" keeps its ranked literal search.
func trimSentencePunctuation(term string) string {
	trimmed := strings.Trim(strings.TrimRight(strings.TrimLeft(term, "¿¡"), "?!.,;:"), `"`)
	if isShortFTSTerm(trimmed) {
		return term
	}
	return trimmed
}

// hasShortFTSTerm reports whether a query has a term trigram FTS5 cannot
// match. Those terms use bounded, escaped LIKE conditions instead.
func hasShortFTSTerm(query string) bool {
	return slices.ContainsFunc(searchTerms(query), isShortFTSTerm)
}

// ftsDroppedMarks are the combining marks that FTS5 removes with
// remove_diacritics 1. It keeps every other mark, such as Thai vowels.
const ftsDroppedMarks = "\u0300\u0301\u0302\u0303\u0304\u0306\u0307\u0308\u0309\u030a\u030b\u030c\u030f\u0311\u031b\u0323\u0324\u0325\u0326\u0327\u0328\u032d\u032e\u0330\u0331"

// isShortFTSTerm counts the characters the tokenizer indexes.
func isShortFTSTerm(term string) bool {
	runes := 0
	for _, r := range term {
		if !strings.ContainsRune(ftsDroppedMarks, r) {
			runes++
		}
	}
	return runes < 3
}

func searchTerms(query string) []string {
	var terms []string
	for _, term := range strings.Fields(query) {
		term = strings.Trim(term, `"`)
		if term != "" {
			terms = append(terms, term)
		}
	}
	return terms
}

func escapeLIKE(term string) string {
	term = strings.ReplaceAll(term, `\`, `\\`)
	term = strings.ReplaceAll(term, `%`, `\%`)
	return strings.ReplaceAll(term, `_`, `\_`)
}

func buildSearchLIKEQuery(terms []string, opts SearchOptions, limit int) (string, []any) {
	return buildSearchLIKEQueryWithColumns(`o.id, ifnull(o.sync_id, '') as sync_id, o.session_id, o.type, o.title, o.content, o.tool_name, o.project,
	       o.scope, o.org, o.topic_key, o.revision_count, o.duplicate_count, o.last_seen_at, o.review_after, o.pinned, o.created_at, o.updated_at, o.deleted_at, o.superseded_by_sync_id`, terms, opts, limit)
}

func buildSearchPreviewLIKEQuery(terms []string, opts SearchOptions, limit int) (string, []any) {
	return buildSearchLIKEQueryWithColumns(`o.id, ifnull(o.sync_id, '') as sync_id, o.type, o.title,
	       substr(o.content, 1, 300) as preview, length(o.content) > 300 as truncated,
	       o.project, o.topic_key, o.scope, o.org, o.review_after, o.pinned, o.created_at`, terms, opts, limit)
}

// searchLIKETermGroups builds one escaped condition per term over the columns
// observations_fts indexes.
func searchLIKETermGroups(terms []string) (groups []string, args []any) {
	for _, term := range terms {
		groups = append(groups, `(o.title LIKE ? ESCAPE '\' OR o.content LIKE ? ESCAPE '\' OR o.tool_name LIKE ? ESCAPE '\' OR o.type LIKE ? ESCAPE '\' OR o.project LIKE ? ESCAPE '\' OR o.topic_key LIKE ? ESCAPE '\')`)
		pattern := "%" + escapeLIKE(term) + "%"
		for range 6 {
			args = append(args, pattern)
		}
	}
	return groups, args
}

func buildSearchLIKEQueryWithColumns(columns string, terms []string, opts SearchOptions, limit int) (string, []any) {
	sqlQ := `
		SELECT ` + columns + `,
		       0.0 AS rank
		FROM observations o
		WHERE o.deleted_at IS NULL
	`
	termGroups, args := searchLIKETermGroups(terms)
	joiner := " AND "
	if opts.MatchMode == "any" {
		joiner = " OR "
	}
	sqlQ += " AND (" + strings.Join(termGroups, joiner) + ")"
	if opts.Type != "" {
		sqlQ += " AND o.type = ?"
		args = append(args, opts.Type)
	}
	if opts.Project != "" {
		sqlQ += " AND LOWER(o.project) = ?"
		args = append(args, opts.Project)
	}
	if opts.Scope != "" {
		sqlQ += " AND o.scope = ?"
		args = append(args, normalizeScope(opts.Scope))
	}
	if opts.Org != "" {
		sqlQ += " AND o.org = ?"
		args = append(args, opts.Org)
	}
	sqlQ += " ORDER BY datetime(o.updated_at) DESC, o.id DESC LIMIT ?"
	return sqlQ, append(args, limit)
}

func buildPromptLIKEQuery(query, project string, limit int) (string, []any) {
	sqlQ := `
		SELECT p.id, ifnull(p.sync_id, '') as sync_id, p.session_id, p.content, ifnull(p.project, '') as project, p.created_at
		FROM user_prompts p
		WHERE `
	args := []any{}
	termGroups := make([]string, 0)
	for _, term := range searchTerms(query) {
		termGroups = append(termGroups, `(p.content LIKE ? ESCAPE '\' OR p.project LIKE ? ESCAPE '\')`)
		pattern := "%" + escapeLIKE(term) + "%"
		args = append(args, pattern, pattern)
	}
	sqlQ += "(" + strings.Join(termGroups, " AND ") + ")"
	if project != "" {
		sqlQ += " AND p.project = ?"
		args = append(args, project)
	}
	sqlQ += " ORDER BY p.created_at DESC, p.id DESC LIMIT ?"
	return sqlQ, append(args, limit)
}

// ─── Stats ───────────────────────────────────────────────────────────────────

func (s *Store) Stats() (*Stats, error) {
	return s.StatsContext(context.Background())
}

// StatsContext returns aggregate counts and project names with cancellation.
func (s *Store) StatsContext(ctx context.Context) (*Stats, error) {
	return s.statsForProject(ctx, "")
}

// StatsProject returns aggregate counts restricted to one project. Selection
// policy belongs to callers; this method only applies the supplied scope.
func (s *Store) StatsProject(project string) (*Stats, error) {
	return s.StatsProjectContext(context.Background(), project)
}

// StatsProjectContext returns aggregate counts for one project with cancellation.
func (s *Store) StatsProjectContext(ctx context.Context, project string) (*Stats, error) {
	project, _ = NormalizeProject(project)
	if strings.TrimSpace(project) == "" {
		return nil, fmt.Errorf("project is required")
	}
	return s.statsForProject(ctx, project)
}

func (s *Store) statsForProject(ctx context.Context, project string) (*Stats, error) {
	stats, _, err := s.statsForProjectLimit(ctx, project, 0)
	return stats, err
}

// ContextStats returns aggregate counts, at most maxProjects project names, and
// the exact project total. Public Stats and StatsProject retain complete lists.
func (s *Store) ContextStats(project string, maxProjects int) (*Stats, int, error) {
	if maxProjects <= 0 {
		return nil, 0, fmt.Errorf("max projects must be positive")
	}
	if project != "" {
		project, _ = NormalizeProject(project)
		if strings.TrimSpace(project) == "" {
			return nil, 0, fmt.Errorf("project is required")
		}
	}
	return s.statsForProjectLimit(context.Background(), project, maxProjects)
}

func (s *Store) statsForProjectLimit(ctx context.Context, project string, maxProjects int) (*Stats, int, error) {
	stats := &Stats{}
	args := []any{}
	where := ""
	if project != "" {
		where = " WHERE LOWER(project) = ?"
		args = append(args, project)
	}
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions"+where, args...).Scan(&stats.TotalSessions); err != nil {
		return nil, 0, err
	}
	observationsFilter := ""
	if project != "" {
		observationsFilter = " AND LOWER(project) = ?"
	}
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM observations WHERE deleted_at IS NULL"+observationsFilter, args...).Scan(&stats.TotalObservations); err != nil {
		return nil, 0, err
	}
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM user_prompts"+where, args...).Scan(&stats.TotalPrompts); err != nil {
		return nil, 0, err
	}

	projectColumns := "project"
	if maxProjects > 0 {
		projectColumns += ", MAX(created_at) AS latest_created_at"
	}
	projectsQuery := "SELECT " + projectColumns + " FROM observations WHERE project IS NOT NULL AND deleted_at IS NULL"
	if project != "" {
		projectsQuery += " AND LOWER(project) = ?"
	}
	projectsQuery += " GROUP BY project ORDER BY MAX(created_at) DESC"
	if maxProjects > 0 {
		// Retain the grouped recency order and explicitly order the outer
		// result before LIMIT, without adding a tie-breaker.
		// The window counts all groups before LIMIT, in the same snapshot as
		// the returned names, without hydrating every group through the driver.
		projectsQuery = "SELECT project, COUNT(*) OVER () FROM (" + projectsQuery + ") ORDER BY latest_created_at DESC LIMIT ?"
		args = append(args, maxProjects)
	}
	rows, err := s.queryContextSection(ctx, s.db, projectsQuery, args...)
	if err != nil {
		return nil, 0, err
	}

	totalProjects := 0
	for rows.Next() {
		var projectName string
		var scanErr error
		if maxProjects > 0 {
			scanErr = rows.Scan(&projectName, &totalProjects)
		} else {
			scanErr = rows.Scan(&projectName)
			totalProjects++
		}
		if scanErr != nil {
			_ = rows.Close()
			return nil, 0, scanErr
		}
		stats.Projects = append(stats.Projects, projectName)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, 0, err
	}
	if err := rows.Close(); err != nil {
		return nil, 0, err
	}

	return stats, totalProjects, nil
}

// ─── Project Existence ───────────────────────────────────────────────────────

// ProjectExists returns true if the named project has at least one record in
// any of observations, sessions, prompts, or enrollment tables.
// Uses a single UNION ALL LIMIT 1 query for efficiency (REQ-315).
// The sync_enrolled_projects branch ensures a project enrolled via EnrollProject()
// without any other data is still recognized (JC1).
func (s *Store) ProjectExists(name string) (bool, error) {
	return s.ProjectExistsContext(context.Background(), name)
}

// ProjectExistsContext supports cancellation while validating a project.
func (s *Store) ProjectExistsContext(ctx context.Context, name string) (bool, error) {
	// Use LOWER(project) = ? so legacy data stored with mixed-case names
	// (created before project normalization was enforced on writes) is found
	// when queried with the current normalized (lowercase) name. The caller
	// is expected to pass an already-normalized name (NormalizeProject result).
	const query = `
SELECT 1 FROM (
  SELECT project FROM observations WHERE LOWER(project) = ? AND deleted_at IS NULL
  UNION ALL
  SELECT project FROM sessions WHERE LOWER(project) = ?
  UNION ALL
  SELECT project FROM user_prompts WHERE LOWER(project) = ?
  UNION ALL
  SELECT project FROM sync_enrolled_projects WHERE LOWER(project) = ?
) LIMIT 1`
	var dummy int
	err := s.db.QueryRowContext(ctx, query, name, name, name, name).Scan(&dummy)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// ─── Context Formatting ─────────────────────────────────────────────────────

// ContextOptions tunes FormatContextWithOptions, capping how many rows each
// section of the "## Memory from Previous Sessions" block renders.
//
// Every field follows the same convention:
//   - 0  uses that section's legacy default.
//   - >0 caps the section at that many rows.
//   - <0 omits the section entirely, including its "### ..." header.
//
// The legacy defaults are Sessions 5, Prompts 10, Observations
// s.cfg.MaxContextResults, and Pinned unlimited (no SQL LIMIT) — exactly
// what FormatContext has always produced, so a zero-value ContextOptions{}
// reproduces FormatContext's output byte-for-byte. See issue #163
// (bounded-size injection).
type ContextOptions struct {
	// OlderHistory opts into a bounded overview outside the recent window.
	OlderHistory bool

	// MaxBytes caps the complete rendered context in bytes. Zero preserves the
	// unbounded legacy output; a positive value returns at most that many bytes.
	MaxBytes int

	// Observations caps the "### Recent Observations" section (unpinned).
	Observations int

	// Prompts caps the "### Recent User Prompts" section.
	Prompts int

	// Sessions caps the "### Recent Sessions" section.
	Sessions int

	// Pinned caps the "### Pinned" section.
	Pinned int

	// Compact drops the inline content preview from observation-shaped
	// bullets — both "### Pinned" and "### Recent Observations" render
	// `- [type] **title**` instead of `- [type] **title**: <300 chars of
	// body>`. Sessions and prompts bullets are unaffected.
	Compact bool
}

// FormatContext is a thin wrapper around FormatContextWithOptions using a
// zero-value ContextOptions, preserving the pre-ContextOptions call
// signature so existing callers and tests keep working unchanged.
func (s *Store) FormatContext(project, scope string) (string, error) {
	return s.FormatContextWithOptions(project, scope, ContextOptions{})
}

// FormatContextWithOptions renders the "## Memory from Previous Sessions"
// markdown block for the given project/scope, honoring the per-section caps
// and Compact rendering in opts. See ContextOptions for the cap convention.
func (s *Store) FormatContextWithOptions(project, scope string, opts ContextOptions) (string, error) {
	return s.FormatContextWithOptionsContext(context.Background(), project, scope, opts)
}

// FormatContextWithOptionsContext honors cancellation for all reads used to build context.
func (s *Store) FormatContextWithOptionsContext(ctx context.Context, project, scope string, opts ContextOptions) (string, error) {
	var (
		sessions     []SessionSummary
		pinned       []Observation
		observations []Observation
		prompts      []Prompt
		err          error
	)

	if opts.Sessions >= 0 {
		limit := opts.Sessions
		if limit == 0 {
			limit = 5
		}
		if sessions, err = s.recentSessions(ctx, project, limit); err != nil {
			return "", err
		}
	}

	if opts.Pinned >= 0 {
		limit := opts.Pinned
		if opts.MaxBytes > 0 {
			// Even an empty compact bullet ("- [] ****\n") costs 10 bytes.
			// One extra row guarantees the rendered prefix exceeds the budget
			// when more rows exist, preserving the final truncation marker.
			byteLimit := opts.MaxBytes/len("- [] ****\n") + 1
			if limit == 0 || limit > byteLimit {
				limit = byteLimit
			}
		}
		if pinned, err = s.pinnedObservationsLimit(ctx, project, scope, limit, opts.Compact); err != nil {
			return "", err
		}
	}

	var olderGroups []historyGroup
	if opts.OlderHistory {
		now := time.Now().UTC()
		if s.contextHistoryNow != nil {
			now = s.contextHistoryNow().UTC()
		}
		observations, olderGroups, err = s.contextHistory(ctx, project, scope, opts.Observations, now, opts.Compact)
		if err != nil {
			return "", err
		}
		if opts.Observations < 0 {
			observations = nil
		}
	} else if opts.Observations >= 0 {
		limit := opts.Observations
		if limit == 0 {
			limit = s.cfg.MaxContextResults
		}
		if observations, err = s.recentUnpinnedObservations(ctx, project, scope, limit, opts.Compact); err != nil {
			return "", err
		}
	}

	if opts.Prompts >= 0 {
		limit := opts.Prompts
		if limit == 0 {
			limit = 10
		}
		if prompts, err = s.recentPrompts(ctx, project, limit); err != nil {
			return "", err
		}
	}

	if len(sessions) == 0 && len(pinned) == 0 && len(observations) == 0 && len(prompts) == 0 && len(olderGroups) == 0 {
		return "", nil
	}

	var b strings.Builder
	b.WriteString("## Memory from Previous Sessions\n\n")

	if len(sessions) > 0 {
		b.WriteString("### Recent Sessions\n")
		for _, sess := range sessions {
			if opts.MaxBytes > 0 && b.Len() > opts.MaxBytes {
				break
			}
			summary := ""
			if sess.Summary != nil {
				summary = fmt.Sprintf(": %s", truncate(*sess.Summary, 200))
			}
			fmt.Fprintf(&b, "- **%s** (%s)%s [%d observations]\n",
				sess.Project, timeutil.FormatLocal(sess.StartedAt), summary, sess.ObservationCount)
		}
		b.WriteString("\n")
	}

	if len(prompts) > 0 {
		b.WriteString("### Recent User Prompts\n")
		for _, p := range prompts {
			if opts.MaxBytes > 0 && b.Len() > opts.MaxBytes {
				break
			}
			fmt.Fprintf(&b, "- %s: %s\n", timeutil.FormatLocal(p.CreatedAt), truncate(p.Content, 200))
		}
		b.WriteString("\n")
	}

	if len(pinned) > 0 {
		b.WriteString("### Pinned\n")
		for _, obs := range pinned {
			if opts.MaxBytes > 0 && b.Len() > opts.MaxBytes {
				break
			}
			writeObservationBullet(&b, obs, opts.Compact)
		}
		b.WriteString("\n")
	}

	if len(observations) > 0 {
		b.WriteString("### Recent Observations\n")
		for _, obs := range observations {
			if opts.MaxBytes > 0 && b.Len() > opts.MaxBytes {
				break
			}
			writeObservationBullet(&b, obs, opts.Compact)
		}
		b.WriteString("\n")
	}

	if opts.OlderHistory {
		budget := 2048
		if opts.MaxBytes > 0 {
			budget = min(budget, opts.MaxBytes/4)
		}
		older := renderContextHistory(olderGroups, budget)
		if older != "" {
			return limitContextBytes(b.String(), positiveContextRemainder(opts.MaxBytes, len(older))) + older, nil
		}
	}
	return limitContextBytes(b.String(), opts.MaxBytes), nil
}

const contextTruncationMarker = "\n[truncated]\n"

// limitContextBytes caps rendered context without splitting a UTF-8 sequence.
// When the marker fits, it replaces the final part of the context to make the
// omission explicit while keeping the result within maxBytes.
func limitContextBytes(context string, maxBytes int) string {
	if maxBytes <= 0 || len(context) <= maxBytes {
		return context
	}
	if maxBytes < len(contextTruncationMarker) {
		return truncateUTF8Prefix(context, maxBytes)
	}
	return truncateUTF8Prefix(context, maxBytes-len(contextTruncationMarker)) + contextTruncationMarker
}

func truncateUTF8Prefix(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if maxBytes >= len(s) {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

// FormatCompactionContext returns runtime context that is strictly limited to
// one persisted session. The session's project is derived from the store and
// is never supplied by the caller. All reads honor ctx.
// A positive maxBytes caps the text and puts the memories before the prompts,
// so the cut drops the prompts first.
func (s *Store) FormatCompactionContext(ctx context.Context, sessionID string, maxBytes int) (string, error) {
	session, err := s.GetSessionContext(ctx, sessionID)
	if err != nil {
		return "", err
	}

	project, _ := NormalizeProject(session.Project)
	var observationCount int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM observations WHERE session_id = ? AND LOWER(project) = ? AND deleted_at IS NULL`, session.ID, project).Scan(&observationCount); err != nil {
		return "", err
	}
	pinned, err := s.compactionObservations(ctx, session.ID, project, true, 0)
	if err != nil {
		return "", err
	}
	observations, err := s.compactionObservations(ctx, session.ID, project, false, s.cfg.MaxContextResults)
	if err != nil {
		return "", err
	}
	prompts, err := s.compactionPrompts(ctx, session.ID, project, 10)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString("## Memory from This Session\n\n")
	b.WriteString("### Session\n")
	summary := ""
	if session.Summary != nil {
		summary = fmt.Sprintf(": %s", truncate(*session.Summary, 200))
	}
	fmt.Fprintf(&b, "- **%s** (%s)%s [%d observations]\n\n", session.ID, timeutil.FormatLocal(session.StartedAt), summary, observationCount)

	writePrompts := func() {
		if len(prompts) == 0 {
			return
		}
		b.WriteString("### Recent User Prompts\n")
		for _, p := range prompts {
			fmt.Fprintf(&b, "- %s: %s\n", timeutil.FormatLocal(p.CreatedAt), truncate(p.Content, 200))
		}
		b.WriteString("\n")
	}
	if maxBytes <= 0 {
		writePrompts()
	}
	if len(pinned) > 0 {
		b.WriteString("### Pinned\n")
		for _, obs := range pinned {
			fmt.Fprintf(&b, "- [%s] **%s**: %s\n", obs.Type, obs.Title, truncate(obs.Content, 300))
		}
		b.WriteString("\n")
	}
	if len(observations) > 0 {
		b.WriteString("### Recent Observations\n")
		for _, obs := range observations {
			fmt.Fprintf(&b, "- [%s] **%s**: %s\n", obs.Type, obs.Title, truncate(obs.Content, 300))
		}
		b.WriteString("\n")
	}
	if maxBytes > 0 {
		writePrompts()
	}

	return limitContextBytes(b.String(), maxBytes), nil
}

// writeObservationBullet renders one observation-shaped bullet shared by the
// "### Pinned" and "### Recent Observations" loops in FormatContextWithOptions,
// so both sections stay byte-for-byte in sync — a future formatting change
// (truncate length, redaction) now only has one place to land instead of two
// copies that can drift apart. When compact is true it drops the inline
// content preview; otherwise it appends up to 300 chars of obs.Content.
func writeObservationBullet(b *strings.Builder, obs Observation, compact bool) {
	if compact {
		fmt.Fprintf(b, "- [%s] **%s**\n", obs.Type, obs.Title)
	} else {
		fmt.Fprintf(b, "- [%s] **%s**: %s\n",
			obs.Type, obs.Title, truncate(obs.Content, 300))
	}
}

// ─── Export / Import ─────────────────────────────────────────────────────────

func (s *Store) Export() (*ExportData, error) {
	return s.exportWithProjectScope("")
}

// HasProjectOwnedSessions reports whether any session requires ownership-mode sync.
func (s *Store) HasProjectOwnedSessions() (bool, error) {
	var found int
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions WHERE ownership_mode = ?)`, SessionOwnershipProjectOwned).Scan(&found)
	return found != 0, err
}

// HasProjectOwnedSessionsForProject reports whether project requires ownership-mode sync.
func (s *Store) HasProjectOwnedSessionsForProject(project string) (bool, error) {
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return s.HasProjectOwnedSessions()
	}
	var found int
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions WHERE project = ? AND ownership_mode = ?)`, project, SessionOwnershipProjectOwned).Scan(&found)
	return found != 0, err
}

// ExportProject returns an export restricted to records relevant to a single
// normalized project. This avoids full-database exports when only one project
// needs to sync.
func (s *Store) ExportProject(project string) (*ExportData, error) {
	normalizedProject, _ := NormalizeProject(project)
	normalizedProject = strings.TrimSpace(normalizedProject)
	if normalizedProject == "" {
		return nil, fmt.Errorf("project is required")
	}
	return s.exportWithProjectScope(normalizedProject)
}

// projectObservationSet preserves legacy session ownership for blank project rows
// while allowing direct project lookups to use their indexes.
const projectObservationSet = `
	SELECT sync_id FROM observations WHERE project = ?
	UNION ALL
	SELECT o.sync_id FROM sessions s
	JOIN observations o ON o.session_id = s.id
	WHERE s.project = ? AND (o.project IS NULL OR o.project = '')`

// ExportRelationMutations returns relation upsert mutations for non-orphaned
// relation rows whose source and target observations are available locally.
func (s *Store) ExportRelationMutations(project string) ([]SyncMutation, error) {
	normalizedProject, _ := NormalizeProject(project)
	normalizedProject = strings.TrimSpace(normalizedProject)

	query := `
		SELECT r.sync_id, r.source_id, r.target_id, r.relation, r.reason, r.evidence, r.confidence,
		       r.judgment_status, r.marked_by_actor, r.marked_by_kind, r.marked_by_model,
		       r.session_id, coalesce(nullif(src.project, ''), src_s.project, ''), r.created_at, r.updated_at
		FROM memory_relations r
		JOIN observations src ON src.sync_id = r.source_id AND src.deleted_at IS NULL
		JOIN observations tgt ON tgt.sync_id = r.target_id AND tgt.deleted_at IS NULL
		LEFT JOIN sessions src_s ON src_s.id = src.session_id
		LEFT JOIN sessions tgt_s ON tgt_s.id = tgt.session_id
		WHERE r.judgment_status != ?`
	args := []any{JudgmentStatusOrphaned}
	if normalizedProject != "" {
		query = `WITH project_observations AS (` + projectObservationSet + `)
			SELECT r.sync_id, r.source_id, r.target_id, r.relation, r.reason, r.evidence, r.confidence,
			       r.judgment_status, r.marked_by_actor, r.marked_by_kind, r.marked_by_model,
			       r.session_id, ?, r.created_at, r.updated_at
			FROM memory_relations r
			JOIN observations src ON src.sync_id = r.source_id AND src.deleted_at IS NULL
			JOIN observations tgt ON tgt.sync_id = r.target_id AND tgt.deleted_at IS NULL
			WHERE r.judgment_status != ?
			  AND r.source_id IN (SELECT sync_id FROM project_observations)
			  AND r.target_id IN (SELECT sync_id FROM project_observations)`
		args = []any{normalizedProject, normalizedProject, normalizedProject, JudgmentStatusOrphaned}
	}
	query += ` ORDER BY r.created_at, r.sync_id`

	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, fmt.Errorf("export relation mutations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	mutations := []SyncMutation{}
	for rows.Next() {
		var p syncRelationPayload
		if err := rows.Scan(
			&p.SyncID, &p.SourceID, &p.TargetID, &p.Relation, &p.Reason, &p.Evidence, &p.Confidence,
			&p.JudgmentStatus, &p.MarkedByActor, &p.MarkedByKind, &p.MarkedByModel,
			&p.SessionID, &p.Project, &p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("export relation mutations: scan: %w", err)
		}
		payload, err := json.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("export relation mutations: marshal %s: %w", p.SyncID, err)
		}
		mutations = append(mutations, SyncMutation{
			Entity:     SyncEntityRelation,
			EntityKey:  strings.TrimSpace(p.SyncID),
			Op:         SyncOpUpsert,
			Payload:    string(payload),
			Project:    strings.TrimSpace(p.Project),
			OccurredAt: p.UpdatedAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("export relation mutations: rows: %w", err)
	}
	return mutations, nil
}

// ExportLocalDeleteTombstones projects locally retained hard-delete intent into canonical mutations.
func (s *Store) ExportLocalDeleteTombstones(project string) ([]SyncMutation, error) {
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	where, args := "active = 1", []any{}
	if project != "" {
		where += " AND project = ?"
		args = append(args, project)
	}
	mutations := make([]SyncMutation, 0)
	rows, err := s.queryItHook(s.db, `SELECT entity, entity_key, ifnull(session_id, ''), project, deleted_at, hard_delete, superseded_by_sync_id FROM sync_delete_tombstones WHERE entity IN (?, ?) AND `+where, append([]any{SyncEntityObservation, SyncEntitySession}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("export local delete tombstones: %w", err)
	}
	for rows.Next() {
		var entity, key, sessionID, rowProject, deletedAt string
		var hardDelete bool
		var provenance *string
		if err := rows.Scan(&entity, &key, &sessionID, &rowProject, &deletedAt, &hardDelete, &provenance); err != nil {
			return nil, closeRowsWithError(rows, err)
		}
		var payload any
		if entity == SyncEntityObservation {
			payload = syncObservationPayload{SyncID: key, SessionID: sessionID, Project: nullableString(rowProject), Deleted: true, DeletedAt: &deletedAt, HardDelete: hardDelete, SupersededBySyncID: provenance}
		} else {
			payload = syncSessionPayload{ID: key, Project: rowProject, Deleted: true, DeletedAt: &deletedAt, HardDelete: hardDelete}
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, closeRowsWithError(rows, err)
		}
		mutations = append(mutations, SyncMutation{Entity: entity, EntityKey: key, Op: SyncOpDelete, Payload: string(raw), Project: rowProject, OccurredAt: deletedAt})
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	promptWhere, promptArgs := "1 = 1", []any{}
	if project != "" {
		promptWhere += " AND coalesce(nullif(p.project, ''), nullif(s.project, ''), ifnull((SELECT st.project FROM sync_delete_tombstones st WHERE st.entity = 'session' AND st.entity_key = p.session_id AND st.active = 1), '')) = ?"
		promptArgs = append(promptArgs, project)
	}
	promptRows, err := s.queryItHook(s.db, `
		SELECT p.sync_id, ifnull(p.session_id, ''), coalesce(nullif(p.project, ''), nullif(s.project, ''), ifnull((SELECT st.project FROM sync_delete_tombstones st WHERE st.entity = 'session' AND st.entity_key = p.session_id AND st.active = 1), '')), p.deleted_at, ifnull(p.source_inbox_id, '')
		FROM prompt_tombstones p LEFT JOIN sessions s ON s.id = p.session_id
		WHERE `+promptWhere, promptArgs...)
	if err != nil {
		return nil, fmt.Errorf("export local prompt tombstones: %w", err)
	}
	for promptRows.Next() {
		var syncID, sessionID, rowProject, deletedAt, inboxID string
		if err := promptRows.Scan(&syncID, &sessionID, &rowProject, &deletedAt, &inboxID); err != nil {
			return nil, closeRowsWithError(promptRows, err)
		}
		raw, err := json.Marshal(syncPromptPayload{SyncID: syncID, SessionID: sessionID, Project: nullableString(rowProject), SourceInboxID: inboxID, Deleted: true, DeletedAt: &deletedAt, HardDelete: true})
		if err != nil {
			return nil, closeRowsWithError(promptRows, err)
		}
		mutations = append(mutations, SyncMutation{Entity: SyncEntityPrompt, EntityKey: syncID, Op: SyncOpDelete, Payload: string(raw), Project: rowProject, OccurredAt: deletedAt})
	}
	if err := promptRows.Close(); err != nil {
		return nil, err
	}
	if err := promptRows.Err(); err != nil {
		return nil, err
	}
	rank := map[string]int{SyncEntityObservation: 0, SyncEntityPrompt: 1, SyncEntitySession: 2}
	sort.Slice(mutations, func(i, j int) bool {
		if rank[mutations[i].Entity] != rank[mutations[j].Entity] {
			return rank[mutations[i].Entity] < rank[mutations[j].Entity]
		}
		if mutations[i].OccurredAt != mutations[j].OccurredAt {
			return mutations[i].OccurredAt < mutations[j].OccurredAt
		}
		return mutations[i].EntityKey < mutations[j].EntityKey
	})
	return mutations, nil
}

// exportWithProjectScope reads sessions.project through ifnull(): an export is how
// data leaves the store before a repair, so it must not be the one path that
// refuses to read the legacy unowned rows the operator is trying to rescue.
func (s *Store) exportWithProjectScope(project string) (_ *ExportData, err error) {
	data := &ExportData{
		Version:    currentExportVersion,
		ExportedAt: Now(),
	}

	sessionQuery := "SELECT id, ifnull(project, ''), directory, ifnull(ownership_mode, ''), started_at, ended_at, summary FROM sessions"
	sessionArgs := []any{}
	if project != "" {
		sessionQuery += ` WHERE id IN (
			SELECT id FROM sessions WHERE project = ?
			UNION
			SELECT session_id FROM observations WHERE project = ?
			UNION
			SELECT session_id FROM user_prompts WHERE project = ?
		)`
		sessionArgs = append(sessionArgs, project, project, project)
	}
	sessionQuery += " ORDER BY started_at"

	// Sessions
	rows, err := s.queryItHook(s.db,
		sessionQuery,
		sessionArgs...,
	)
	if err != nil {
		return nil, fmt.Errorf("export sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var sess Session
		if err := rows.Scan(&sess.ID, &sess.Project, &sess.Directory, &sess.OwnershipMode, &sess.StartedAt, &sess.EndedAt, &sess.Summary); err != nil {
			return nil, err
		}
		data.Sessions = append(data.Sessions, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Observations
	obsQuery := `SELECT ` + observationSelectColumns + `
	 FROM observations`
	obsArgs := []any{}
	if project != "" {
		obsQuery += ` WHERE id IN (SELECT id FROM observations WHERE project = ?
			UNION ALL
			SELECT o.id FROM sessions s JOIN observations o ON o.session_id = s.id
			WHERE s.project = ? AND (o.project IS NULL OR o.project = ''))`
		obsArgs = append(obsArgs, project, project)
	}
	obsQuery += " ORDER BY id"
	obsRows, err := s.queryItHook(s.db, obsQuery, obsArgs...)
	if err != nil {
		return nil, fmt.Errorf("export observations: %w", err)
	}
	defer obsRows.Close()
	for obsRows.Next() {
		var o Observation
		if err := scanObservationRow(obsRows, &o); err != nil {
			return nil, err
		}
		data.Observations = append(data.Observations, o)
	}
	if err := obsRows.Err(); err != nil {
		return nil, err
	}

	// Prompts
	promptQuery := "SELECT id, ifnull(sync_id, '') as sync_id, session_id, content, ifnull(project, '') as project, created_at, ifnull(source_inbox_id, '') FROM user_prompts"
	promptArgs := []any{}
	if project != "" {
		promptQuery += ` WHERE id IN (SELECT id FROM user_prompts WHERE project = ?
			UNION ALL
			SELECT p.id FROM sessions s JOIN user_prompts p ON p.session_id = s.id
			WHERE s.project = ? AND (p.project IS NULL OR p.project = ''))`
		promptArgs = append(promptArgs, project, project)
	}
	promptQuery += " ORDER BY id"
	promptRows, err := s.queryItHook(s.db, promptQuery, promptArgs...)
	if err != nil {
		return nil, fmt.Errorf("export prompts: %w", err)
	}
	defer promptRows.Close()
	for promptRows.Next() {
		var p Prompt
		if err := promptRows.Scan(&p.ID, &p.SyncID, &p.SessionID, &p.Content, &p.Project, &p.CreatedAt, &p.SourceInboxID); err != nil {
			return nil, err
		}
		data.Prompts = append(data.Prompts, p)
	}
	if err := promptRows.Err(); err != nil {
		return nil, err
	}

	tombstoneProject := `coalesce(nullif(t.project, ''), nullif(s.project, ''), (SELECT st.project FROM sync_delete_tombstones st WHERE st.entity = 'session' AND st.entity_key = t.session_id AND st.active = 1), '')`
	tombstoneQuery := `SELECT t.sync_id, ifnull(t.session_id, ''), ` + tombstoneProject + `, ifnull(t.source_inbox_id, ''), t.deleted_at FROM prompt_tombstones t LEFT JOIN sessions s ON s.id = t.session_id`
	tombstoneArgs := []any{}
	if project != "" {
		tombstoneQuery += ` WHERE ` + tombstoneProject + ` = ?`
		tombstoneArgs = append(tombstoneArgs, project)
	}
	tombstoneQuery += ` ORDER BY t.sync_id`
	tombstoneRows, err := s.queryItHook(s.db, tombstoneQuery, tombstoneArgs...)
	if err != nil {
		return nil, fmt.Errorf("export prompt tombstones: %w", err)
	}
	for tombstoneRows.Next() {
		var tombstone PromptTombstone
		if err := tombstoneRows.Scan(&tombstone.SyncID, &tombstone.SessionID, &tombstone.Project, &tombstone.SourceInboxID, &tombstone.DeletedAt); err != nil {
			return nil, closeRowsWithError(tombstoneRows, err)
		}
		data.PromptTombstones = append(data.PromptTombstones, tombstone)
	}
	if err := tombstoneRows.Close(); err != nil {
		return nil, err
	}
	if err := tombstoneRows.Err(); err != nil {
		return nil, err
	}

	// Relations are direct-backup metadata, not sync payloads. They are selected
	// separately so every persisted judgment and supersession field is retained.
	relationQuery := `
		SELECT r.sync_id, ifnull(r.source_id, ''), ifnull(r.target_id, ''), r.relation,
		       r.reason, r.evidence, r.confidence, r.judgment_status,
		       r.marked_by_actor, r.marked_by_kind, r.marked_by_model, r.session_id,
		       r.superseded_at, superseding.sync_id, r.created_at, r.updated_at
		FROM memory_relations r
		LEFT JOIN memory_relations superseding ON superseding.id = r.superseded_by_relation_id`
	relationArgs := []any{}
	if project != "" {
		relationQuery = `WITH project_observations AS (` + projectObservationSet + `)
			SELECT r.sync_id, ifnull(r.source_id, ''), ifnull(r.target_id, ''), r.relation,
			       r.reason, r.evidence, r.confidence, r.judgment_status,
			       r.marked_by_actor, r.marked_by_kind, r.marked_by_model, r.session_id,
			       r.superseded_at, superseding.sync_id, r.created_at, r.updated_at
			FROM memory_relations r
			LEFT JOIN memory_relations superseding ON superseding.id = r.superseded_by_relation_id
			WHERE r.source_id IN (SELECT sync_id FROM project_observations)
			  AND r.target_id IN (SELECT sync_id FROM project_observations)`
		relationArgs = append(relationArgs, project, project)
	}
	relationQuery += " ORDER BY r.created_at, r.sync_id"
	relationRows, err := s.queryItHook(s.db, relationQuery, relationArgs...)
	if err != nil {
		return nil, fmt.Errorf("export relations: %w", err)
	}
	defer func() { _ = relationRows.Close() }()
	for relationRows.Next() {
		var relation BackupRelation
		if err := relationRows.Scan(
			&relation.SyncID, &relation.SourceID, &relation.TargetID, &relation.Relation,
			&relation.Reason, &relation.Evidence, &relation.Confidence, &relation.JudgmentStatus,
			&relation.MarkedByActor, &relation.MarkedByKind, &relation.MarkedByModel, &relation.SessionID,
			&relation.SupersededAt, &relation.SupersededByRelationSyncID, &relation.CreatedAt, &relation.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("export relations: scan: %w", err)
		}
		data.Relations = append(data.Relations, relation)
	}
	if err := relationRows.Err(); err != nil {
		return nil, fmt.Errorf("export relations: %w", err)
	}
	if err := relationRows.Close(); err != nil {
		return nil, fmt.Errorf("export relations: close: %w", err)
	}

	return data, nil
}

func (s *Store) Import(data *ExportData) (*ImportResult, error) {
	if data == nil {
		return nil, errors.New("import: export data is required")
	}
	if data.Version != "" && data.Version != legacyExportVersion && data.Version != currentExportVersion {
		return nil, fmt.Errorf("import: unsupported export version %q", data.Version)
	}
	// A blank or whitespace directory is a legitimate local partial session, so
	// it is accepted and preserved exactly as carried (engram#1287). Completion
	// happens through createSessionTx/startSessionTx's upsert CASE when a later
	// non-blank directory arrives under the same id.
	for _, sess := range data.Sessions {
		if err := validateSessionID(sess.ID); err != nil {
			return nil, fmt.Errorf("import session: %w", err)
		}
		if strings.TrimSpace(sess.OwnershipMode) != "" && !validSessionOwnershipMode(sess.OwnershipMode) {
			return nil, fmt.Errorf("import session %s: %w %q", sess.ID, ErrInvalidSessionOwnershipMode, sess.OwnershipMode)
		}
	}
	tx, err := s.beginTxHook()
	if err != nil {
		return nil, fmt.Errorf("import: begin tx: %w", err)
	}
	defer tx.Rollback()

	result := &ImportResult{}

	// Import sessions (skip duplicates)
	for _, sess := range data.Sessions {
		res, err := s.execHook(tx,
			`INSERT OR IGNORE INTO sessions (id, project, ownership_mode, directory, started_at, ended_at, summary)
			 VALUES (?, ?, COALESCE(?, 'shared'), ?, ?, ?, ?)`,
			sess.ID, sess.Project, nullableOwnershipMode(sess.OwnershipMode), sess.Directory, sess.StartedAt, sess.EndedAt, sess.Summary,
		)
		if err != nil {
			return nil, fmt.Errorf("import session %s: %w", sess.ID, err)
		}
		n, _ := res.RowsAffected()
		result.SessionsImported += int(n)
	}

	// Import observations (use new IDs — AUTOINCREMENT, skip duplicate sync IDs)
	for _, obs := range data.Observations {
		syncID := normalizeExistingSyncID(obs.SyncID, "obs")
		existing, lookupErr := s.getObservationBySyncIDTx(tx, syncID, true)
		if lookupErr != nil && lookupErr != sql.ErrNoRows {
			return nil, fmt.Errorf("import observation %d: %w", obs.ID, lookupErr)
		}
		if lookupErr == nil {
			// Import snapshots use timestamp ordering. A missing timestamp cannot
			// prove that the incoming snapshot is newer, so leave the local row
			// untouched in that case as well.
			incoming := normalizeComparableTimestamp(obs.UpdatedAt)
			current := normalizeComparableTimestamp(existing.UpdatedAt)
			if incoming == "" || current == "" || incoming <= current {
				result.ObservationsSkippedStale++
				continue
			}
			createdAt := obs.CreatedAt
			if normalizeComparableTimestamp(createdAt) == "" {
				createdAt = existing.CreatedAt
			}
			revisionCount := obs.RevisionCount
			if revisionCount <= 0 {
				revisionCount = existing.RevisionCount
			}
			duplicateCount := obs.DuplicateCount
			if duplicateCount <= 0 {
				duplicateCount = existing.DuplicateCount
			}
			// A snapshot from before org existed (#776) omits the field
			// entirely, decoding to nil — preserve the existing org rather
			// than clobbering it with NULL. A snapshot that carries org
			// (including an explicit empty string) always wins, same as
			// every other field here.
			org := obs.Org
			if org == nil {
				org = existing.Org
			}
			if _, err := s.execHook(tx, `UPDATE observations SET session_id = ?, type = ?, title = ?, content = ?, tool_name = CAST(? AS TEXT), project = ?, scope = ?, org = ?, topic_key = ?, normalized_hash = ?, revision_count = ?, duplicate_count = ?, last_seen_at = ?, review_after = ?, pinned = ?, created_at = ?, updated_at = ?, deleted_at = ? WHERE id = ?`,
				obs.SessionID, obs.Type, obs.Title, obs.Content, obs.ToolName, obs.Project, normalizeScope(obs.Scope), org, nullableString(normalizeTopicKey(derefString(obs.TopicKey))), hashNormalized(obs.Content), revisionCount, duplicateCount, obs.LastSeenAt, obs.ReviewAfter, obs.Pinned, createdAt, obs.UpdatedAt, obs.DeletedAt, existing.ID); err != nil {
				return nil, fmt.Errorf("import observation %d: %w", obs.ID, err)
			}
			if err := s.preserveObservationProvenanceTx(tx, syncID, obs.SupersededBySyncID); err != nil {
				return nil, fmt.Errorf("import observation provenance: %w", err)
			}
			result.ObservationsUpdated++
			continue
		}
		res, err := s.execHook(tx,
			`INSERT INTO observations (sync_id, session_id, type, title, content, tool_name, project, scope, org, topic_key, normalized_hash, revision_count, duplicate_count, last_seen_at, review_after, pinned, created_at, updated_at, deleted_at)
			 SELECT ?, ?, ?, ?, ?, ?, CAST(? AS TEXT), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
			 WHERE NOT EXISTS (SELECT 1 FROM observations WHERE sync_id = ?)`,
			syncID,
			obs.SessionID,
			obs.Type,
			obs.Title,
			obs.Content,
			obs.ToolName,
			obs.Project,
			normalizeScope(obs.Scope),
			obs.Org,
			nullableString(normalizeTopicKey(derefString(obs.TopicKey))),
			hashNormalized(obs.Content),
			maxInt(obs.RevisionCount, 1),
			maxInt(obs.DuplicateCount, 1),
			obs.LastSeenAt,
			obs.ReviewAfter,
			obs.Pinned,
			obs.CreatedAt,
			obs.UpdatedAt,
			obs.DeletedAt,
			syncID,
		)
		if err != nil {
			return nil, fmt.Errorf("import observation %d: %w", obs.ID, err)
		}
		n, _ := res.RowsAffected()
		if err := s.preserveObservationProvenanceTx(tx, syncID, obs.SupersededBySyncID); err != nil {
			return nil, fmt.Errorf("import observation provenance: %w", err)
		}
		result.ObservationsImported += int(n)
	}

	// Restore deletion identities before admitting prompts from this backup.
	for _, tombstone := range data.PromptTombstones {
		if tombstone.SyncID == "" {
			return nil, errors.New("import prompt tombstone: sync id is required")
		}
		if tombstone.SourceInboxID != "" && strings.TrimSpace(tombstone.SessionID) == "" {
			return nil, fmt.Errorf("import prompt tombstone %q: session id is required for source inbox id", tombstone.SyncID)
		}
		// Validate before matching or removing prompts: the entire import must roll back on conflict.
		var establishedSession, establishedInbox string
		identityErr := tx.QueryRow(`SELECT ifnull(session_id, ''), ifnull(source_inbox_id, '') FROM prompt_tombstones WHERE sync_id = ?`, tombstone.SyncID).Scan(&establishedSession, &establishedInbox)
		if identityErr != nil && !errors.Is(identityErr, sql.ErrNoRows) {
			return nil, fmt.Errorf("import prompt tombstone %q: check identity: %w", tombstone.SyncID, identityErr)
		}
		if identityErr == nil && ((tombstone.SessionID != "" && establishedSession != "" && tombstone.SessionID != establishedSession) || (tombstone.SourceInboxID != "" && establishedInbox != "" && tombstone.SourceInboxID != establishedInbox)) {
			return nil, fmt.Errorf("import prompt tombstone %q: %w", tombstone.SyncID, ErrPulledPromptIdentityInvalid)
		}
		rows, err := s.queryItHook(tx, `SELECT p.sync_id, p.session_id, ifnull(p.project, ''), ifnull(p.source_inbox_id, ''), ifnull(s.project, '') FROM user_prompts p LEFT JOIN sessions s ON s.id = p.session_id WHERE p.sync_id = ? OR (? != '' AND p.session_id = ? AND p.source_inbox_id = ?)`, tombstone.SyncID, tombstone.SourceInboxID, tombstone.SessionID, tombstone.SourceInboxID)
		if err != nil {
			return nil, fmt.Errorf("import prompt tombstone %q: load local prompts: %w", tombstone.SyncID, err)
		}
		type deletedPrompt struct{ syncID, sessionID, project, inboxID, sessionProject string }
		var matched []deletedPrompt
		for rows.Next() {
			var prompt deletedPrompt
			if err := rows.Scan(&prompt.syncID, &prompt.sessionID, &prompt.project, &prompt.inboxID, &prompt.sessionProject); err != nil {
				return nil, fmt.Errorf("import prompt tombstone %q: scan local prompt: %w", tombstone.SyncID, closeRowsWithError(rows, err))
			}
			matched = append(matched, prompt)
		}
		if err := closeRowsWithError(rows, rows.Err()); err != nil {
			return nil, fmt.Errorf("import prompt tombstone %q: read local prompts: %w", tombstone.SyncID, err)
		}
		for _, prompt := range matched {
			owner := prompt.project
			if strings.TrimSpace(owner) == "" {
				owner = prompt.sessionProject
			}
			incoming := derefString(tombstone.Project)
			if strings.TrimSpace(incoming) == "" {
				incoming = prompt.sessionProject
			}
			owner, _ = NormalizeProject(owner)
			incoming, _ = NormalizeProject(incoming)
			if owner != incoming {
				return nil, fmt.Errorf("import prompt tombstone %q: %w: project ownership conflict", tombstone.SyncID, ErrPulledPromptIdentityInvalid)
			}
			project, _ := NormalizeProject(prompt.project)
			if project == "" {
				project, err = s.resolveSessionProjectTx(tx, prompt.sessionID)
				if err != nil {
					return nil, fmt.Errorf("import prompt tombstone %q: resolve project: %w", prompt.syncID, err)
				}
			}
			if _, err := s.execHook(tx, `DELETE FROM user_prompts WHERE sync_id = ?`, prompt.syncID); err != nil {
				return nil, fmt.Errorf("import prompt tombstone %q: %w", prompt.syncID, err)
			}
			if err := s.recordPromptTombstoneTx(tx, prompt.syncID, prompt.sessionID, nullableString(project), prompt.inboxID, tombstone.DeletedAt); err != nil {
				return nil, fmt.Errorf("import prompt tombstone %q: %w", prompt.syncID, err)
			}
			enrolled, err := isProjectEnrolledTx(tx, project)
			if err != nil {
				return nil, fmt.Errorf("import prompt tombstone %q: check enrollment: %w", prompt.syncID, err)
			}
			if enrolled {
				deletedAt := tombstone.DeletedAt
				payload := syncPromptPayload{SyncID: prompt.syncID, SessionID: prompt.sessionID, SourceInboxID: prompt.inboxID, Project: nullableString(project), Deleted: true, HardDelete: true, DeletedAt: &deletedAt}
				if err := s.enqueueSyncMutationTx(tx, SyncEntityPrompt, prompt.syncID, SyncOpDelete, payload); err != nil {
					return nil, fmt.Errorf("import prompt tombstone %q: enqueue delete: %w", prompt.syncID, err)
				}
			} else {
				changed, err := s.supersedeDeletedEntityMutationTx(tx, SyncEntityPrompt, prompt.syncID, project)
				if err != nil {
					return nil, fmt.Errorf("import prompt tombstone %q: supersede mutation: %w", prompt.syncID, err)
				}
				if err := s.refreshSupersededProjectLifecycleTx(tx, project, changed); err != nil {
					return nil, err
				}
			}
		}
		if err := s.recordPromptTombstoneTx(tx, tombstone.SyncID, tombstone.SessionID, tombstone.Project, tombstone.SourceInboxID, tombstone.DeletedAt); err != nil {
			return nil, fmt.Errorf("import prompt tombstone %q: %w", tombstone.SyncID, err)
		}
	}
	// Import prompts
	for _, p := range data.Prompts {
		if p.SourceInboxID != "" {
			deleted, err := promptInboxDeletedTx(tx, p.SessionID, p.SourceInboxID)
			if err != nil {
				return nil, fmt.Errorf("import prompt %d: %w", p.ID, err)
			}
			if deleted {
				continue
			}
		}
		syncID := normalizeExistingSyncID(p.SyncID, "prompt")
		var tombstoneDeletedAt string
		var deletedInboxID string
		if err := tx.QueryRow(`SELECT deleted_at, ifnull(source_inbox_id, '') FROM prompt_tombstones WHERE sync_id = ?`, syncID).Scan(&tombstoneDeletedAt, &deletedInboxID); err == nil {
			if deletedInboxID != "" || isStalePromptUpsert(syncPromptPayload{CreatedAt: p.CreatedAt}, tombstoneDeletedAt) {
				continue
			}
			if _, err := s.execHook(tx, `DELETE FROM prompt_tombstones WHERE sync_id = ?`, syncID); err != nil {
				return nil, fmt.Errorf("import prompt %d: remove tombstone: %w", p.ID, err)
			}
		} else if err != sql.ErrNoRows {
			return nil, fmt.Errorf("import prompt %d: %w", p.ID, err)
		}
		if p.SourceInboxID != "" {
			var existingID int64
			var existingSession, existingIdentity, existingProject, sessionProject string
			err := tx.QueryRow(`SELECT p.id, p.session_id, ifnull(p.source_inbox_id, ''), ifnull(p.project, ''), ifnull(s.project, '') FROM user_prompts p LEFT JOIN sessions s ON s.id = p.session_id WHERE p.sync_id = ? ORDER BY p.id DESC LIMIT 1`, syncID).Scan(&existingID, &existingSession, &existingIdentity, &existingProject, &sessionProject)
			if err != nil && err != sql.ErrNoRows {
				return nil, fmt.Errorf("import prompt %d: lookup identity: %w", p.ID, err)
			}
			if err == nil {
				localProject := strings.TrimSpace(existingProject)
				incomingProject := strings.TrimSpace(p.Project)
				if localProject == "" {
					localProject = strings.TrimSpace(sessionProject)
				}
				if incomingProject == "" {
					incomingProject = strings.TrimSpace(sessionProject)
				}
				localProject, _ = NormalizeProject(localProject)
				incomingProject, _ = NormalizeProject(incomingProject)
				if existingSession != p.SessionID || localProject != incomingProject || (existingIdentity != "" && existingIdentity != p.SourceInboxID) {
					return nil, fmt.Errorf("import prompt %d: conflicting inbox identity", p.ID)
				}
				if existingIdentity == "" {
					res, err := s.execHook(tx, `UPDATE user_prompts SET source_inbox_id = ? WHERE id = ? AND (source_inbox_id IS NULL OR source_inbox_id = '') AND NOT EXISTS (SELECT 1 FROM user_prompts WHERE session_id = ? AND source_inbox_id = ?)`, p.SourceInboxID, existingID, p.SessionID, p.SourceInboxID)
					if err != nil {
						return nil, fmt.Errorf("import prompt %d: adopt identity: %w", p.ID, err)
					}
					updated, err := res.RowsAffected()
					if err != nil || updated != 1 {
						return nil, fmt.Errorf("import prompt %d: inbox identity already owned: %v", p.ID, err)
					}
					var canonical syncPromptPayload
					if err := tx.QueryRow(`SELECT sync_id, session_id, content, created_at, source_inbox_id FROM user_prompts WHERE id = ?`, existingID).Scan(&canonical.SyncID, &canonical.SessionID, &canonical.Content, &canonical.CreatedAt, &canonical.SourceInboxID); err != nil {
						return nil, fmt.Errorf("import prompt %d: read adopted prompt: %w", p.ID, err)
					}
					canonical.Project = nullableString(localProject)
					enrolled, err := isProjectEnrolledTx(tx, localProject)
					if err != nil {
						return nil, fmt.Errorf("import prompt %d: check enrollment: %w", p.ID, err)
					}
					if enrolled {
						if err := s.enqueueSyncMutationTx(tx, SyncEntityPrompt, syncID, SyncOpUpsert, canonical); err != nil {
							return nil, fmt.Errorf("import prompt %d: enqueue adopted identity: %w", p.ID, err)
						}
					}
				}
			}
		}
		res, err := s.execHook(tx,
			`INSERT INTO user_prompts (sync_id, session_id, content, project, created_at, source_inbox_id)
			 SELECT ?, ?, ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM user_prompts WHERE sync_id = ? OR (session_id = ? AND source_inbox_id = ?))`,
			syncID, p.SessionID, p.Content, p.Project, p.CreatedAt, nullableString(p.SourceInboxID), syncID, p.SessionID, nullableString(p.SourceInboxID),
		)
		if err != nil {
			return nil, fmt.Errorf("import prompt %d: %w", p.ID, err)
		}
		n, _ := res.RowsAffected()
		result.PromptsImported += int(n)
	}

	// Relations are imported only after all observation endpoints have been
	// written. A missing endpoint aborts and rolls back the transaction unless
	// the relation is explicitly orphaned for audit preservation.
	importedRelations := make(map[string]bool, len(data.Relations))
	for _, relation := range data.Relations {
		if strings.TrimSpace(relation.SyncID) == "" {
			return nil, errors.New("import relation: sync id is required")
		}
		judgmentStatus := relation.JudgmentStatus
		if isOrphanedBackupRelation(judgmentStatus) {
			judgmentStatus = JudgmentStatusOrphaned
		}
		for _, endpoint := range []struct {
			role   string
			syncID string
		}{
			{role: "source", syncID: relation.SourceID},
			{role: "target", syncID: relation.TargetID},
		} {
			if strings.TrimSpace(endpoint.syncID) == "" {
				return nil, fmt.Errorf("import relation %s: relation endpoint %s is required", relation.SyncID, endpoint.role)
			}
			var exists bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM observations WHERE sync_id = ?)`, endpoint.syncID).Scan(&exists); err != nil {
				return nil, fmt.Errorf("import relation %s: check %s endpoint: %w", relation.SyncID, endpoint.role, err)
			}
			if !exists && judgmentStatus != JudgmentStatusOrphaned {
				return nil, fmt.Errorf("import relation %s: relation endpoint %s not found", relation.SyncID, endpoint.role)
			}
		}
		res, err := s.execHook(tx, `INSERT OR IGNORE INTO memory_relations
			(sync_id, source_id, target_id, relation, reason, evidence, confidence, judgment_status,
			 marked_by_actor, marked_by_kind, marked_by_model, session_id, superseded_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			relation.SyncID, relation.SourceID, relation.TargetID, relation.Relation,
			relation.Reason, relation.Evidence, relation.Confidence, judgmentStatus,
			relation.MarkedByActor, relation.MarkedByKind, relation.MarkedByModel, relation.SessionID,
			relation.SupersededAt, relation.CreatedAt, relation.UpdatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("import relation %s: %w", relation.SyncID, err)
		}
		inserted, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("import relation %s: rows affected: %w", relation.SyncID, err)
		}
		importedRelations[relation.SyncID] = inserted == 1
	}
	for _, relation := range data.Relations {
		if relation.SupersededByRelationSyncID == nil {
			continue
		}
		var supersedingID int64
		if err := tx.QueryRow(`SELECT id FROM memory_relations WHERE sync_id = ?`, *relation.SupersededByRelationSyncID).Scan(&supersedingID); err != nil {
			if err == sql.ErrNoRows {
				return nil, fmt.Errorf("import relation %s: superseding relation %s not found", relation.SyncID, *relation.SupersededByRelationSyncID)
			}
			return nil, fmt.Errorf("import relation %s: lookup superseding relation: %w", relation.SyncID, err)
		}
		if !importedRelations[relation.SyncID] {
			continue
		}
		if _, err := s.execHook(tx, `UPDATE memory_relations SET superseded_by_relation_id = ? WHERE sync_id = ?`, supersedingID, relation.SyncID); err != nil {
			return nil, fmt.Errorf("import relation %s: set superseding relation: %w", relation.SyncID, err)
		}
	}

	if err := s.commitHook(tx); err != nil {
		return nil, fmt.Errorf("import: commit: %w", err)
	}

	return result, nil
}

// isOrphanedBackupRelation permits missing observation endpoints only for audit
// rows that normalize to the exact orphaned status. Accepted variants are stored
// canonically so every downstream consumer continues to recognize them.
func isOrphanedBackupRelation(status string) bool {
	return strings.ToLower(strings.TrimSpace(status)) == JudgmentStatusOrphaned
}

type ImportResult struct {
	SessionsImported         int `json:"sessions_imported"`
	ObservationsImported     int `json:"observations_imported"`
	ObservationsUpdated      int `json:"observations_updated"`
	ObservationsSkippedStale int `json:"observations_skipped_stale"`
	PromptsImported          int `json:"prompts_imported"`
}

// ─── Sync Chunk Tracking ─────────────────────────────────────────────────────

// GetSyncedChunks returns local-target chunk IDs for backwards compatibility.
func (s *Store) GetSyncedChunks() (map[string]bool, error) {
	return s.GetSyncedChunksForTarget(LocalChunkTargetKey)
}

// GetSyncedChunksForTarget returns chunk IDs tracked for a specific sync target.
func (s *Store) GetSyncedChunksForTarget(targetKey string) (map[string]bool, error) {
	targetKey = normalizeChunkTargetKey(targetKey)
	// Transfer one driver row so generation checks protect the read without
	// repeating filesystem probes for every ID. Hex preserves opaque bytes:
	// decoding chunk_id directly from JSON would replace invalid UTF-8.
	rows, err := s.queryItHook(s.db, "SELECT json_group_array(hex(chunk_id)) FROM sync_chunks WHERE target_key = ?", targetKey)
	if err != nil {
		return nil, fmt.Errorf("get synced chunks: %w", err)
	}
	defer rows.Close()

	chunks := make(map[string]bool)
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var ids []string
		if err := json.Unmarshal([]byte(raw), &ids); err != nil {
			return nil, err
		}
		for _, id := range ids {
			decoded, err := hex.DecodeString(id)
			if err != nil {
				return nil, err
			}
			chunks[string(decoded)] = true
		}
	}
	return chunks, rows.Err()
}

// RecordSyncedChunk marks a local-target chunk as imported/exported.
func (s *Store) RecordSyncedChunk(chunkID string) error {
	return s.RecordSyncedChunkForTarget(LocalChunkTargetKey, chunkID)
}

// RecordSyncedChunkForTarget marks a chunk as imported/exported for a target.
func (s *Store) RecordSyncedChunkForTarget(targetKey, chunkID string) error {
	targetKey = normalizeChunkTargetKey(targetKey)
	_, err := s.execHook(s.db,
		"INSERT OR IGNORE INTO sync_chunks (target_key, chunk_id) VALUES (?, ?)",
		targetKey, chunkID,
	)
	return err
}

// ─── Local Sync State & Mutation Journal ─────────────────────────────────────

// foreignCloudProject excludes the reserved inbox, which has its own lifecycle.
func foreignCloudProject(target string) string {
	if target == SyncInboxTargetKey || !strings.HasPrefix(target, DefaultSyncTargetKey+":") {
		return ""
	}
	return strings.TrimPrefix(target, DefaultSyncTargetKey+":")
}

func (s *Store) GetSyncState(targetKey string) (*SyncState, error) {
	targetKey = normalizeSyncTargetKey(targetKey)
	if project := foreignCloudProject(targetKey); project != "" {
		enrolled, err := s.IsProjectEnrolled(project)
		if err != nil {
			return nil, err
		}
		if !enrolled {
			state, err := s.getSyncState(targetKey)
			if errors.Is(err, sql.ErrNoRows) {
				return &SyncState{TargetKey: targetKey, Lifecycle: SyncLifecycleIdle}, nil
			}
			return state, err
		}
	}
	if err := s.ensureSyncState(targetKey); err != nil {
		return nil, err
	}
	return s.getSyncState(targetKey)
}

func (s *Store) ListPendingSyncMutations(targetKey string, limit int) ([]SyncMutation, error) {
	targetKey = normalizeSyncTargetKey(targetKey)
	if isSyncInboxTarget(targetKey) {
		return []SyncMutation{}, nil
	}
	if limit <= 0 {
		limit = 100
	}
	// Only return mutations for enrolled projects or empty-project (global) mutations.
	// Empty-project mutations always sync regardless of enrollment.
	rows, err := s.queryItHook(s.db, `
		SELECT sm.seq, sm.target_key, sm.entity, sm.entity_key, sm.op, sm.payload, sm.source, sm.project, sm.occurred_at, sm.acked_at, sm.disposition, ifnull(sm.disposition_reason, ''), ifnull(sm.disposition_evidence, ''), sm.disposition_at
		FROM sync_mutations sm
		LEFT JOIN sync_enrolled_projects sep ON sm.project = sep.project
		WHERE sm.target_key = ? AND sm.acked_at IS NULL AND sm.disposition = 'pending'
		  AND (sm.project = '' OR sep.project IS NOT NULL)
		ORDER BY sm.seq ASC
		LIMIT ?`, targetKey, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var mutations []SyncMutation
	for rows.Next() {
		var mutation SyncMutation
		if err := rows.Scan(&mutation.Seq, &mutation.TargetKey, &mutation.Entity, &mutation.EntityKey, &mutation.Op, &mutation.Payload, &mutation.Source, &mutation.Project, &mutation.OccurredAt, &mutation.AckedAt, &mutation.Disposition, &mutation.DispositionReason, &mutation.DispositionEvidence, &mutation.DispositionAt); err != nil {
			return nil, err
		}
		mutations = append(mutations, mutation)
	}
	return mutations, rows.Err()
}

// cloudProjectTargetKeyPattern matches the project-scoped cloud targets in
// sync_state. The reserved cloud inbox target also matches the pattern and must
// be excluded explicitly wherever the pattern aggregates project state.
const cloudProjectTargetKeyPattern = "cloud:%"

// CloudSyncSummary returns status across project-scoped cloud targets only.
// It deliberately excludes the legacy global cloud target because explicit cloud
// sync records state under cloud:<project>, and the reserved cloud inbox target
// because the inbox is not a project.
func (s *Store) CloudSyncSummary() (CloudSyncSummary, error) {
	var summary CloudSyncSummary
	var lastSuccess, lastError, reasonCode sql.NullString
	err := s.db.QueryRow(`
		WITH latest_error AS (
			SELECT last_error, reason_code
			FROM sync_state
			WHERE target_key LIKE ? AND target_key <> ? AND last_error IS NOT NULL
			ORDER BY updated_at DESC, target_key ASC
			LIMIT 1
		)
		SELECT MAX(sync_state.last_success_at), latest_error.last_error, latest_error.reason_code
		FROM sync_state
		LEFT JOIN latest_error ON TRUE
		WHERE sync_state.target_key LIKE ? AND sync_state.target_key <> ?`, cloudProjectTargetKeyPattern, SyncInboxTargetKey, cloudProjectTargetKeyPattern, SyncInboxTargetKey).Scan(&lastSuccess, &lastError, &reasonCode)
	if err != nil {
		return CloudSyncSummary{}, err
	}
	if lastSuccess.Valid {
		summary.LastSuccessAt = lastSuccess.String
	}
	if lastError.Valid {
		summary.LastError = lastError.String
	}
	if reasonCode.Valid {
		summary.ReasonCode = reasonCode.String
	}
	err = s.db.QueryRow(`
		SELECT COUNT(*)
		FROM sync_mutations sm
		JOIN sync_enrolled_projects sep ON sm.project = sep.project
		WHERE sm.target_key LIKE ? AND sm.target_key <> ? AND sm.acked_at IS NULL AND sm.disposition = 'pending'`, cloudProjectTargetKeyPattern, SyncInboxTargetKey).Scan(&summary.PendingMutations)
	if err != nil {
		return CloudSyncSummary{}, err
	}
	return summary, nil
}

// MaxPendingSyncMutationSeq returns the highest sequence eligible for pending sync
// on targetKey, or zero when none exists. Like ListPendingSyncMutationsAfterSeq,
// only unacknowledged pending mutations for enrolled or global projects qualify;
// sync_state counters do not determine this bound.
func (s *Store) MaxPendingSyncMutationSeq(targetKey string) (int64, error) {
	targetKey = normalizeSyncTargetKey(targetKey)
	if isSyncInboxTarget(targetKey) {
		return 0, nil
	}
	var seq int64
	err := s.db.QueryRow(`
		SELECT COALESCE(MAX(sm.seq), 0)
		FROM sync_mutations sm
		LEFT JOIN sync_enrolled_projects sep ON sm.project = sep.project
		WHERE sm.target_key = ? AND sm.acked_at IS NULL AND sm.disposition = 'pending'
		  AND (sm.project = '' OR sep.project IS NOT NULL)`, targetKey).Scan(&seq)
	return seq, err
}

func (s *Store) ListPendingSyncMutationsAfterSeq(targetKey string, afterSeq int64, limit int) ([]SyncMutation, error) {
	targetKey = normalizeSyncTargetKey(targetKey)
	if isSyncInboxTarget(targetKey) {
		return []SyncMutation{}, nil
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.queryItHook(s.db, `
		SELECT sm.seq, sm.target_key, sm.entity, sm.entity_key, sm.op, sm.payload, sm.source, sm.project, sm.occurred_at, sm.acked_at, sm.disposition, ifnull(sm.disposition_reason, ''), ifnull(sm.disposition_evidence, ''), sm.disposition_at
		FROM sync_mutations sm
		LEFT JOIN sync_enrolled_projects sep ON sm.project = sep.project
		WHERE sm.target_key = ? AND sm.acked_at IS NULL AND sm.disposition = 'pending'
		  AND sm.seq > ?
		  AND (sm.project = '' OR sep.project IS NOT NULL)
		ORDER BY sm.seq ASC
		LIMIT ?`, targetKey, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	mutations := make([]SyncMutation, 0, limit)
	for rows.Next() {
		var mutation SyncMutation
		if err := rows.Scan(&mutation.Seq, &mutation.TargetKey, &mutation.Entity, &mutation.EntityKey, &mutation.Op, &mutation.Payload, &mutation.Source, &mutation.Project, &mutation.OccurredAt, &mutation.AckedAt, &mutation.Disposition, &mutation.DispositionReason, &mutation.DispositionEvidence, &mutation.DispositionAt); err != nil {
			return nil, err
		}
		mutations = append(mutations, mutation)
	}
	return mutations, rows.Err()
}

// QuarantineIrreparableSyncMutations explicitly disposes of pending mutations
// the existing legacy validator proves cannot be repaired from local state.
// It never acknowledges, rewrites, or deletes a mutation.
func (s *Store) QuarantineIrreparableSyncMutations(targetKey, project string, apply bool) (SyncMutationQuarantineReport, error) {
	report, _, err := s.quarantineIrreparableSyncMutations(targetKey, project, apply, 0, 0)
	return report, err
}

// QuarantineIrreparableSyncMutationsPage bounds automatic validation to at most
// 100 rows per transaction. nextSeq is zero when this scan reached its end.
// Manual/doctor callers retain the complete operation above.
func (s *Store) QuarantineIrreparableSyncMutationsPage(targetKey string, afterSeq int64, limit int) (SyncMutationQuarantineReport, int64, error) {
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	return s.quarantineIrreparableSyncMutations(targetKey, "", true, afterSeq, limit)
}

func (s *Store) quarantineIrreparableSyncMutations(targetKey, project string, apply bool, afterSeq int64, limit int) (SyncMutationQuarantineReport, int64, error) {
	targetKey = normalizeSyncTargetKey(targetKey)
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	report := SyncMutationQuarantineReport{Project: project, Applied: apply, Actions: []SyncMutationQuarantineAction{}}
	if isSyncInboxTarget(targetKey) {
		return report, 0, nil
	}
	var nextSeq int64
	var scanned int
	runTx := s.withTx
	if !apply {
		runTx = s.withReadTx
	}
	err := runTx(func(tx *sql.Tx) error {
		affectedProjects := map[string]struct{}{}
		quarantinedAny := false
		query := `SELECT seq, target_key, entity, entity_key, op, payload, source, project, occurred_at, acked_at
			FROM sync_mutations WHERE target_key = ? AND acked_at IS NULL AND disposition = 'pending'`
		args := []any{targetKey}
		if limit > 0 {
			query += ` AND seq > ?`
			args = append(args, afterSeq)
		}
		if project != "" {
			query += ` AND project = ?`
			args = append(args, project)
		}
		query += ` ORDER BY seq ASC`
		if limit > 0 {
			query += ` LIMIT ?`
			args = append(args, limit)
		}
		rows, err := s.queryItHook(tx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var mutation SyncMutation
			if err := rows.Scan(&mutation.Seq, &mutation.TargetKey, &mutation.Entity, &mutation.EntityKey, &mutation.Op, &mutation.Payload, &mutation.Source, &mutation.Project, &mutation.OccurredAt, &mutation.AckedAt); err != nil {
				return err
			}
			nextSeq = mutation.Seq
			scanned++
			evaluation, err := s.evaluateCloudUpgradeLegacyMutationTx(tx, mutation)
			if err != nil {
				return err
			}
			if !evaluation.hasIssue || evaluation.canRepair {
				continue
			}
			evidence, err := json.Marshal(map[string]any{"check": "sync_mutation_required_fields", "finding": evaluation.finding})
			if err != nil {
				return err
			}
			action := SyncMutationQuarantineAction{Seq: mutation.Seq, Project: mutation.Project, Entity: mutation.Entity, EntityKey: mutation.EntityKey, Op: mutation.Op, ReasonCode: evaluation.finding.ReasonCode, Message: evaluation.finding.Message, Evidence: string(evidence)}
			report.Actions = append(report.Actions, action)
			if !apply {
				continue
			}
			result, err := s.execHook(tx, `UPDATE sync_mutations SET disposition = 'quarantined', disposition_reason = ?, disposition_evidence = ?, disposition_at = datetime('now') WHERE target_key = ? AND seq = ? AND acked_at IS NULL AND disposition = 'pending'`, action.ReasonCode, action.Evidence, targetKey, action.Seq)
			if err != nil {
				return err
			}
			updated, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if updated == 0 {
				continue
			}
			quarantinedAny = true
			mutation.Project, _ = NormalizeProject(mutation.Project)
			if mutation.Project = strings.TrimSpace(mutation.Project); mutation.Project != "" {
				affectedProjects[mutation.Project] = struct{}{}
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if !apply || !quarantinedAny {
			return nil
		}
		if err := s.refreshSyncLifecycleTx(tx, targetKey); err != nil {
			return err
		}
		if targetKey == DefaultSyncTargetKey {
			for affectedProject := range affectedProjects {
				if err := s.refreshProjectSyncLifecycleTx(tx, affectedProject); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return SyncMutationQuarantineReport{}, 0, fmt.Errorf("quarantine irreparable sync mutations: %w", err)
	}
	if scanned < limit || limit == 0 {
		nextSeq = 0
	}
	return report, nextSeq, nil
}

// SupersedeUnenrolledLegacyMutations retires pending local upserts only when
// local delete evidence proves the entity is no longer current. It preserves the
// mutation, acknowledgement state, and recorded evidence; it never claims cloud
// delivery. An empty project evaluates every unenrolled project for doctor.
func (s *Store) SupersedeUnenrolledLegacyMutations(targetKey, project string, apply bool) (SyncMutationSupersedeReport, error) {
	targetKey = normalizeSyncTargetKey(targetKey)
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	report := SyncMutationSupersedeReport{Project: project, Applied: apply, Actions: []SyncMutationSupersedeAction{}}
	runTx := s.withTx
	if !apply {
		runTx = s.withReadTx
	}
	err := runTx(func(tx *sql.Tx) error {
		query := `SELECT seq, target_key, entity, entity_key, op, payload, source, project, occurred_at, acked_at
			FROM sync_mutations sm
			WHERE sm.target_key = ? AND sm.acked_at IS NULL AND sm.disposition = ?
			  AND sm.source = ? AND sm.op = ? AND sm.project != ''`
		args := []any{targetKey, SyncMutationDispositionPending, SyncSourceLocal, SyncOpUpsert}
		query += ` ORDER BY sm.seq ASC`
		rows, err := s.queryItHook(tx, query, args...)
		if err != nil {
			return err
		}
		candidates := make([]SyncMutation, 0)
		for rows.Next() {
			var mutation SyncMutation
			if err := rows.Scan(&mutation.Seq, &mutation.TargetKey, &mutation.Entity, &mutation.EntityKey, &mutation.Op, &mutation.Payload, &mutation.Source, &mutation.Project, &mutation.OccurredAt, &mutation.AckedAt); err != nil {
				return closeRowsWithError(rows, err)
			}
			// Legacy backfills retained raw project spelling. Qualify ownership
			// and enrollment with the same identity semantics as current writers.
			projectKey, _ := NormalizeProject(mutation.Project)
			if projectKey == "" || (project != "" && projectKey != project) {
				continue
			}
			enrolled, err := isProjectEnrolledTx(tx, projectKey)
			if err != nil {
				return closeRowsWithError(rows, err)
			}
			if enrolled {
				continue
			}
			current, err := s.localMutationHasDeleteEvidenceTx(tx, mutation)
			if err != nil {
				return closeRowsWithError(rows, err)
			}
			if current {
				candidates = append(candidates, mutation)
			}
		}
		if err := closeRowsWithError(rows, rows.Err()); err != nil {
			return err
		}

		affectedProjects := make(map[string]struct{})
		for _, mutation := range candidates {
			evidence, err := syncMutationSupersededEvidence(mutation, "doctor_local_reconciliation")
			if err != nil {
				return err
			}
			action := SyncMutationSupersedeAction{Seq: mutation.Seq, Project: mutation.Project, Entity: mutation.Entity, EntityKey: mutation.EntityKey, Op: mutation.Op, ReasonCode: SyncMutationSupersededReasonLocalEntityDeleted, Evidence: evidence}
			report.Actions = append(report.Actions, action)
			if !apply {
				continue
			}
			// Selection proves delete evidence for this sequence, not every
			// generation sharing the entity identity. Keep apply within that fence.
			result, err := s.execHook(tx, `UPDATE sync_mutations
				SET disposition = ?, disposition_reason = ?, disposition_evidence = ?, disposition_at = datetime('now')
				WHERE target_key = ? AND seq = ? AND acked_at IS NULL
				  AND disposition = ? AND source = ? AND op = ?`,
				SyncMutationDispositionSuperseded, action.ReasonCode, action.Evidence,
				mutation.TargetKey, mutation.Seq, SyncMutationDispositionPending, SyncSourceLocal, SyncOpUpsert)
			if err != nil {
				return err
			}
			changed, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if changed > 0 {
				affectedProjects[mutation.Project] = struct{}{}
			}
		}
		if !apply || len(affectedProjects) == 0 {
			return nil
		}
		if err := s.refreshSyncLifecycleTx(tx, targetKey); err != nil {
			return err
		}
		for affectedProject := range affectedProjects {
			if err := s.refreshProjectSyncLifecycleTx(tx, affectedProject); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return SyncMutationSupersedeReport{}, fmt.Errorf("supersede unenrolled legacy mutations: %w", err)
	}
	return report, nil
}

func (s *Store) localMutationHasDeleteEvidenceTx(tx *sql.Tx, mutation SyncMutation) (bool, error) {
	var exists bool
	switch mutation.Entity {
	case SyncEntitySession, SyncEntityObservation:
		err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sync_delete_tombstones WHERE entity = ? AND entity_key = ? AND project = ? AND active = 1)`, mutation.Entity, mutation.EntityKey, mutation.Project).Scan(&exists)
		if err != nil || exists {
			return exists, err
		}
	case SyncEntityPrompt:
		err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM prompt_tombstones WHERE sync_id = ? AND project = ?)`, mutation.EntityKey, mutation.Project).Scan(&exists)
		if err != nil || exists {
			return exists, err
		}
	default:
		return false, nil
	}
	return s.projectTombstoneSupersedesMutationTx(tx, mutation)
}

// projectTombstoneSupersedesMutationTx reports whether an active hard-delete
// tombstone for the mutation's project postdates the mutation. Only
// mutations recorded before the project was hard-deleted carry delete
// evidence: a project recreated under the same name journals fresh upserts
// that must still reach the cloud.
func (s *Store) projectTombstoneSupersedesMutationTx(tx *sql.Tx, mutation SyncMutation) (bool, error) {
	// Project-wide evidence cannot declare a live identity deleted. Hard project
	// deletion retains sessions referenced by another project, and legacy case
	// variants fold to one tombstone key while staying distinct projects, so
	// only a mutation whose entity row is gone carries delete evidence.
	var liveQuery string
	switch mutation.Entity {
	case SyncEntitySession:
		liveQuery = `SELECT EXISTS(SELECT 1 FROM sessions WHERE id = ?)`
	case SyncEntityObservation:
		liveQuery = `SELECT EXISTS(SELECT 1 FROM observations WHERE sync_id = ?)`
	case SyncEntityPrompt:
		liveQuery = `SELECT EXISTS(SELECT 1 FROM user_prompts WHERE sync_id = ?)`
	}
	if liveQuery != "" {
		var live bool
		if err := tx.QueryRow(liveQuery, mutation.EntityKey).Scan(&live); err != nil || live {
			return false, err
		}
	}
	projectKey, _ := NormalizeProject(strings.TrimSpace(mutation.Project))
	if projectKey == "" {
		return false, nil
	}
	var deletedAt string
	var hardDelete bool
	err := tx.QueryRow(`SELECT deleted_at, hard_delete FROM sync_delete_tombstones WHERE entity = ? AND entity_key = ? AND project = ? AND active = 1`, SyncEntityProject, projectKey, projectKey).Scan(&deletedAt, &hardDelete)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !hardDelete {
		return false, nil
	}
	occurredAt := normalizeComparableTimestamp(mutation.OccurredAt)
	deletedAt = normalizeComparableTimestamp(deletedAt)
	return occurredAt != "" && deletedAt != "" && occurredAt <= deletedAt, nil
}

func syncMutationSupersededEvidence(mutation SyncMutation, trigger string) (string, error) {
	evidence, err := json.Marshal(map[string]any{
		"entity":     mutation.Entity,
		"entity_key": mutation.EntityKey,
		"project":    mutation.Project,
		"trigger":    trigger,
	})
	return string(evidence), err
}

func (s *Store) supersedePendingLocalUpsertTx(tx *sql.Tx, targetKey, entity, entityKey, project, reason, evidence string) (bool, error) {
	result, err := s.execHook(tx, `UPDATE sync_mutations
		SET disposition = ?, disposition_reason = ?, disposition_evidence = ?, disposition_at = datetime('now')
		WHERE target_key = ? AND entity = ? AND entity_key = ? AND project = ?
		  AND op = ? AND source = ? AND acked_at IS NULL AND disposition = ?`,
		SyncMutationDispositionSuperseded, reason, evidence, targetKey, entity, entityKey, project,
		SyncOpUpsert, SyncSourceLocal, SyncMutationDispositionPending,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

func (s *Store) supersedeDeletedEntityMutationTx(tx *sql.Tx, entity, entityKey, project string) (bool, error) {
	mutation := SyncMutation{Entity: entity, EntityKey: entityKey, Project: project}
	evidence, err := syncMutationSupersededEvidence(mutation, "local_delete")
	if err != nil {
		return false, err
	}
	return s.supersedePendingLocalUpsertTx(tx, DefaultSyncTargetKey, entity, entityKey, project, SyncMutationSupersededReasonLocalEntityDeleted, evidence)
}

func (s *Store) refreshSupersededProjectLifecycleTx(tx *sql.Tx, project string, changed bool) error {
	if !changed {
		return nil
	}
	if err := s.refreshSyncLifecycleTx(tx, DefaultSyncTargetKey); err != nil {
		return err
	}
	return s.refreshProjectSyncLifecycleTx(tx, project)
}

func (s *Store) CountPendingNonEnrolledSyncMutations(targetKey string) ([]PendingSyncMutationProjectCount, error) {
	targetKey = normalizeSyncTargetKey(targetKey)
	if isSyncInboxTarget(targetKey) {
		return []PendingSyncMutationProjectCount{}, nil
	}
	rows, err := s.queryItHook(s.db, `
		SELECT sm.project, COUNT(*)
		FROM sync_mutations sm
		LEFT JOIN sync_enrolled_projects sep ON sm.project = sep.project
		WHERE sm.target_key = ?
		  AND sm.acked_at IS NULL
		  AND sm.disposition = 'pending'
		  AND sm.project != ''
		  AND sep.project IS NULL
		GROUP BY sm.project
		ORDER BY sm.project ASC`, targetKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := []PendingSyncMutationProjectCount{}
	for rows.Next() {
		var count PendingSyncMutationProjectCount
		if err := rows.Scan(&count.Project, &count.Count); err != nil {
			return nil, err
		}
		counts = append(counts, count)
	}
	return counts, rows.Err()
}

// SkipAckNonEnrolledMutations acks (marks as skipped) all pending mutations
// that belong to non-enrolled projects, preventing journal bloat. Empty-project
// mutations are never skipped — they always sync regardless of enrollment.
func (s *Store) SkipAckNonEnrolledMutations(targetKey string) (int64, error) {
	targetKey = normalizeSyncTargetKey(targetKey)
	if isSyncInboxTarget(targetKey) {
		return 0, nil
	}
	res, err := s.execHook(s.db, `
		UPDATE sync_mutations
		SET acked_at = datetime('now')
		WHERE target_key = ?
		  AND acked_at IS NULL
		  AND disposition = 'pending'
		  AND project != ''
		  AND project NOT IN (SELECT project FROM sync_enrolled_projects)`,
		targetKey,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) AckSyncMutations(targetKey string, lastAckedSeq int64) error {
	if isSyncInboxTarget(normalizeSyncTargetKey(targetKey)) {
		return nil
	}
	if lastAckedSeq <= 0 {
		return nil
	}
	targetKey = normalizeSyncTargetKey(targetKey)
	return s.withTx(func(tx *sql.Tx) error {
		affectedProjects := map[string]struct{}{}
		if targetKey == DefaultSyncTargetKey {
			rows, err := s.queryItHook(tx,
				`SELECT DISTINCT ifnull(project, '') FROM sync_mutations
				 WHERE target_key = ? AND seq <= ? AND acked_at IS NULL AND disposition = 'pending'`,
				targetKey, lastAckedSeq,
			)
			if err != nil {
				return err
			}
			for rows.Next() {
				var project string
				if err := rows.Scan(&project); err != nil {
					_ = rows.Close()
					return err
				}
				project, _ = NormalizeProject(project)
				project = strings.TrimSpace(project)
				if project != "" {
					affectedProjects[project] = struct{}{}
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return err
			}
			_ = rows.Close()
		}

		state, err := s.getSyncStateTx(tx, targetKey)
		if err != nil {
			return err
		}
		if _, err := s.execHook(tx,
			`UPDATE sync_mutations SET acked_at = datetime('now') WHERE target_key = ? AND seq <= ? AND acked_at IS NULL AND disposition = 'pending'`,
			targetKey, lastAckedSeq,
		); err != nil {
			return err
		}
		acked := state.LastAckedSeq
		if lastAckedSeq > acked {
			acked = lastAckedSeq
		}
		lifecycle := SyncLifecyclePending
		if acked >= state.LastEnqueuedSeq {
			lifecycle = SyncLifecycleHealthy
		}
		if isActivelyDegradedState(state, time.Now().UTC()) {
			lifecycle = SyncLifecycleDegraded
		}
		if lifecycle == SyncLifecycleDegraded {
			_, err = s.execHook(tx,
				`UPDATE sync_state
				 SET last_acked_seq = ?, lifecycle = ?, updated_at = datetime('now')
				 WHERE target_key = ?`,
				acked, lifecycle, targetKey,
			)
		} else {
			_, err = s.execHook(tx,
				`UPDATE sync_state
				 SET last_acked_seq = ?, lifecycle = ?, consecutive_failures = 0, backoff_until = NULL, reason_code = NULL, reason_message = NULL, last_error = NULL, updated_at = datetime('now')
				 WHERE target_key = ?`,
				acked, lifecycle, targetKey,
			)
		}
		if err != nil {
			return err
		}
		if targetKey != DefaultSyncTargetKey {
			return nil
		}
		for project := range affectedProjects {
			if err := s.refreshProjectSyncStateTx(tx, project); err != nil {
				return err
			}
		}
		return nil
	})
}

// AckSyncMutationSeqs acknowledges specific mutation sequence numbers without
// requiring them to be contiguous.
func (s *Store) AckSyncMutationSeqs(targetKey string, seqs []int64) error {
	if isSyncInboxTarget(normalizeSyncTargetKey(targetKey)) {
		return nil
	}
	if len(seqs) == 0 {
		return nil
	}
	targetKey = normalizeSyncTargetKey(targetKey)
	return s.withTx(func(tx *sql.Tx) error {
		affectedProjects := map[string]struct{}{}
		if targetKey == DefaultSyncTargetKey {
			for _, seq := range seqs {
				if seq <= 0 {
					continue
				}
				var project string
				err := tx.QueryRow(
					`SELECT ifnull(project, '') FROM sync_mutations WHERE target_key = ? AND seq = ?`,
					targetKey, seq,
				).Scan(&project)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil {
					return err
				}
				project, _ = NormalizeProject(project)
				project = strings.TrimSpace(project)
				if project != "" {
					affectedProjects[project] = struct{}{}
				}
			}
		}

		state, err := s.getSyncStateTx(tx, targetKey)
		if err != nil {
			return err
		}
		maxSeq := state.LastAckedSeq
		for _, seq := range seqs {
			if seq <= 0 {
				continue
			}
			if _, err := s.execHook(tx,
				`UPDATE sync_mutations SET acked_at = datetime('now') WHERE target_key = ? AND seq = ? AND acked_at IS NULL AND disposition = 'pending'`,
				targetKey, seq,
			); err != nil {
				return err
			}
			if seq > maxSeq {
				maxSeq = seq
			}
		}
		var remaining int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE target_key = ? AND acked_at IS NULL AND disposition = 'pending'`, targetKey).Scan(&remaining); err != nil {
			return err
		}
		lifecycle := SyncLifecyclePending
		if remaining == 0 {
			lifecycle = SyncLifecycleHealthy
		}
		if isActivelyDegradedState(state, time.Now().UTC()) {
			lifecycle = SyncLifecycleDegraded
		}
		if lifecycle == SyncLifecycleDegraded {
			_, err = s.execHook(tx,
				`UPDATE sync_state SET last_acked_seq = ?, lifecycle = ?, updated_at = datetime('now') WHERE target_key = ?`,
				maxSeq, lifecycle, targetKey,
			)
		} else {
			_, err = s.execHook(tx,
				`UPDATE sync_state SET last_acked_seq = ?, lifecycle = ?, consecutive_failures = 0, backoff_until = NULL, reason_code = NULL, reason_message = NULL, last_error = NULL, updated_at = datetime('now') WHERE target_key = ?`,
				maxSeq, lifecycle, targetKey,
			)
		}
		if err != nil {
			return err
		}
		if targetKey != DefaultSyncTargetKey {
			return nil
		}
		for project := range affectedProjects {
			if err := s.refreshProjectSyncStateTx(tx, project); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) HasPendingSyncMutationsForProject(project string) (bool, error) {
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return false, nil
	}

	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM sync_mutations WHERE target_key = ? AND project = ? AND acked_at IS NULL AND disposition = 'pending'`,
		DefaultSyncTargetKey,
		project,
	).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *Store) refreshProjectSyncStateTx(tx *sql.Tx, project string) error {
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return nil
	}
	projectTargetKey := syncTargetKeyForProject(project)
	if isSyncInboxTarget(projectTargetKey) {
		return nil
	}
	state, err := s.getSyncStateForRefreshTx(tx, projectTargetKey)
	if err != nil {
		return err
	}

	var maxAckedSeq int64
	if err := tx.QueryRow(
		`SELECT ifnull(MAX(seq), 0)
		 FROM sync_mutations
		 WHERE target_key = ? AND project = ? AND acked_at IS NOT NULL`,
		DefaultSyncTargetKey,
		project,
	).Scan(&maxAckedSeq); err != nil {
		return err
	}
	if maxAckedSeq < state.LastAckedSeq {
		maxAckedSeq = state.LastAckedSeq
	}

	var maxEnqueuedSeq int64
	if err := tx.QueryRow(
		`SELECT ifnull(MAX(seq), 0)
		 FROM sync_mutations
		 WHERE target_key = ? AND project = ?`,
		DefaultSyncTargetKey,
		project,
	).Scan(&maxEnqueuedSeq); err != nil {
		return err
	}
	if maxEnqueuedSeq < state.LastEnqueuedSeq {
		maxEnqueuedSeq = state.LastEnqueuedSeq
	}

	var pendingCount int
	if err := tx.QueryRow(
		`SELECT COUNT(*)
		 FROM sync_mutations
		 WHERE target_key = ? AND project = ? AND acked_at IS NULL AND disposition = 'pending'`,
		DefaultSyncTargetKey,
		project,
	).Scan(&pendingCount); err != nil {
		return err
	}

	lifecycle := SyncLifecycleHealthy
	if pendingCount > 0 {
		lifecycle = SyncLifecyclePending
	}
	if isActivelyDegradedState(state, time.Now().UTC()) {
		lifecycle = SyncLifecycleDegraded
	}

	if lifecycle == SyncLifecycleDegraded {
		_, err = s.execHook(tx,
			`UPDATE sync_state
			 SET last_enqueued_seq = ?, last_acked_seq = ?, lifecycle = ?, updated_at = datetime('now')
			 WHERE target_key = ?`,
			maxEnqueuedSeq, maxAckedSeq, lifecycle, projectTargetKey,
		)
	} else {
		_, err = s.execHook(tx,
			`UPDATE sync_state
			 SET last_enqueued_seq = ?, last_acked_seq = ?, lifecycle = ?, consecutive_failures = 0, backoff_until = NULL, reason_code = NULL, reason_message = NULL, last_error = NULL, updated_at = datetime('now')
			 WHERE target_key = ?`,
			maxEnqueuedSeq, maxAckedSeq, lifecycle, projectTargetKey,
		)
	}
	return err
}

// refreshSyncLifecycleTx derives a target lifecycle from its remaining transportable mutations.
func (s *Store) refreshSyncLifecycleTx(tx *sql.Tx, targetKey string) error {
	targetKey = normalizeSyncTargetKey(targetKey)
	var pendingCount int
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM sync_mutations WHERE target_key = ? AND acked_at IS NULL AND disposition = ?`,
		targetKey, SyncMutationDispositionPending,
	).Scan(&pendingCount); err != nil {
		return err
	}
	return s.applySyncLifecycleTx(tx, targetKey, pendingCount)
}

// refreshProjectSyncLifecycleTx derives the `cloud:<project>` lifecycle from the
// journal rows the local writer actually produces. enqueueSyncMutationTx always
// stores mutations under the default `cloud` target key and keeps the project in
// its own column, so counting rows keyed by `cloud:<project>` would always return
// zero and mark the project healthy while real pending work remains.
func (s *Store) refreshProjectSyncLifecycleTx(tx *sql.Tx, project string) error {
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return nil
	}
	var pendingCount int
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM sync_mutations WHERE target_key = ? AND project = ? AND acked_at IS NULL AND disposition = ?`,
		DefaultSyncTargetKey, project, SyncMutationDispositionPending,
	).Scan(&pendingCount); err != nil {
		return err
	}
	return s.applySyncLifecycleTx(tx, syncTargetKeyForProject(project), pendingCount)
}

func (s *Store) applySyncLifecycleTx(tx *sql.Tx, targetKey string, pendingCount int) error {
	if isSyncInboxTarget(targetKey) {
		return nil
	}
	state, err := s.getSyncStateForRefreshTx(tx, targetKey)
	if err != nil {
		return err
	}
	lifecycle := SyncLifecycleHealthy
	if pendingCount > 0 {
		lifecycle = SyncLifecyclePending
	}
	if isActivelyDegradedState(state, time.Now().UTC()) {
		lifecycle = SyncLifecycleDegraded
	}
	if lifecycle == state.Lifecycle {
		return nil
	}
	_, err = s.execHook(tx, `UPDATE sync_state SET lifecycle = ?, updated_at = datetime('now') WHERE target_key = ?`, lifecycle, targetKey)
	return err
}

func isActivelyDegradedState(state *SyncState, now time.Time) bool {
	if state == nil || state.Lifecycle != SyncLifecycleDegraded {
		return false
	}
	reasonCode := strings.TrimSpace(derefString(state.ReasonCode))
	switch reasonCode {
	case "blocked_unenrolled", "paused", "auth_required", "policy_forbidden", "cloud_config_error":
		return true
	}
	if state.BackoffUntil != nil {
		if backoffUntil, err := time.Parse(time.RFC3339, strings.TrimSpace(*state.BackoffUntil)); err == nil && backoffUntil.After(now) {
			return true
		}
	}
	return false
}

func (s *Store) AcquireSyncLease(targetKey, owner string, ttl time.Duration, now time.Time) (bool, error) {
	targetKey = normalizeSyncTargetKey(targetKey)
	if ttl <= 0 {
		ttl = time.Minute
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var acquired bool
	err := s.withTx(func(tx *sql.Tx) error {
		state, err := s.getSyncStateTx(tx, targetKey)
		if err != nil {
			return err
		}
		if state.LeaseUntil != nil {
			leaseUntil, err := time.Parse(time.RFC3339, *state.LeaseUntil)
			if err == nil && leaseUntil.After(now) && derefString(state.LeaseOwner) != "" && derefString(state.LeaseOwner) != owner {
				acquired = false
				return nil
			}
		}
		leaseUntil := now.Add(ttl).UTC().Format(time.RFC3339)
		_, err = s.execHook(tx,
			`UPDATE sync_state
			 SET lease_owner = ?, lease_until = ?, updated_at = datetime('now')
			 WHERE target_key = ?`,
			owner, leaseUntil, targetKey,
		)
		if err == nil {
			acquired = true
		}
		return err
	})
	return acquired, err
}

func (s *Store) ReleaseSyncLease(targetKey, owner string) error {
	targetKey = normalizeSyncTargetKey(targetKey)
	_, err := s.execHook(s.db,
		`UPDATE sync_state
		 SET lease_owner = NULL, lease_until = NULL, updated_at = datetime('now')
		 WHERE target_key = ? AND (lease_owner = ? OR lease_owner IS NULL OR lease_owner = '')`,
		targetKey, owner,
	)
	return err
}

// isSyncInboxTarget reports whether targetKey identifies the reserved cloud
// inbox sync target, whose lifecycle setters and refresh helpers must never
// transition it away from SyncLifecycleInbox.
func isSyncInboxTarget(targetKey string) bool {
	return normalizeSyncTargetKey(targetKey) == SyncInboxTargetKey
}

func (s *Store) MarkSyncBlocked(targetKey, reasonCode, message string) error {
	return s.markSyncBlocked(targetKey, reasonCode, message, false)
}

// MarkSyncBlockedAfterSuccess atomically records a successful inbound poll while
// retaining the final degraded state that blocks outbound replication.
func (s *Store) MarkSyncBlockedAfterSuccess(targetKey, reasonCode, message string) error {
	return s.markSyncBlocked(targetKey, reasonCode, message, true)
}

func (s *Store) markSyncBlocked(targetKey, reasonCode, message string, recordSuccess bool) error {
	targetKey = normalizeSyncTargetKey(targetKey)
	if isSyncInboxTarget(targetKey) {
		return nil
	}
	return s.withTx(func(tx *sql.Tx) error {
		if _, err := s.getSyncStateTx(tx, targetKey); err != nil {
			return err
		}
		_, err := s.execHook(tx,
			`UPDATE sync_state
			 SET lifecycle = ?, consecutive_failures = 0, backoff_until = NULL, reason_code = ?, reason_message = ?, last_error = ?,
			     last_success_at = CASE WHEN ? THEN datetime('now') ELSE last_success_at END, updated_at = datetime('now')
			 WHERE target_key = ?`,
			SyncLifecycleDegraded, reasonCode, message, message, recordSuccess, targetKey,
		)
		return err
	})
}

func (s *Store) MarkSyncPaused(targetKey, message string) error {
	return s.MarkSyncBlocked(targetKey, "paused", message)
}

func (s *Store) MarkSyncAuthRequired(targetKey, message string) error {
	return s.MarkSyncBlocked(targetKey, "auth_required", message)
}

func (s *Store) MarkSyncFailure(targetKey, message string, backoffUntil time.Time) error {
	return s.MarkSyncFailureWithReason(targetKey, "transport_failed", message, backoffUntil)
}

// MarkSyncFailureWithReason records a degraded failure while preserving its reason code.
func (s *Store) MarkSyncFailureWithReason(targetKey, reasonCode, message string, backoffUntil time.Time) error {
	targetKey = normalizeSyncTargetKey(targetKey)
	if isSyncInboxTarget(targetKey) {
		return nil
	}
	reasonCode = strings.TrimSpace(reasonCode)
	if reasonCode == "" {
		reasonCode = "transport_failed"
	}
	backoff := backoffUntil.UTC().Format(time.RFC3339)
	return s.withTx(func(tx *sql.Tx) error {
		state, err := s.getSyncStateTx(tx, targetKey)
		if err != nil {
			return err
		}
		_, err = s.execHook(tx,
			`UPDATE sync_state
			 SET lifecycle = ?, consecutive_failures = ?, backoff_until = ?, reason_code = ?, reason_message = ?, last_error = ?, updated_at = datetime('now')
			 WHERE target_key = ?`,
			SyncLifecycleDegraded, state.ConsecutiveFailures+1, backoff, reasonCode, message, message, targetKey,
		)
		return err
	})
}

func (s *Store) MarkSyncHealthy(targetKey string) error {
	targetKey = normalizeSyncTargetKey(targetKey)
	if isSyncInboxTarget(targetKey) {
		return nil
	}
	return s.withTx(func(tx *sql.Tx) error {
		if _, err := s.getSyncStateTx(tx, targetKey); err != nil {
			return err
		}
		_, err := s.execHook(tx,
			`UPDATE sync_state
			 SET lifecycle = ?, consecutive_failures = 0, backoff_until = NULL, reason_code = NULL, reason_message = NULL, last_error = NULL, last_success_at = datetime('now'), updated_at = datetime('now')
			 WHERE target_key = ?`,
			SyncLifecycleHealthy, targetKey,
		)
		return err
	})
}

func (s *Store) MarkSyncPending(targetKey string) error {
	targetKey = normalizeSyncTargetKey(targetKey)
	if isSyncInboxTarget(targetKey) {
		return nil
	}
	return s.withTx(func(tx *sql.Tx) error {
		if _, err := s.getSyncStateTx(tx, targetKey); err != nil {
			return err
		}
		_, err := s.execHook(tx,
			`UPDATE sync_state
			 SET lifecycle = ?, consecutive_failures = 0, backoff_until = NULL, reason_code = NULL, reason_message = NULL, last_error = NULL, updated_at = datetime('now')
			 WHERE target_key = ?`,
			SyncLifecyclePending, targetKey,
		)
		return err
	})
}

// ApplyPulledMutation applies one remote mutation and advances the pull cursor.
//
// Session and observation identity semantics are skip-plus-evidence, not
// fail-closed. A blank or inconsistent session identity, or an inconsistent
// observation identity, in a pulled mutation is quarantined through
// deadLetterPulledIdentityTx and the cursor still advances past it. Failing
// closed here would be a permanent retry loop: immutable remote data cannot
// become valid through local retries, so halting would pin the cursor forever
// and block every later mutation behind it. Quarantining keeps the dropped data
// visible in `engram conflicts deferred`.
//
// Every other apply failure keeps its existing fail-closed behavior.
func (s *Store) ApplyPulledMutation(targetKey string, mutation SyncMutation) error {
	return s.applyPulledMutation(targetKey, mutation, false)
}

// ApplyPulledMutationPreservingSyncState advances the pull cursor without
// changing the current lifecycle, reason, or failure state. It is used when
// inbound replication succeeds while outbound sync remains policy-blocked.
func (s *Store) ApplyPulledMutationPreservingSyncState(targetKey string, mutation SyncMutation) error {
	return s.applyPulledMutation(targetKey, mutation, true)
}

func (s *Store) applyPulledMutation(targetKey string, mutation SyncMutation, preserveSyncState bool) error {
	targetKey = normalizeSyncTargetKey(targetKey)
	return s.withTx(func(tx *sql.Tx) error {
		state, err := s.getSyncStateTx(tx, targetKey)
		if err != nil {
			return err
		}
		if mutation.Seq <= state.LastPulledSeq {
			return nil
		}

		applyErr := s.applyCloudPulledMutationTx(tx, targetKey, mutation)
		if applyErr != nil {
			if handled, err := s.recordRelationApplyFailureTx(tx, targetKey, mutation, applyErr); err != nil {
				return err
			} else if !handled {
				if handled, err := s.recordPulledParentSessionFailureTx(tx, targetKey, mutation, applyErr); err != nil {
					return err
				} else if !handled {
					if reasonCode, quarantined := pulledIdentityInvalidReasonCode(applyErr); quarantined {
						if err := s.deadLetterPulledIdentityTx(tx, targetKey, mutation, reasonCode); err != nil {
							return err
						}
					} else {
						return applyErr
					}
				}
			}
		}

		if preserveSyncState {
			_, err = s.execHook(tx,
				`UPDATE sync_state SET last_pulled_seq = ?, updated_at = datetime('now') WHERE target_key = ?`,
				mutation.Seq, targetKey,
			)
			return err
		}

		_, err = s.execHook(tx,
			`UPDATE sync_state
			 SET last_pulled_seq = ?, lifecycle = ?, consecutive_failures = 0, backoff_until = NULL, reason_code = NULL, reason_message = NULL, last_error = NULL, updated_at = datetime('now')
			 WHERE target_key = ?`,
			mutation.Seq, SyncLifecycleHealthy, targetKey,
		)
		return err
	})
}

// relationApplyFailureSyncID derives the sync_apply_deferred key for a failed
// relation mutation. The two apply statuses record different things and so carry
// different identities.
//
// A 'deferred' row is retry state for one relation. applyRelationUpsertTx
// validates the wire contract before it ever reports a missing endpoint, so such
// a mutation is proven to carry a non-blank entity_key equal to its payload's
// sync_id. That relation sync_id is the identity the whole retry contract is
// written in: ReplayDeferredForScope replays the row as the relation's mutation
// and the success path deletes it once the relation applies. Keying on it also
// collapses a redelivered retryable mutation onto the single pending row instead
// of queueing the same relation twice.
//
// A 'dead' row is evidence that one mutation was discarded, and nothing about it
// is proven. Its entity_key may be blank, or may disagree with its payload — both
// are among the reasons it is dead in the first place — so distinct discarded
// mutations can share it. Using it as the key made the second such mutation
// overwrite the first through ON CONFLICT(sync_id) DO UPDATE, destroying the only
// record that the first mutation's data was dropped. The identity is therefore
// derived from the mutation's own distinguishing material, as
// pulledIdentityDeadLetterSyncID does for discarded session mutations:
// distinct mutations stay apart by construction, while a genuine redelivery of
// the same mutation still lands on the same row. Each field is length-prefixed so
// no field's content can imitate a separator and forge a collision.
func relationApplyFailureSyncID(status, targetKey string, mutation SyncMutation) string {
	if status == "deferred" && strings.TrimSpace(mutation.EntityKey) != "" {
		return mutation.EntityKey
	}
	digest := sha256.New()
	for _, field := range []string{targetKey, mutation.Entity, mutation.EntityKey, mutation.Op, mutation.Payload} {
		digest.Write([]byte(strconv.Itoa(len(field))))
		digest.Write([]byte(":"))
		digest.Write([]byte(field))
	}
	return "relation-dead-" + hex.EncodeToString(digest.Sum(nil))
}

// recordRelationApplyFailureTx records relation failures that are safe to
// acknowledge while preserving the existing fail-fast behavior for other
// entities and errors.
// recordPulledParentSessionFailureTx defers only the private signal produced by
// the pulled upsert precondition. Arbitrary SQLite errors remain fail-closed.
func (s *Store) recordPulledParentSessionFailureTx(tx *sql.Tx, targetKey string, mutation SyncMutation, applyErr error) (bool, error) {
	if !errors.Is(applyErr, errPulledParentSessionMissing) {
		return false, nil
	}
	if err := s.deferPulledParentSessionTx(tx, targetKey, mutation); err != nil {
		return false, err
	}
	return true, nil
}

func requirePulledParentSessionTx(tx *sql.Tx, sessionID string) error {
	var parentExists int
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions WHERE id = ?)`, sessionID).Scan(&parentExists); err != nil {
		return err
	}
	if parentExists == 0 {
		return fmt.Errorf("%w: session %q", errPulledParentSessionMissing, sessionID)
	}
	return nil
}

func (s *Store) deferPulledParentSessionTx(tx *sql.Tx, targetKey string, mutation SyncMutation) error {
	syncID := pulledIdentityDeadLetterSyncID(targetKey, mutation)
	project := pulledIdentityEvidenceProject(mutation)
	scopeClass := "target_scoped"
	if project != "" {
		scopeClass = "scoped"
	}
	if _, err := s.execHook(tx, `
		INSERT INTO sync_apply_deferred
			(sync_id, entity, payload, target_key, remote_seq, entity_key, op, reason_code, project, scope_class, apply_status, retry_count, first_seen_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'deferred', 0, datetime('now'))
		ON CONFLICT(sync_id) DO UPDATE SET
			entity = excluded.entity, payload = excluded.payload, target_key = excluded.target_key,
			remote_seq = excluded.remote_seq, entity_key = excluded.entity_key, op = excluded.op,
			reason_code = excluded.reason_code, project = excluded.project, scope_class = excluded.scope_class,
			last_attempted_at = datetime('now')
		WHERE sync_apply_deferred.apply_status <> 'dead'`,
		syncID, mutation.Entity, mutation.Payload, targetKey, mutation.Seq, mutation.EntityKey, mutation.Op,
		SyncParentSessionMissingReasonCode, project, scopeClass,
	); err != nil {
		return fmt.Errorf("defer pulled parent session: %w", err)
	}
	return nil
}

func (s *Store) recordRelationApplyFailureTx(tx *sql.Tx, targetKey string, mutation SyncMutation, applyErr error) (bool, error) {
	if mutation.Entity != SyncEntityRelation {
		return false, nil
	}

	status := ""
	switch {
	case errors.Is(applyErr, ErrRelationFKMissing), errors.Is(applyErr, ErrRelationProjectMismatch):
		status = "deferred"
	case errors.Is(applyErr, ErrApplyDead):
		status = "dead"
	default:
		return false, nil
	}

	syncID, err := s.writeRelationApplyFailureTx(tx, targetKey, mutation, status, false)
	if err != nil {
		return false, err
	}

	log.Printf("[store] relation apply seq=%d entity_key=%s sync_id=%s err=%v - marking %s", mutation.Seq, mutation.EntityKey, syncID, applyErr, status)
	return true, nil
}

// writeRelationApplyFailureTx persists the one sync_apply_deferred row shared
// by both relation-failure callers — recordRelationApplyFailureTx (post-apply
// FK-miss and dead-letter evidence) and EnqueueDeferredRelation (pre-apply
// skip evidence from the cloud import, issue #1135). Keeping a single writer
// is what makes "same deterministic identity and scope semantics" structural:
// a skipped edge and a later delivery of the same edge collapse onto a single
// row, whichever wrote first. Returns the derived row identity.
//
// allowDeadRearm gates the only resurrection path in this writer; ordinary
// apply redelivery always passes false and keeps the historical rule that a
// dead row stays dead. Only EnqueueDeferredRelation passes true, and even then
// a dead row is re-armed only when the computed identity is the relation's own
// sync_id — the identity deferred retry state is keyed on — and the payload's
// decoded sync_id agrees with that identity, so a dead row there can only be
// retry state that expired at ReplayDeferredForScope's retry cap.
// Re-arming resets retry_count to 0 (a fresh bounded replay window), preserves
// first_seen_at, keeps last_error as diagnostic history until the next replay
// overwrites it, and bumps last_attempted_at as any write does. Rows under
// hashed identities are dead evidence of non-retryable failures; no caller may
// resurrect them.
func (s *Store) writeRelationApplyFailureTx(tx *sql.Tx, targetKey string, mutation SyncMutation, status string, allowDeadRearm bool) (string, error) {
	// Read the payload the same way applyRelationUpsertTx reads it, so the
	// identity stored on the row is the identity the applier would recognise.
	var payload syncRelationPayload
	payloadDecoded := decodeSyncPayload([]byte(mutation.Payload), &payload) == nil

	outerProject, _ := NormalizeProject(strings.TrimSpace(mutation.Project))
	project := outerProject
	if project == "" && payloadDecoded {
		project, _ = NormalizeProject(strings.TrimSpace(payload.Project))
	}
	reasonCode := ""
	if outerProject != "" {
		reasonCode = relationDeferredOuterProjectAuthoritativeReasonCode
	}
	scopeClass := "target_scoped"
	if project != "" {
		scopeClass = "scoped"
	}

	// The relation this payload claims to be. It is not derivable from the row
	// key, because a dead row is keyed on the discarded mutation's own material,
	// and it is not derivable from entity_key, because a dead mutation's key may
	// be blank or may name some other relation entirely. Persisting it is what
	// lets the success-path cleanup find a relation's rows without parsing JSON
	// inside the apply write transaction.
	payloadSyncID := ""
	if payloadDecoded {
		payloadSyncID = strings.TrimSpace(payload.SyncID)
	}

	syncID := relationApplyFailureSyncID(status, targetKey, mutation)

	// Re-arm applies only when the computed identity is the relation's own
	// sync_id (a non-blank entity key under the deferred status) and the payload
	// agrees: its decoded sync_id must equal that identity, so a mutation naming
	// one relation in its key while encoding another in its payload can never
	// resurrect the dead retry row keyed by that name. Hash-keyed
	// identities — blank entity keys and every status='dead' write — land on
	// dead-evidence rows that stay dead no matter which caller writes.
	rearmDead := allowDeadRearm && syncID != "" && syncID == strings.TrimSpace(mutation.EntityKey) && payloadSyncID == syncID
	rearmFlag := 0
	if rearmDead {
		rearmFlag = 1
	}

	// Rows written before the identity above existed are keyed on the mutation's
	// entity_key and store no entity_key of their own. Retire the one this exact
	// mutation wrote, so redelivering it rekeys its evidence instead of leaving a
	// duplicate behind. The payload equality is what proves the legacy row belongs
	// to this mutation rather than to another one that collapsed onto the same key,
	// and the status guard keeps pending retry state out of reach.
	if syncID != mutation.EntityKey {
		if _, err := s.execHook(tx, `
			DELETE FROM sync_apply_deferred
			WHERE entity = ?
			  AND sync_id = ?
			  AND entity_key = ''
			  AND payload = ?
			  AND apply_status = 'dead'
		`, mutation.Entity, mutation.EntityKey, mutation.Payload); err != nil {
			return "", fmt.Errorf("retire legacy relation apply failure: %w", err)
		}
	}

	if _, err := s.execHook(tx, `
		INSERT INTO sync_apply_deferred
			(sync_id, entity, payload, target_key, entity_key, op, reason_code, payload_sync_id, project, scope_class, apply_status, retry_count, first_seen_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, datetime('now'))
		ON CONFLICT(sync_id) DO UPDATE SET
			payload           = excluded.payload,
			target_key        = excluded.target_key,
			entity_key        = excluded.entity_key,
			op                = excluded.op,
			reason_code       = CASE
				WHEN sync_apply_deferred.reason_code = ? THEN sync_apply_deferred.reason_code
				ELSE excluded.reason_code
			END,
			payload_sync_id   = excluded.payload_sync_id,
			project           = CASE
				WHEN sync_apply_deferred.reason_code = ? AND excluded.reason_code <> ? THEN sync_apply_deferred.project
				ELSE excluded.project
			END,
			scope_class       = excluded.scope_class,
			apply_status      = CASE
				WHEN excluded.apply_status = 'dead' THEN 'dead'
				WHEN ? AND sync_apply_deferred.apply_status = 'dead' THEN 'deferred'
				ELSE sync_apply_deferred.apply_status
			END,
			retry_count       = CASE
				WHEN ? AND sync_apply_deferred.apply_status = 'dead' THEN 0
				ELSE sync_apply_deferred.retry_count
			END,
			last_attempted_at = datetime('now')
		WHERE sync_apply_deferred.apply_status <> 'dead'
		   OR excluded.apply_status = 'dead'
		   OR ?
	`, syncID, mutation.Entity, mutation.Payload, targetKey, mutation.EntityKey, mutation.Op, reasonCode, payloadSyncID, project, scopeClass, status, relationDeferredOuterProjectAuthoritativeReasonCode, relationDeferredOuterProjectAuthoritativeReasonCode, relationDeferredOuterProjectAuthoritativeReasonCode, rearmFlag, rearmFlag, rearmFlag); err != nil {
		return "", fmt.Errorf("write relation apply failure: %w", err)
	}

	return syncID, nil
}

// EnqueueDeferredRelation durably records a relation upsert as deferred retry
// state before its chunk applies (issue #1135): when the cloud import skips an
// edge as permanently unsatisfiable, this row is what keeps the skip
// recoverable — ReplayDeferredForScope re-applies the edge once its endpoint
// reappears, and the apply's success path deletes the row. It writes exactly
// the row recordRelationApplyFailureTx writes for a deferred FK miss, so a
// later delivery of the same edge collapses onto this row instead of queueing
// it twice. Re-enqueueing a live deferred row never resets its retry state;
// re-enqueueing a row that died at the replay retry cap re-arms it to
// 'deferred' with retry_count reset to 0, giving the edge a fresh bounded
// replay window. Hash-keyed dead evidence is never re-armed.
func (s *Store) EnqueueDeferredRelation(targetKey string, mutation SyncMutation) error {
	if mutation.Entity != SyncEntityRelation {
		return fmt.Errorf("EnqueueDeferredRelation: unsupported entity %q", mutation.Entity)
	}
	targetKey = normalizeSyncTargetKey(targetKey)
	return s.withTx(func(tx *sql.Tx) error {
		syncID, err := s.writeRelationApplyFailureTx(tx, targetKey, mutation, "deferred", true)
		if err != nil {
			return err
		}
		log.Printf("[store] EnqueueDeferredRelation entity_key=%s sync_id=%s - queued before apply (issue #1135)", mutation.EntityKey, syncID)
		return nil
	})
}

// ApplyPulledChunk atomically applies all mutations contained in a pulled chunk
// under the local import domain and records the chunk as synced in the same
// transaction. This guarantees retry safety: a failed chunk import leaves no
// partial semantic mutations.
//
// It shares ApplyPulledMutation's skip-plus-evidence rule for invalid session
// and observation identities, plus deferred handling for observation and prompt
// upserts whose parent session is absent, so either condition cannot block the
// chunk forever.
// A payload that does not even decode stays fail-closed and rolls back the
// whole chunk, because an undecodable payload is a transport-level fault rather
// than known-corrupt historical data.
func (s *Store) ApplyPulledChunk(targetKey, chunkID string, mutations []SyncMutation) error {
	return s.ApplyPulledChunkForDomain(targetKey, chunkID, mutations, false)
}

// ApplyPulledChunkForDomain is ApplyPulledChunk with an explicit import domain.
// The domain must be carried explicitly by the caller; it is never inferred
// from the target key, because a cloud chunk's tracking key and its admission
// rule answer different questions. cloud=true runs the strict cloud-inbound
// directory admission (validatePulledSessionDirectory), so a shared session upsert
// with a blank or missing directory fails the whole chunk atomically — no
// session persisted, chunk not recorded. Only per-mutation Cloud pull admits a
// blank or omitted directory (validatePulledSessionDirectoryCloudMutation).
// cloud=false keeps the local partial-session domain:
// blank directories are accepted and the skip-plus-evidence quarantine ladder
// behaves exactly as before.
func (s *Store) ApplyPulledChunkForDomain(targetKey, chunkID string, mutations []SyncMutation, cloud bool) error {
	return s.applyPulledChunkForDomain(targetKey, chunkID, mutations, cloud, nil)
}

func (s *Store) applyPulledChunkForDomain(targetKey, chunkID string, mutations []SyncMutation, cloud bool, evidence *ChunkDeleteEvidence) error {
	targetKey = normalizeSyncTargetKey(targetKey)
	chunkTargetKey := normalizeChunkTargetKey(targetKey)
	chunkID = strings.TrimSpace(chunkID)
	if chunkID == "" {
		return fmt.Errorf("chunk id is required")
	}

	return s.withTx(func(tx *sql.Tx) error {
		if _, err := s.getSyncStateTx(tx, targetKey); err != nil {
			return err
		}

		var alreadyImported int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM sync_chunks WHERE target_key = ? AND chunk_id = ?`, chunkTargetKey, chunkID).Scan(&alreadyImported); err != nil {
			return err
		}
		if alreadyImported > 0 {
			if evidence != nil {
				return s.recordChunkDeleteEvidenceTx(tx, chunkTargetKey, chunkID, *evidence)
			}
			return nil
		}

		state, err := s.getSyncStateTx(tx, targetKey)
		if err != nil {
			return err
		}

		seq := state.LastPulledSeq
		for i, mutation := range mutations {
			seq++
			mutation.Seq = seq
			mutation.TargetKey = targetKey
			mutation.Source = SyncSourceRemote
			if applyErr := s.applyPulledMutationWithSessionContextTx(tx, mutation, cloud, targetKey, pulledChunkDirectoryAdmission(cloud), mutations[i+1:]); applyErr != nil {
				if handled, err := s.recordRelationApplyFailureTx(tx, targetKey, mutation, applyErr); err != nil {
					return fmt.Errorf("apply chunk mutation %d: %w", i, err)
				} else if !handled {
					if handled, err := s.recordPulledParentSessionFailureTx(tx, targetKey, mutation, applyErr); err != nil {
						return fmt.Errorf("apply chunk mutation %d: %w", i, err)
					} else if !handled {
						if reasonCode, quarantined := pulledIdentityInvalidReasonCode(applyErr); quarantined {
							if err := s.deadLetterPulledIdentityTx(tx, targetKey, mutation, reasonCode); err != nil {
								return fmt.Errorf("apply chunk mutation %d: %w", i, err)
							}
						} else {
							return fmt.Errorf("apply chunk mutation %d: %w", i, applyErr)
						}
					}
				}
			}
		}

		if _, err := s.execHook(tx,
			`INSERT OR IGNORE INTO sync_chunks (target_key, chunk_id) VALUES (?, ?)`,
			chunkTargetKey, chunkID,
		); err != nil {
			return err
		}
		if evidence != nil {
			if err := s.recordChunkDeleteEvidenceTx(tx, chunkTargetKey, chunkID, *evidence); err != nil {
				return err
			}
		}

		_, err = s.execHook(tx,
			`UPDATE sync_state
			 SET last_pulled_seq = ?, lifecycle = ?, consecutive_failures = 0, backoff_until = NULL, reason_code = NULL, reason_message = NULL, last_error = NULL, updated_at = datetime('now')
			 WHERE target_key = ?`,
			seq, SyncLifecycleHealthy, targetKey,
		)
		return err
	})
}

func (s *Store) GetObservationBySyncID(syncID string) (*Observation, error) {
	row := s.db.QueryRow(
		`SELECT `+observationSelectColumns+`
			 FROM observations WHERE sync_id = ? AND deleted_at IS NULL ORDER BY id DESC LIMIT 1`,
		syncID,
	)
	var o Observation
	if err := scanObservationRow(row, &o); err != nil {
		return nil, err
	}
	return &o, nil
}

// HasObservationBySyncIDAnyState reports whether an observation with the given
// sync_id exists locally in any deletion state, tombstones included. It mirrors
// the tombstone-inclusive relation FK precondition (getObservationBySyncIDTx
// with includeDeleted) for callers outside Store transactions and answers
// through the idx_obs_sync_id index without materializing an export.
func (s *Store) HasObservationBySyncIDAnyState(syncID string) (bool, error) {
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM observations WHERE sync_id = ? LIMIT 1`, syncID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check observation sync_id %s: %w", syncID, err)
	}
	return true, nil
}

// ─── Project Enrollment for Cloud Sync ───────────────────────────────────────

var newRemirrorSource = func() string {
	return fmt.Sprintf("remirror:%d", time.Now().UTC().UnixNano())
}

// RemirrorProject enqueues a fresh current-state replay for an enrolled project.
// It leaves historical delivery rows untouched so recovery remains auditable.
func (s *Store) RemirrorProject(project string) error {
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return fmt.Errorf("cloud remirror requires project")
	}
	enrolled, err := s.IsProjectEnrolled(project)
	if err != nil {
		return fmt.Errorf("cloud remirror enrollment check: %w", err)
	}
	if !enrolled {
		return fmt.Errorf("cloud remirror requires enrolled project %q", project)
	}
	return s.withTx(func(tx *sql.Tx) error {
		source, err := s.nextRemirrorSourceTx(tx)
		if err != nil {
			return err
		}
		return s.backfillProjectSyncMutationsTx(tx, project, source)
	})
}

func (s *Store) nextRemirrorSourceTx(tx *sql.Tx) (string, error) {
	base := strings.TrimSpace(newRemirrorSource())
	if base == "" {
		return "", fmt.Errorf("cloud remirror source is required")
	}
	for suffix := 0; ; suffix++ {
		source := base
		if suffix > 0 {
			source = fmt.Sprintf("%s:%d", base, suffix)
		}
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sync_mutations WHERE source = ?)`, source).Scan(&exists); err != nil {
			return "", err
		}
		if !exists {
			return source, nil
		}
	}
}

// EnrollProject registers a project for cloud sync. Idempotent — re-enrolling
// an already-enrolled project is a no-op.
func (s *Store) EnrollProject(project string) error {
	project, _ = NormalizeProject(project)
	if project == "" {
		return fmt.Errorf("project name must not be empty")
	}
	if project == ReservedInboxProjectName {
		return fmt.Errorf("project name %q is reserved for the cloud inbox and cannot be enrolled", project)
	}
	return s.withTx(func(tx *sql.Tx) error {
		res, err := s.execHook(tx,
			`INSERT OR IGNORE INTO sync_enrolled_projects (project) VALUES (?)`,
			project,
		)
		if err != nil {
			return err
		}
		rowsAffected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if rowsAffected == 0 {
			return nil
		}
		return s.backfillProjectSyncMutationsTx(tx, project)
	})
}

// UnenrollProject removes a project from cloud sync enrollment. Idempotent —
// unenrolling a non-enrolled project is a no-op.
func (s *Store) UnenrollProject(project string) error {
	project, _ = NormalizeProject(project)
	if project == "" {
		return fmt.Errorf("project name must not be empty")
	}
	_, err := s.execHook(s.db,
		`DELETE FROM sync_enrolled_projects WHERE project = ?`,
		project,
	)
	return err
}

// ListEnrolledProjects returns all projects currently enrolled for cloud sync,
// ordered alphabetically by project name.
func (s *Store) ListEnrolledProjects() ([]EnrolledProject, error) {
	rows, err := s.queryItHook(s.db,
		`SELECT project, enrolled_at FROM sync_enrolled_projects ORDER BY project ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var projects []EnrolledProject
	for rows.Next() {
		var ep EnrolledProject
		if err := rows.Scan(&ep.Project, &ep.EnrolledAt); err != nil {
			return nil, err
		}
		projects = append(projects, ep)
	}
	return projects, rows.Err()
}

// IsProjectEnrolled returns true if the given project is enrolled for cloud sync.
func isProjectEnrolledTx(tx *sql.Tx, project string) (bool, error) {
	var enrolled bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sync_enrolled_projects WHERE project = ?)`, project).Scan(&enrolled); err != nil {
		return false, err
	}
	return enrolled, nil
}

func (s *Store) IsProjectEnrolled(project string) (bool, error) {
	project, _ = NormalizeProject(project)
	if project == "" {
		return false, nil
	}
	var exists int
	err := s.db.QueryRow(
		`SELECT 1 FROM sync_enrolled_projects WHERE project = ? LIMIT 1`,
		project,
	).Scan(&exists)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ─── Project Migration ───────────────────────────────────────────────────────

type MigrateResult struct {
	Migrated            bool  `json:"migrated"`
	ObservationsUpdated int64 `json:"observations_updated"`
	SessionsUpdated     int64 `json:"sessions_updated"`
	PromptsUpdated      int64 `json:"prompts_updated"`
}

// ProjectRescueParams identifies historical rows whose missing project ownership
// or blank same-project ownership mode was explicitly confirmed by an operator.
type ProjectRescueParams struct {
	TargetProject  string
	ObservationIDs []int64
	SessionIDs     []string
	PromptIDs      []int64
}

// Reasons a record or session was left behind by a rescue.
const (
	// RescueBlockedOwnedByOtherProject means the row itself already belongs to a
	// project other than the target.
	RescueBlockedOwnedByOtherProject = "owned_by_other_project"
	// RescueBlockedSessionOwnedByOtherProject means the row is unowned but its
	// parent session belongs to another project, so moving it would split it.
	RescueBlockedSessionOwnedByOtherProject = "session_owned_by_other_project"
	// RescueBlockedDependentRecordOwnedByOtherProject means an unowned session
	// was left in place because it parents a record owned by another project.
	RescueBlockedDependentRecordOwnedByOtherProject = "dependent_record_owned_by_other_project"
	// RescueBlockedMissing means the requested row does not exist.
	RescueBlockedMissing = "missing"
)

// ProjectRescueBlocked names one row the rescue deliberately did not move, and
// why. It is what lets an operator tell "everything moved" apart from "some
// things were left behind" without guessing from counters.
type ProjectRescueBlocked struct {
	// Kind is "session", "observation", or "prompt".
	Kind string `json:"kind"`
	// ID is the session id or the decimal record id.
	ID string `json:"id"`
	// Reason is one of the RescueBlocked* constants.
	Reason string `json:"reason"`
	// OwnedBy is the conflicting project, when one is known.
	OwnedBy string `json:"owned_by,omitempty"`
}

// ProjectRescueResult reports local ownership recovery. Journaled means a
// canonical pending local mutation exists after the call, whether newly
// inserted or already pending; it does not imply a cloud acknowledgement.
type ProjectRescueResult struct {
	RescuedObservations int64 `json:"rescued_observations"`
	RescuedSessions     int64 `json:"rescued_sessions"`
	RescuedPrompts      int64 `json:"rescued_prompts"`
	ConflictingRecords  int64 `json:"conflicting_records"`
	SkippedRecords      int64 `json:"skipped_records"`
	Journaled           bool  `json:"journaled"`
	// Complete is true only when every requested row now belongs to the target
	// project and nothing was left behind.
	Complete bool `json:"complete"`
	// Blocked lists exactly what was left behind, and why.
	Blocked []ProjectRescueBlocked `json:"blocked"`
}

func (r ProjectRescueResult) Rescued() int64 {
	return r.RescuedObservations + r.RescuedSessions + r.RescuedPrompts
}

func (r *ProjectRescueResult) block(kind, id, reason, ownedBy string) {
	r.Blocked = append(r.Blocked, ProjectRescueBlocked{Kind: kind, ID: id, Reason: reason, OwnedBy: ownedBy})
}

// RescueNullProjectOwnership assigns an explicit project only to selected legacy
// records with NULL ownership and enqueues their missing canonical mutations.
func (s *Store) RescueNullProjectOwnership(p ProjectRescueParams) (*ProjectRescueResult, error) {
	target, _ := NormalizeProject(p.TargetProject)
	if strings.TrimSpace(target) == "" {
		return nil, ErrProjectRequired
	}
	if len(p.ObservationIDs) == 0 && len(p.SessionIDs) == 0 && len(p.PromptIDs) == 0 {
		return nil, fmt.Errorf("%w: at least one record id is required", ErrProjectRescueInvalidRequest)
	}
	for _, id := range append(append([]int64{}, p.ObservationIDs...), p.PromptIDs...) {
		if id <= 0 {
			return nil, fmt.Errorf("%w: record ids must be positive", ErrProjectRescueInvalidRequest)
		}
	}
	for _, id := range p.SessionIDs {
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("%w: session ids must not be blank", ErrProjectRescueInvalidRequest)
		}
	}

	result := &ProjectRescueResult{}
	err := s.withTx(func(tx *sql.Tx) error {
		// The whole plan — which sessions and which records will move — is
		// resolved before anything is written. Mutating the session pass first
		// would move a session out from under a record the record pass then
		// classifies as conflicting, splitting the record from its session in
		// the mirror direction of the case this rescue guards.
		observations, err := loadRescueRecordsTx(tx, rescueObservationQuery, p.ObservationIDs)
		if err != nil {
			return err
		}
		prompts, err := loadRescueRecordsTx(tx, rescuePromptQuery, p.PromptIDs)
		if err != nil {
			return err
		}

		scope := resolveRescueSessionScope(p.SessionIDs, observations, prompts)
		plan, err := planRescueSessionsTx(tx, scope, target, result)
		if err != nil {
			return err
		}

		observationMoves, err := planRescueRecordsTx(tx, rescueObservationQuery, "observation", observations, plan, target, result)
		if err != nil {
			return err
		}
		promptMoves, err := planRescueRecordsTx(tx, rescuePromptQuery, "prompt", prompts, plan, target, result)
		if err != nil {
			return err
		}

		// Plan settled — only now does anything change.
		for _, sessionID := range plan.claim {
			// The ownership stamp also assigns the project and counts the session.
			if plan.stampOwnershipMode[sessionID] {
				continue
			}
			if _, err := s.execHook(tx, rescueSessionQuery.updateProject, target, sessionID); err != nil {
				return err
			}
			result.RescuedSessions++
		}
		for _, sessionID := range scope.ordered {
			if !plan.stampOwnershipMode[sessionID] {
				continue
			}
			// The owner test is canonical, so it cannot be one SQL CASE over
			// `id = 'manual-save-' || project`.
			mode := SessionOwnershipShared
			if manualSaveOwnerProject(sessionID, target) {
				mode = SessionOwnershipProjectOwned
			}
			res, err := s.execHook(tx, rescueSessionQuery.stampOwnershipMode,
				target, mode, sessionID, sqlWhitespaceTrimSet,
			)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("stamp ownership mode for session %q: updated %d rows, want 1", sessionID, n)
			}
			result.RescuedSessions++
		}
		for _, query := range []struct {
			query rescueRecordQuery
			moves []int64
			count *int64
		}{
			{rescueObservationQuery, observationMoves, &result.RescuedObservations},
			{rescuePromptQuery, promptMoves, &result.RescuedPrompts},
		} {
			for _, id := range query.moves {
				if _, err := s.execHook(tx, query.query.updateProject, target, id); err != nil {
					return err
				}
				*query.count++
			}
		}

		journaled, err := s.enqueueRescuedProjectMutationsTx(tx, target, scope.ordered, plan.stampOwnershipMode, p)
		if err != nil {
			return err
		}
		result.Journaled = journaled
		result.Complete = len(result.Blocked) == 0
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// rescuePlan is the settled decision about session ownership, computed before
// any row is written.
type rescuePlan struct {
	// claim lists unowned sessions that will be moved to the target.
	claim []string
	// stampOwnershipMode identifies sessions owned by the target after rescue
	// whose blank mode can be deterministically classified from their session ID.
	stampOwnershipMode map[string]bool
	// willOwn reports, for every session in scope, whether it belongs to the
	// target once the plan is applied.
	willOwn map[string]bool
}

// planRescueSessionsTx decides which sessions can move, without moving any. An
// unowned session that already parents a record owned by another project stays
// put: claiming it would split that record from its session.
func planRescueSessionsTx(tx *sql.Tx, scope rescueSessionScope, target string, result *ProjectRescueResult) (rescuePlan, error) {
	plan := rescuePlan{
		stampOwnershipMode: make(map[string]bool),
		willOwn:            make(map[string]bool, len(scope.ordered)),
	}
	for _, sessionID := range scope.ordered {
		project, mode, found, err := sessionOwnershipTx(tx, sessionID)
		if err != nil {
			return plan, err
		}
		switch {
		case !found:
			if scope.explicit[sessionID] {
				result.countOutcome(rescueMissing)
				result.block("session", sessionID, RescueBlockedMissing, "")
			}
		case project == target:
			plan.willOwn[sessionID] = true
			if mode == "" {
				plan.stampOwnershipMode[sessionID] = true
			} else if scope.explicit[sessionID] {
				result.countOutcome(rescueAlreadyOwned)
			}
		case project != "":
			if scope.explicit[sessionID] {
				result.countOutcome(rescueConflict)
			}
			result.block("session", sessionID, RescueBlockedOwnedByOtherProject, project)
		default:
			_, owner, err := foreignRecordOwnerTx(tx, sessionID, target)
			if err != nil {
				return plan, err
			}
			if owner != "" {
				// Leaving the session unowned keeps it with its records; moving
				// it would strand the foreign-owned one.
				if scope.explicit[sessionID] {
					result.countOutcome(rescueConflict)
				}
				result.block("session", sessionID, RescueBlockedDependentRecordOwnedByOtherProject, owner)
				continue
			}
			plan.claim = append(plan.claim, sessionID)
			plan.willOwn[sessionID] = true
			if mode == "" {
				plan.stampOwnershipMode[sessionID] = true
			}
		}
	}
	return plan, nil
}

// planRescueRecordsTx decides which records can move, without moving any.
func planRescueRecordsTx(tx *sql.Tx, query rescueRecordQuery, kind string, records []rescueRecord, plan rescuePlan, target string, result *ProjectRescueResult) ([]int64, error) {
	var moves []int64
	for _, record := range records {
		id := strconv.FormatInt(record.id, 10)
		if !record.exists {
			result.countOutcome(rescueMissing)
			result.block(kind, id, RescueBlockedMissing, "")
			continue
		}
		var raw sql.NullString
		if err := tx.QueryRow(query.selectProject, record.id).Scan(&raw); err != nil {
			return nil, err
		}
		owned, _ := NormalizeProject(strings.TrimSpace(raw.String))
		if owned == target {
			result.countOutcome(rescueAlreadyOwned)
			continue
		}
		if owned != "" {
			result.countOutcome(rescueConflict)
			result.block(kind, id, RescueBlockedOwnedByOtherProject, owned)
			continue
		}
		if !plan.willOwn[record.sessionID] {
			result.countOutcome(rescueConflict)
			result.block(kind, id, RescueBlockedSessionOwnedByOtherProject, "")
			continue
		}
		moves = append(moves, record.id)
	}
	return moves, nil
}

// rescueOutcome classifies what happened to one record during a rescue.
type rescueOutcome int

const (
	rescueRescued rescueOutcome = iota
	rescueAlreadyOwned
	rescueConflict
	rescueMissing
)

func (r *ProjectRescueResult) countOutcome(outcome rescueOutcome) {
	switch outcome {
	case rescueAlreadyOwned, rescueMissing:
		r.SkippedRecords++
	case rescueConflict:
		r.ConflictingRecords++
	}
}

type rescueRecordQuery struct {
	// selectSessionID reads the parent session id of one record. It is empty for
	// sessions, which have no parent.
	selectSessionID    string
	selectProject      string
	updateProject      string
	stampOwnershipMode string
}

var (
	rescueObservationQuery = rescueRecordQuery{
		selectSessionID: `SELECT session_id FROM observations WHERE id = ?`,
		selectProject:   `SELECT project FROM observations WHERE id = ?`,
		updateProject:   `UPDATE observations SET project = ? WHERE id = ? AND ifnull(trim(project), '') = ''`,
	}
	rescuePromptQuery = rescueRecordQuery{
		selectSessionID: `SELECT session_id FROM user_prompts WHERE id = ?`,
		selectProject:   `SELECT project FROM user_prompts WHERE id = ?`,
		updateProject:   `UPDATE user_prompts SET project = ? WHERE id = ? AND ifnull(trim(project), '') = ''`,
	}
	rescueSessionQuery = rescueRecordQuery{
		selectProject:      `SELECT project FROM sessions WHERE id = ?`,
		updateProject:      `UPDATE sessions SET project = ? WHERE id = ? AND ifnull(trim(project), '') = ''`,
		stampOwnershipMode: `UPDATE sessions SET project = ?, ownership_mode = ? WHERE id = ? AND ifnull(trim(ownership_mode, ?), '') = ''`,
	}
)

// rescueRecord is the pre-read ownership state of one requested record.
type rescueRecord struct {
	id        int64
	sessionID string
	exists    bool
}

func loadRescueRecordsTx(tx *sql.Tx, query rescueRecordQuery, ids []int64) ([]rescueRecord, error) {
	records := make([]rescueRecord, 0, len(ids))
	for _, id := range ids {
		record := rescueRecord{id: id}
		err := tx.QueryRow(query.selectSessionID, id).Scan(&record.sessionID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		record.exists = err == nil
		records = append(records, record)
	}
	return records, nil
}

// rescueSessionScope is the set of sessions whose ownership must move with the
// requested records: the explicitly requested ones plus every parent session.
type rescueSessionScope struct {
	ordered  []string
	explicit map[string]bool
}

func resolveRescueSessionScope(explicitIDs []string, recordGroups ...[]rescueRecord) rescueSessionScope {
	scope := rescueSessionScope{explicit: make(map[string]bool, len(explicitIDs))}
	seen := map[string]bool{}
	add := func(id string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		scope.ordered = append(scope.ordered, id)
	}
	for _, id := range explicitIDs {
		scope.explicit[id] = true
		add(id)
	}
	for _, group := range recordGroups {
		for _, record := range group {
			if record.exists {
				add(record.sessionID)
			}
		}
	}
	return scope
}

func (s *Store) MigrateProject(oldName, newName string) (*MigrateResult, error) {
	// The rename lands on the migrated (normalized) identity — every other
	// write path normalizes project names, so a rename must as well or the
	// renamed records would carry a spelling no other route can produce.
	newName, _ = NormalizeProject(newName)
	if oldName == "" || newName == "" || oldName == newName {
		return &MigrateResult{}, nil
	}

	// Check if old project has any records (short-circuit on first match)
	var exists bool
	err := s.db.QueryRow(
		`SELECT EXISTS(
			SELECT 1 FROM observations WHERE project = ?
			UNION ALL
			SELECT 1 FROM sessions WHERE project = ?
			UNION ALL
			SELECT 1 FROM user_prompts WHERE project = ?
		)`, oldName, oldName, oldName,
	).Scan(&exists)
	if err != nil {
		return nil, fmt.Errorf("check old project: %w", err)
	}
	if !exists {
		return &MigrateResult{}, nil
	}

	result := &MigrateResult{Migrated: true}

	err = s.withTx(func(tx *sql.Tx) error {
		// FTS triggers handle index updates automatically on UPDATE
		res, err := s.execHook(tx, `UPDATE observations SET project = ? WHERE project = ?`, newName, oldName)
		if err != nil {
			return fmt.Errorf("migrate observations: %w", err)
		}
		result.ObservationsUpdated, _ = res.RowsAffected()

		res, err = s.execHook(tx, `UPDATE sessions SET project = ? WHERE project = ?`, newName, oldName)
		if err != nil {
			return fmt.Errorf("migrate sessions: %w", err)
		}
		result.SessionsUpdated, _ = res.RowsAffected()

		res, err = s.execHook(tx, `UPDATE user_prompts SET project = ? WHERE project = ?`, newName, oldName)
		if err != nil {
			return fmt.Errorf("migrate prompts: %w", err)
		}
		result.PromptsUpdated, _ = res.RowsAffected()

		// Migrate the old name's sync identity — pending journal rows and
		// enrollment — so renaming a project (including one that was
		// consolidated) keeps a single deliverable sync identity. Only the
		// exact spelling whose records moved above is migrated: a distinct
		// project stored under the normalized spelling keeps its own journal
		// rows and enrollment.
		if err := s.migrateProjectSyncIdentityTx(tx, []string{oldName}, newName); err != nil {
			return fmt.Errorf("migrate sync identity: %w", err)
		}

		// Enqueue sync mutations so cloud sync picks up the migrated records.
		// Same pattern used by EnrollProject and MergeProjects.
		return s.backfillProjectSyncMutationsTx(tx, newName)
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// ─── Project Queries ──────────────────────────────────────────────────────────

// ProjectNameCount holds a project name and how many observations it has.
type ProjectNameCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// ListProjectNames returns all distinct project names from observations,
// ordered alphabetically. Used for fuzzy matching and consolidation.
func (s *Store) ListProjectNames() ([]string, error) {
	return s.ListProjectNamesContext(context.Background())
}

// ListProjectNamesContext supports cancellation while reading project names.
func (s *Store) ListProjectNamesContext(ctx context.Context) ([]string, error) {
	rows, err := s.queryContextSection(ctx, s.db,
		`SELECT DISTINCT project FROM observations
		 WHERE project IS NOT NULL AND project != '' AND deleted_at IS NULL
		 ORDER BY project`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		results = append(results, name)
	}
	return results, rows.Err()
}

// ListProjectsForCloudEnrollment returns every local identity that can be
// enrolled, normalized and ordered deterministically for the cloud TUI.
func (s *Store) ListProjectsForCloudEnrollment() ([]string, error) {
	rows, err := s.queryItHook(s.db, `SELECT project FROM (
		SELECT project FROM observations WHERE deleted_at IS NULL
		UNION
		SELECT project FROM sessions
		UNION
		SELECT project FROM user_prompts
		UNION
		SELECT project FROM sync_enrolled_projects
	) WHERE project IS NOT NULL AND TRIM(project) != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	projects := make(map[string]struct{})
	for rows.Next() {
		var project string
		if err := rows.Scan(&project); err != nil {
			return nil, err
		}
		project, _ = NormalizeProject(project)
		if strings.TrimSpace(project) != "" {
			projects[project] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	results := make([]string, 0, len(projects))
	for project := range projects {
		results = append(results, project)
	}
	sort.Strings(results)
	return results, nil
}

// ProjectStats holds aggregate statistics for a single project.
type ProjectStats struct {
	Name             string   `json:"name"`
	ObservationCount int      `json:"observation_count"`
	SessionCount     int      `json:"session_count"`
	PromptCount      int      `json:"prompt_count"`
	Directories      []string `json:"directories"` // unique directories from sessions
}

// ListProjectsWithStats returns all projects with aggregated counts. Ordered
// by observation count descending. When org is non-empty (#776), observation
// counts are scoped to that org and the result set is limited to projects
// that have at least one observation tagged with it — sessions and prompts
// have no org axis of their own, so they only enrich projects already
// selected by the org filter rather than reintroducing unfiltered ones.
func (s *Store) ListProjectsWithStats(org string) ([]ProjectStats, error) {
	// Observation counts per project
	obsQuery := `SELECT project, COUNT(*) as cnt
		 FROM observations
		 WHERE project IS NOT NULL AND project != '' AND deleted_at IS NULL`
	obsArgs := []any{}
	if org != "" {
		obsQuery += " AND org = ?"
		obsArgs = append(obsArgs, org)
	}
	obsQuery += " GROUP BY project"
	obsRows, err := s.queryItHook(s.db, obsQuery, obsArgs...)
	if err != nil {
		return nil, fmt.Errorf("list projects obs: %w", err)
	}
	defer obsRows.Close()

	statsMap := make(map[string]*ProjectStats)
	for obsRows.Next() {
		var name string
		var cnt int
		if err := obsRows.Scan(&name, &cnt); err != nil {
			return nil, err
		}
		statsMap[name] = &ProjectStats{Name: name, ObservationCount: cnt}
	}
	if err := obsRows.Err(); err != nil {
		return nil, err
	}

	// Session counts + directories per project
	sessRows, err := s.queryItHook(s.db,
		`SELECT project, COUNT(*) as cnt, directory
		 FROM sessions
		 WHERE project IS NOT NULL AND project != ''
		 GROUP BY project, directory`,
	)
	if err != nil {
		return nil, fmt.Errorf("list projects sessions: %w", err)
	}
	defer sessRows.Close()

	type projDir struct {
		count int
		dirs  map[string]bool
	}
	sessData := make(map[string]*projDir)
	for sessRows.Next() {
		var name, dir string
		var cnt int
		if err := sessRows.Scan(&name, &cnt, &dir); err != nil {
			return nil, err
		}
		if sessData[name] == nil {
			sessData[name] = &projDir{dirs: make(map[string]bool)}
		}
		sessData[name].count += cnt
		if dir != "" {
			sessData[name].dirs[dir] = true
		}
	}
	if err := sessRows.Err(); err != nil {
		return nil, err
	}

	for name, sd := range sessData {
		if statsMap[name] == nil {
			if org != "" {
				// This project had no observation tagged with org: skip it
				// rather than reintroducing it via session data alone.
				continue
			}
			statsMap[name] = &ProjectStats{Name: name}
		}
		statsMap[name].SessionCount = sd.count
		for d := range sd.dirs {
			statsMap[name].Directories = append(statsMap[name].Directories, d)
		}
	}

	// Prompt counts per project
	promptRows, err := s.queryItHook(s.db,
		`SELECT project, COUNT(*) as cnt
		 FROM user_prompts
		 WHERE project IS NOT NULL AND project != ''
		 GROUP BY project`,
	)
	if err != nil {
		return nil, fmt.Errorf("list projects prompts: %w", err)
	}
	defer promptRows.Close()

	for promptRows.Next() {
		var name string
		var cnt int
		if err := promptRows.Scan(&name, &cnt); err != nil {
			return nil, err
		}
		if statsMap[name] == nil {
			if org != "" {
				continue
			}
			statsMap[name] = &ProjectStats{Name: name}
		}
		statsMap[name].PromptCount = cnt
	}
	if err := promptRows.Err(); err != nil {
		return nil, err
	}

	// Convert to slice, sorted by observation count descending
	results := make([]ProjectStats, 0, len(statsMap))
	for _, ps := range statsMap {
		results = append(results, *ps)
	}
	// Simple insertion sort — project lists are small
	for i := 1; i < len(results); i++ {
		for j := i; j > 0 && results[j].ObservationCount > results[j-1].ObservationCount; j-- {
			results[j], results[j-1] = results[j-1], results[j]
		}
	}

	return results, nil
}

// HasObservationsForProject checks for a live observation using the exact stored
// project name, matching membership in ListProjectNames without enumerating it.
// Sessions, prompts and enrollment alone do not establish this membership.
func (s *Store) HasObservationsForProject(name string) (bool, error) {
	if name == "" {
		return false, nil
	}
	var exists bool
	err := s.db.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM observations WHERE project = ? AND deleted_at IS NULL LIMIT 1
	)`, name).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists, nil
}

// CountObservationsForProject returns the number of non-deleted observations
// for the given project name. Used by handleSave for the similar-project
// warning instead of the heavier ListProjectsWithStats.
func (s *Store) CountObservationsForProject(name string) (int, error) {
	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM observations WHERE project = ? AND deleted_at IS NULL`,
		name,
	).Scan(&count)
	return count, err
}

// MergeResult summarizes the result of merging multiple project name variants
// into a single canonical project name.
type MergeResult struct {
	Canonical           string   `json:"canonical"`
	SourcesMerged       []string `json:"sources_merged"`
	ObservationsUpdated int64    `json:"observations_updated"`
	SessionsUpdated     int64    `json:"sessions_updated"`
	PromptsUpdated      int64    `json:"prompts_updated"`
}

// MergeProjects migrates all records from each source project name into the
// canonical name. Every source must normalize to the canonical name; sources
// that exactly equal the canonical name or have no records are skipped.
// All updates are performed inside a single transaction for atomicity.
func (s *Store) MergeProjects(sources []string, canonical string) (*MergeResult, error) {
	return s.mergeProjects(sources, canonical, false)
}

// MergeExplicitProjectVariants admits explicitly named separator and normalization variants for admin use.
func (s *Store) MergeExplicitProjectVariants(sources []string, canonical string) (*MergeResult, error) {
	return s.mergeProjects(sources, canonical, true)
}

func mergeProjectEligible(source, canonical string, explicit bool) bool {
	if source == canonical {
		return true
	}
	if !explicit {
		return false
	}
	strip := func(name string) string {
		return strings.Map(func(r rune) rune {
			if r == '-' || r == '_' || r == ' ' {
				return -1
			}
			return r
		}, name)
	}
	return strip(source) == strip(canonical) && source != canonical
}

// ExplicitProjectMergePreview is a point-in-time estimate of source rows the
// merge updates. Backfill mutations are intentionally not included: apply may
// enqueue additional mutations and must revalidate against its own transaction.
type ExplicitProjectMergePreview struct {
	Canonical           string
	Source              string
	ObservationsUpdated int64
	SessionsUpdated     int64
	PromptsUpdated      int64
	SyncIdentityChanges bool
}

// PreviewExplicitProjectMerge reads one consistent SQLite transaction without
// writing. A later apply can observe different data and return different counts.
func (s *Store) PreviewExplicitProjectMerge(source, canonical string) (*ExplicitProjectMergePreview, error) {
	canonical, _ = NormalizeProject(canonical)
	normalizedSource, _ := NormalizeProject(source)
	if canonical == ReservedInboxProjectName {
		return nil, fmt.Errorf("reserved inbox project cannot be a merge destination")
	}
	// Preserve the exact trimmed legacy spelling for SQL selection. Case and
	// Unicode variants may normalize to the target but identify distinct rows.
	if canonical == "" || normalizedSource == "" || strings.TrimSpace(source) == canonical || !mergeProjectEligible(normalizedSource, canonical, true) {
		return nil, fmt.Errorf("source project %q must be a distinct legacy case, separator or Unicode normalization variant of canonical project %q", source, canonical)
	}
	name := strings.TrimSpace(source)
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }() // Commit makes the deferred rollback a no-op.
	preview := &ExplicitProjectMergePreview{Canonical: canonical, Source: name}
	for _, item := range []struct {
		table string
		count *int64
	}{
		{"observations", &preview.ObservationsUpdated},
		{"sessions", &preview.SessionsUpdated},
		{"user_prompts", &preview.PromptsUpdated},
	} {
		if err := tx.QueryRow(`SELECT COUNT(*) FROM `+item.table+` WHERE project = ?`, name).Scan(item.count); err != nil {
			return nil, fmt.Errorf("count %s: %w", item.table, err)
		}
	}
	var enrolled, pending int64
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sync_enrolled_projects WHERE project = ?`, name).Scan(&enrolled); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE acked_at IS NULL AND
		(project = ? OR (json_valid(payload) AND json_extract(payload, '$.project') = ?))`, name, name).Scan(&pending); err != nil {
		return nil, err
	}
	preview.SyncIdentityChanges = enrolled > 0 || pending > 0
	if preview.ObservationsUpdated+preview.SessionsUpdated+preview.PromptsUpdated+enrolled+pending == 0 {
		return nil, fmt.Errorf("source project %q does not exist", name)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return preview, nil
}

func (s *Store) mergeProjects(sources []string, canonical string, explicit bool) (*MergeResult, error) {
	canonical, _ = NormalizeProject(canonical)
	if canonical == "" {
		return nil, fmt.Errorf("canonical project name must not be empty")
	}
	if canonical == ReservedInboxProjectName {
		return nil, fmt.Errorf("reserved inbox project cannot be a merge destination")
	}
	validatedSources := make([]string, len(sources))
	for i, source := range sources {
		normalizedSource, _ := NormalizeProject(source)
		if normalizedSource == "" {
			return nil, fmt.Errorf("source project name must not be empty")
		}
		if !mergeProjectEligible(normalizedSource, canonical, explicit) {
			if explicit {
				return nil, fmt.Errorf("source project %q must normalize to canonical project %q or differ only by ASCII spaces, '-' and '_' separators", source, canonical)
			}
			return nil, fmt.Errorf("source project %q must normalize to canonical project %q", source, canonical)
		}
		validatedSources[i] = normalizedSource
	}

	result := &MergeResult{Canonical: canonical}

	err := s.withTx(func(tx *sql.Tx) error {
		seenSources := make(map[string]struct{})
		for i, srcInput := range sources {
			srcNormalized := validatedSources[i]
			if _, seen := seenSources[srcInput]; seen {
				continue
			}
			seenSources[srcInput] = struct{}{}

			sourceVariants := projectMergeSourceVariants(srcInput, srcNormalized, canonical)
			if explicit {
				sourceVariants = projectMergeSourceVariantsEligible(srcInput, srcNormalized, canonical, true)
			}
			// Canonical input is a no-op only when its identity exists. Use the
			// same explicit existence check for canonical and variant sources.
			sourceName := strings.TrimSpace(srcInput)
			syncIdentityPresent := false
			if explicit {
				var count int
				for _, table := range []string{"observations", "sessions", "user_prompts", "sync_enrolled_projects"} {
					var n int
					if err := tx.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE project = ?`, sourceName).Scan(&n); err != nil {
						return fmt.Errorf("check source project %q: %w", sourceName, err)
					}
					count += n
					if table == "sync_enrolled_projects" && n > 0 {
						syncIdentityPresent = true
					}
				}
				// Match the pending journal rows the migration actually rewrites,
				// including a source present only in a valid JSON payload.
				var pending int
				if err := tx.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE acked_at IS NULL AND
					(project = ? OR (json_valid(payload) AND json_extract(payload, '$.project') = ?))`,
					sourceName, sourceName).Scan(&pending); err != nil {
					return fmt.Errorf("check source project %q: %w", sourceName, err)
				}
				count += pending
				syncIdentityPresent = syncIdentityPresent || pending > 0
				if count == 0 {
					return fmt.Errorf("source project %q does not exist", sourceName)
				}
			}
			if srcInput == canonical || len(sourceVariants) == 0 {
				continue
			}

			placeholders := sqlPlaceholders(len(sourceVariants))
			args := make([]any, 0, len(sourceVariants)+1)
			args = append(args, canonical)
			for _, variant := range sourceVariants {
				args = append(args, variant)
			}
			sourceUpdated := false

			res, err := s.execHook(tx, `UPDATE observations SET project = ? WHERE project IN (`+placeholders+`)`, args...)
			if err != nil {
				return fmt.Errorf("merge observations %q → %q: %w", srcNormalized, canonical, err)
			}
			n, _ := res.RowsAffected()
			result.ObservationsUpdated += n
			sourceUpdated = sourceUpdated || n > 0

			res, err = s.execHook(tx, `UPDATE sessions SET project = ? WHERE project IN (`+placeholders+`)`, args...)
			if err != nil {
				return fmt.Errorf("merge sessions %q → %q: %w", srcNormalized, canonical, err)
			}
			n, _ = res.RowsAffected()
			result.SessionsUpdated += n
			sourceUpdated = sourceUpdated || n > 0

			res, err = s.execHook(tx, `UPDATE user_prompts SET project = ? WHERE project IN (`+placeholders+`)`, args...)
			if err != nil {
				return fmt.Errorf("merge prompts %q → %q: %w", srcNormalized, canonical, err)
			}
			n, _ = res.RowsAffected()
			result.PromptsUpdated += n
			sourceUpdated = sourceUpdated || n > 0

			// Migrate the source's sync identity — pending journal rows and
			// enrollment — so no legacy mutation suppresses canonical backfill
			// or is later skip-acked as belonging to a non-enrolled project.
			if err := s.migrateProjectSyncIdentityTx(tx, sourceVariants, canonical); err != nil {
				return fmt.Errorf("merge sync identity %q → %q: %w", srcNormalized, canonical, err)
			}

			if sourceUpdated || syncIdentityPresent {
				result.SourcesMerged = append(result.SourcesMerged, sourceVariants[0])
			}
		}
		// Enqueue sync mutations so cloud sync picks up the merged records.
		// Same pattern used by EnrollProject.
		return s.backfillProjectSyncMutationsTx(tx, canonical)
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// sqlPlaceholders returns a comma-separated list of parameter markers only.
// Values are still passed separately through query arguments; no user data is
// interpolated into SQL here.
func sqlPlaceholders(count int) string {
	return strings.TrimRight(strings.Repeat("?,", count), ",")
}

func projectMergeSourceVariants(rawSource, normalizedSource, canonical string) []string {
	return projectMergeSourceVariantsEligible(rawSource, normalizedSource, canonical, false)
}

func projectMergeSourceVariantsEligible(rawSource, normalizedSource, canonical string, explicit bool) []string {
	rawSource = strings.TrimSpace(rawSource)
	if rawSource == "" || rawSource == canonical || !mergeProjectEligible(normalizedSource, canonical, explicit) {
		return nil
	}
	return []string{rawSource}
}

// migrateProjectSyncIdentityTx moves the pending sync journal rows and the
// cloud sync enrollment of the given source project spellings onto the
// canonical name, so a merged or renamed project keeps a single deliverable
// sync identity. Pending mutations are migrated in place — journal project
// column and payload project field — which preserves their entity coverage
// (so backfill correctly skips those entities) while making them deliverable
// under the canonical enrollment instead of being skip-acked as non-enrolled.
// Acked journal rows are immutable history and stay untouched.
func (s *Store) migrateProjectSyncIdentityTx(tx *sql.Tx, sources []string, canonical string) error {
	seen := make(map[string]struct{}, len(sources))
	variants := make([]string, 0, len(sources))
	for _, source := range sources {
		source = strings.TrimSpace(source)
		if source == "" || source == canonical {
			continue
		}
		if _, ok := seen[source]; ok {
			continue
		}
		seen[source] = struct{}{}
		variants = append(variants, source)
	}
	if len(variants) == 0 {
		return nil
	}

	placeholders := sqlPlaceholders(len(variants))
	variantArgs := make([]any, 0, len(variants))
	for _, variant := range variants {
		variantArgs = append(variantArgs, variant)
	}

	// Migrate pending journal rows: both rows whose project column carries a
	// source spelling and rows whose payload still embeds one.
	args := make([]any, 0, 3*len(variants)+2)
	args = append(args, variantArgs...)
	args = append(args, canonical, canonical)
	args = append(args, variantArgs...)
	args = append(args, variantArgs...)
	if _, err := s.execHook(tx, `
		UPDATE sync_mutations
		SET payload = CASE
				WHEN json_valid(payload) AND json_extract(payload, '$.project') IN (`+placeholders+`)
				THEN json_set(payload, '$.project', ?)
				ELSE payload
			END,
			project = ?
		WHERE acked_at IS NULL
		  AND (project IN (`+placeholders+`)
		       OR (json_valid(payload) AND json_extract(payload, '$.project') IN (`+placeholders+`)))`,
		args...,
	); err != nil {
		return fmt.Errorf("migrate pending sync mutations: %w", err)
	}

	// Carry enrollment: if any source spelling was enrolled, the canonical
	// name becomes (or stays) enrolled and the source rows are superseded.
	insertArgs := make([]any, 0, len(variants)+1)
	insertArgs = append(insertArgs, canonical)
	insertArgs = append(insertArgs, variantArgs...)
	if _, err := s.execHook(tx, `
		INSERT OR IGNORE INTO sync_enrolled_projects (project)
		SELECT ? WHERE EXISTS (
			SELECT 1 FROM sync_enrolled_projects WHERE project IN (`+placeholders+`)
		)`,
		insertArgs...,
	); err != nil {
		return fmt.Errorf("carry sync enrollment: %w", err)
	}
	if _, err := s.execHook(tx,
		`DELETE FROM sync_enrolled_projects WHERE project IN (`+placeholders+`)`,
		variantArgs...,
	); err != nil {
		return fmt.Errorf("supersede source sync enrollment: %w", err)
	}
	return nil
}

// ─── Project Pruning ─────────────────────────────────────────────────────────

// PruneResult holds the outcome of pruning a single project.
type PruneResult struct {
	Project         string `json:"project"`
	SessionsDeleted int64  `json:"sessions_deleted"`
	PromptsDeleted  int64  `json:"prompts_deleted"`
}

// PruneProject removes prompts and sessions without observations for a project
// that has zero active observations. Soft-deleted observations and their
// sessions are retained.
func (s *Store) PruneProject(project string) (*PruneResult, error) {
	if project == "" {
		return nil, fmt.Errorf("project name must not be empty")
	}

	// Safety check: refuse to prune if observations exist.
	count, err := s.CountObservationsForProject(project)
	if err != nil {
		return nil, fmt.Errorf("count observations: %w", err)
	}
	if count > 0 {
		return nil, fmt.Errorf("project %q still has %d observations — cannot prune", project, count)
	}

	result := &PruneResult{Project: project}

	err = s.withTx(func(tx *sql.Tx) error {
		res, err := s.execHook(tx, `DELETE FROM user_prompts WHERE project = ?`, project)
		if err != nil {
			return fmt.Errorf("prune prompts: %w", err)
		}
		result.PromptsDeleted, _ = res.RowsAffected()

		res, err = s.execHook(tx, `DELETE FROM sessions
			WHERE project = ?
			  AND NOT EXISTS (SELECT 1 FROM observations WHERE observations.session_id = sessions.id)`, project)
		if err != nil {
			return fmt.Errorf("prune sessions: %w", err)
		}
		result.SessionsDeleted, _ = res.RowsAffected()

		return nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// ─── Delete Project ───────────────────────────────────────────────────────────

// DeleteProjectResult summarises a cascade project deletion.
type DeleteProjectResult struct {
	Project             string `json:"project"`
	ObservationsDeleted int64  `json:"observations_deleted"`
	PromptsDeleted      int64  `json:"prompts_deleted"`
	SessionsDeleted     int64  `json:"sessions_deleted"`
	HardDelete          bool   `json:"hard_delete"`
}

// DeleteProject removes all data associated with a project in a single
// transaction.
//
// When hardDelete is true: observation rows are permanently removed, prompts
// are hard-deleted, and sessions are hard-deleted. memory_relations that
// reference any removed observation are marked orphaned (audit history).
//
// When hardDelete is false: observations are soft-deleted (deleted_at set),
// and prompts are hard-deleted. Sessions are NOT removed in this path because
// observations.session_id is a NOT NULL FK to sessions — removing sessions
// while soft-deleted observation rows still reference them would violate the FK
// constraint. The session rows remain and can be cleaned up with
// engram delete session <id> once the observations are purged.
//
// Returns ErrProjectNotFound when no sessions or observations exist for the
// given project name.
func (s *Store) DeleteProject(project string, hardDelete bool) (*DeleteProjectResult, error) {
	project = strings.TrimSpace(project)
	if project == "" {
		return nil, fmt.Errorf("project name must not be empty")
	}

	result := &DeleteProjectResult{Project: project, HardDelete: hardDelete}

	err := s.withTx(func(tx *sql.Tx) error {
		// Existence check: at least one session or observation must exist.
		var sessionCount int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM sessions WHERE project = ?`, project).Scan(&sessionCount); err != nil {
			return fmt.Errorf("delete project: count sessions: %w", err)
		}
		var obsCount int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM observations WHERE project = ?`, project).Scan(&obsCount); err != nil {
			return fmt.Errorf("delete project: count observations: %w", err)
		}
		if sessionCount == 0 && obsCount == 0 {
			return fmt.Errorf("%w: %q", ErrProjectNotFound, project)
		}

		// 1. Delete/soft-delete observations.
		if hardDelete {
			// Orphan memory_relations rows that reference any observation in this project.
			if _, err := s.execHook(tx, `
				UPDATE memory_relations
				SET judgment_status = 'orphaned',
				    updated_at      = datetime('now')
				WHERE source_id IN (SELECT sync_id FROM observations WHERE project = ?)
				   OR target_id IN (SELECT sync_id FROM observations WHERE project = ?)
			`, project, project); err != nil {
				return fmt.Errorf("delete project: orphan relations: %w", err)
			}
			res, err := s.execHook(tx, `DELETE FROM observations WHERE project = ?`, project)
			if err != nil {
				return fmt.Errorf("delete project: hard-delete observations: %w", err)
			}
			result.ObservationsDeleted, _ = res.RowsAffected()
		} else {
			deletedAt := Now()
			res, err := s.execHook(tx, `
				UPDATE observations
				SET deleted_at = ?,
				    updated_at = ?
				WHERE project = ? AND deleted_at IS NULL
			`, deletedAt, deletedAt, project)
			if err != nil {
				return fmt.Errorf("delete project: soft-delete observations: %w", err)
			}
			result.ObservationsDeleted, _ = res.RowsAffected()
		}

		// 2. Delete prompts for the project (no soft-delete mechanism exists).
		res, err := s.execHook(tx, `DELETE FROM user_prompts WHERE project = ?`, project)
		if err != nil {
			return fmt.Errorf("delete project: delete prompts: %w", err)
		}
		result.PromptsDeleted, _ = res.RowsAffected()

		// 3. Delete sessions — only when hard-deleting, because observation rows
		//    reference sessions via a NOT NULL FK and soft-deleted rows are still
		//    present in the table. Keep sessions referenced by either table, even
		//    when the remaining rows belong to another project.
		if hardDelete {
			res, err = s.execHook(tx, `DELETE FROM sessions
				WHERE project = ?
				  AND NOT EXISTS (SELECT 1 FROM observations WHERE observations.session_id = sessions.id)
				  AND NOT EXISTS (SELECT 1 FROM user_prompts WHERE user_prompts.session_id = sessions.id)`, project)
			if err != nil {
				return fmt.Errorf("delete project: delete sessions: %w", err)
			}
			result.SessionsDeleted, _ = res.RowsAffected()

			// 4. Record the project delete tombstone. Without it, queued
			//    mutations for this project keep no delete evidence to
			//    supersede against and stay pending forever (doctor remains
			//    blocked on sync_mutation_required_fields).
			normalizedProject, _ := NormalizeProject(project)
			if err := s.recordSyncDeleteTombstoneTx(tx, SyncEntityProject, normalizedProject, "", project, Now()); err != nil {
				return fmt.Errorf("delete project: record project tombstone: %w", err)
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ─── Helpers ─────────────────────────────────────────────────────────────────

func (s *Store) withTx(fn func(tx *sql.Tx) error) error {
	return s.withWriteTimings(nil, fn)
}

func (s *Store) withWriteTimings(timings *WriteTimings, fn func(tx *sql.Tx) error) error {
	return withSQLiteWriteRetry(func() error {
		if timings != nil {
			timings.Attempts++
		}
		started := time.Now()
		tx, err := s.beginTxHook()
		if timings != nil {
			timings.ConnectionWait += time.Since(started)
		}
		if err != nil {
			return err
		}
		defer tx.Rollback()
		started = time.Now()
		err = fn(tx)
		if timings != nil {
			timings.Transaction += time.Since(started)
		}
		if err != nil {
			return err
		}
		started = time.Now()
		err = s.commitHook(tx)
		if timings != nil {
			timings.Commit += time.Since(started)
		}
		return err
	})
}

// modernc.org/sqlite v1.45.0 maps ReadOnly to deferred BEGIN, overriding
// storeDSN's _txlock=immediate. Read-only planners therefore do not reserve a
// writer lock; writable paths continue to use withTx.
func (s *Store) withReadTx(fn func(tx *sql.Tx) error) error {
	return s.withReadTxContext(context.Background(), fn)
}

func (s *Store) withReadTxContext(ctx context.Context, fn func(tx *sql.Tx) error) (err error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && (!errors.Is(rollbackErr, sql.ErrTxDone) || ctx.Err() == nil) {
			if err != nil {
				err = errors.Join(err, rollbackErr)
			} else {
				err = rollbackErr
			}
		}
	}()
	return fn(tx)
}

func withSQLiteWriteRetry(fn func() error) error {
	var lastErr error
	for attempt := 0; attempt <= len(sqliteWriteRetryBackoffs); attempt++ {
		if err := fn(); err != nil {
			lastErr = err
			if !isRetryableSQLiteLockError(err) || attempt == len(sqliteWriteRetryBackoffs) {
				return err
			}
			time.Sleep(sqliteWriteRetryBackoffs[attempt])
			continue
		}
		return nil
	}
	return lastErr
}

func isRetryableSQLiteLockError(err error) bool {
	if err == nil {
		return false
	}
	if primaryCode, ok := sqlitePrimaryErrorCode(err); ok {
		return primaryCode == sqlitePrimaryBusy || primaryCode == sqlitePrimaryLocked
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "database is busy") || strings.Contains(msg, "sqlite_busy") || strings.Contains(msg, "sqlite_locked")
}

func sqlitePrimaryErrorCode(err error) (int, bool) {
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		return sqliteErr.Code() & 0xff, true
	}
	return 0, false
}

func (s *Store) createSessionTx(tx *sql.Tx, id, project, directory, mode string) error {
	if err := validateSessionID(id); err != nil {
		return err
	}
	_, err := s.execHook(tx,
		`INSERT INTO sessions (id, project, ownership_mode, directory, started_at, local_creation_project) VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   project   = CASE WHEN ifnull(trim(sessions.project, ?), '') = '' THEN excluded.project ELSE sessions.project END,
		   ownership_mode = CASE WHEN ifnull(trim(sessions.ownership_mode, ?), '') = '' THEN excluded.ownership_mode ELSE sessions.ownership_mode END,
		   directory = CASE WHEN trim(sessions.directory, ?) = '' THEN excluded.directory ELSE sessions.directory END`,
		id, project, mode, directory, Now(), project, sqlWhitespaceTrimSet, sqlWhitespaceTrimSet, sqlWhitespaceTrimSet,
	)
	return err
}

func (s *Store) startSessionTx(tx *sql.Tx, id, project, directory, mode string) error {
	result, err := s.execHook(tx,
		`INSERT INTO sessions (id, project, ownership_mode, directory, started_at, runtime_lease_expires_at, local_creation_project) VALUES (?, ?, ?, ?, ?, datetime('now', ?), ?)
		 ON CONFLICT(id) DO UPDATE SET
		   project   = CASE WHEN ifnull(trim(sessions.project, ?), '') = '' THEN excluded.project ELSE sessions.project END,
		   ownership_mode = CASE WHEN ifnull(trim(sessions.ownership_mode, ?), '') = '' THEN excluded.ownership_mode ELSE sessions.ownership_mode END,
		   directory = CASE WHEN trim(sessions.directory, ?) = '' THEN excluded.directory ELSE sessions.directory END,
		   runtime_lease_expires_at = excluded.runtime_lease_expires_at
		 WHERE sessions.ended_at IS NULL`,
		id, project, mode, directory, Now(), runtimeSessionLeaseDuration, project, sqlWhitespaceTrimSet, sqlWhitespaceTrimSet, sqlWhitespaceTrimSet,
	)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrSessionAlreadyEnded
	}
	return nil
}

func validSessionOwnershipMode(mode string) bool {
	return mode == SessionOwnershipShared || mode == SessionOwnershipProjectOwned
}

func nullableOwnershipMode(mode string) any {
	if validSessionOwnershipMode(mode) {
		return mode
	}
	return nil
}

func (s *Store) ensureSyncState(targetKey string) error {
	_, err := s.execHook(s.db,
		`INSERT OR IGNORE INTO sync_state (target_key, lifecycle, updated_at) VALUES (?, ?, datetime('now'))`,
		targetKey, SyncLifecycleIdle,
	)
	return err
}

// SyncTargetState summarizes one sync_state row for diagnostics.
// UnackedMutations counts journal rows still awaiting delivery for the target:
// rows stored directly under the target key, plus the project-scoped journal
// rows for cloud:<project> targets (those mutations live under the default
// cloud key and carry the project in their own column).
type SyncTargetState struct {
	TargetKey        string `json:"target_key"`
	Lifecycle        string `json:"lifecycle"`
	UnackedMutations int    `json:"unacked_mutations"`
}

// CleanupForeignSyncTargets retargets pending foreign rows to cloud and removes
// their state only when no terminal journal rows remain.
func (s *Store) CleanupForeignSyncTargets(apply bool) (ForeignSyncTargetCleanupReport, error) {
	report := ForeignSyncTargetCleanupReport{Actions: []ForeignSyncTargetCleanupAction{}}
	runTx := s.withTx
	if !apply {
		runTx = s.withReadTx
	}
	err := runTx(func(tx *sql.Tx) error {
		rows, err := s.queryItHook(tx, `
			SELECT ss.target_key,
				SUM(CASE WHEN sm.acked_at IS NULL AND sm.disposition = 'pending' AND EXISTS(SELECT 1 FROM sync_enrolled_projects sep WHERE sep.project = sm.project) THEN 1 ELSE 0 END),
				COUNT(sm.seq) - SUM(CASE WHEN sm.acked_at IS NULL AND sm.disposition = 'pending' AND EXISTS(SELECT 1 FROM sync_enrolled_projects sep WHERE sep.project = sm.project) THEN 1 ELSE 0 END)
			FROM sync_state ss
			LEFT JOIN sync_mutations sm ON sm.target_key = ss.target_key
			WHERE ss.target_key NOT IN (?, ?, ?)
			  AND NOT EXISTS (
				SELECT 1 FROM sync_enrolled_projects sep
				WHERE ss.target_key = ? || sep.project
			  )
			GROUP BY ss.target_key
			ORDER BY ss.target_key ASC`,
			DefaultSyncTargetKey, SyncInboxTargetKey, LocalChunkTargetKey, DefaultSyncTargetKey+":")
		if err != nil {
			return err
		}
		for rows.Next() {
			var action ForeignSyncTargetCleanupAction
			if err := rows.Scan(&action.TargetKey, &action.RetargetedMutations, &action.RetainedMutations); err != nil {
				return closeRowsWithError(rows, err)
			}
			action.StateRemoved = action.RetainedMutations == 0
			report.Actions = append(report.Actions, action)
		}
		if err := closeRowsWithError(rows, rows.Err()); err != nil {
			return err
		}
		if !apply || len(report.Actions) == 0 {
			return nil
		}

		affectedProjects := map[string]struct{}{}
		movedAny, stateRemovedAny := false, false
		for _, action := range report.Actions {
			if action.RetargetedMutations > 0 {
				projectRows, err := s.queryItHook(tx, `SELECT DISTINCT sm.project FROM sync_mutations sm JOIN sync_enrolled_projects sep ON sep.project = sm.project WHERE sm.target_key = ? AND sm.acked_at IS NULL AND sm.disposition = ?`, action.TargetKey, SyncMutationDispositionPending)
				if err != nil {
					return err
				}
				for projectRows.Next() {
					var project string
					if err := projectRows.Scan(&project); err != nil {
						return closeRowsWithError(projectRows, err)
					}
					affectedProjects[project] = struct{}{}
				}
				if err := closeRowsWithError(projectRows, projectRows.Err()); err != nil {
					return err
				}
				if _, err := s.execHook(tx, `UPDATE sync_mutations SET target_key = ? WHERE target_key = ? AND acked_at IS NULL AND disposition = ? AND EXISTS(SELECT 1 FROM sync_enrolled_projects sep WHERE sep.project = sync_mutations.project)`, DefaultSyncTargetKey, action.TargetKey, SyncMutationDispositionPending); err != nil {
					return err
				}
				movedAny = true
			}
			if action.StateRemoved {
				if _, err := s.execHook(tx, `DELETE FROM sync_state WHERE target_key = ?`, action.TargetKey); err != nil {
					return err
				}
				stateRemovedAny = true
			}
		}
		if movedAny {
			if _, err := s.execHook(tx, `UPDATE sync_state SET last_enqueued_seq = MAX(last_enqueued_seq, (SELECT ifnull(MAX(seq), 0) FROM sync_mutations WHERE target_key = ?)), last_acked_seq = MAX(last_acked_seq, (SELECT ifnull(MAX(seq), 0) FROM sync_mutations WHERE target_key = ? AND acked_at IS NOT NULL)), updated_at = datetime('now') WHERE target_key = ?`, DefaultSyncTargetKey, DefaultSyncTargetKey, DefaultSyncTargetKey); err != nil {
				return err
			}
			if err := s.refreshSyncLifecycleTx(tx, DefaultSyncTargetKey); err != nil {
				return err
			}
			for project := range affectedProjects {
				if err := s.refreshProjectSyncLifecycleTx(tx, project); err != nil {
					return err
				}
			}
		}
		report.Applied = movedAny || stateRemovedAny
		return nil
	})
	if err != nil {
		return ForeignSyncTargetCleanupReport{}, fmt.Errorf("cleanup foreign sync targets: %w", err)
	}
	return report, nil
}

// ForeignSyncTargetDropAction reports one foreign target's drop outcome.
type ForeignSyncTargetDropAction struct {
	TargetKey        string `json:"target_key"`
	DroppedMutations int    `json:"dropped_mutations"`
	RetainedEnrolled int    `json:"retained_enrolled"`
	StateRemoved     bool   `json:"state_removed"`
}

// ForeignSyncTargetDropReport aggregates the drop outcome per foreign target.
type ForeignSyncTargetDropReport struct {
	Actions []ForeignSyncTargetDropAction `json:"actions"`
	Applied bool                          `json:"applied"`
}

// Foreign target attribution mirrors ListSyncStates: pending mutations belong
// to a foreign cloud:<project> target when they are stored under the foreign
// key itself or under the legacy cloud key carrying that project in their own
// column.
const foreignSyncTargetAttributionJoin = `
			LEFT JOIN sync_mutations sm ON sm.acked_at IS NULL AND sm.disposition = 'pending' AND (
				sm.target_key = ss.target_key
				OR (
					ss.target_key LIKE ? || '%'
					AND ss.target_key <> ?
					AND sm.target_key = ?
					AND sm.project = substr(ss.target_key, ?)
				)
			)`

// DropForeignSyncTargetMutations implements the explicit drop operation from
// the approved cloud-inbox design (issue #1013) for the legacy foreign-target
// backlog. Pending mutations attributed to unenrolled targets — stored under
// the foreign key itself or under the legacy cloud key with the foreign
// target's project — are moved to the reserved cloud inbox target and
// acknowledged as discarded with an audit reason; the journal rows themselves
// are never deleted, because the mutation log is append-only forensics. Once
// no pending mutation remains for a foreign target, its sync_state row is
// removed: the doctor's foreign-target check reads sync_state, so keeping the
// row would keep reporting a target no pipeline can ever advance again.
// Mutations whose project IS enrolled are never dropped — run
// CleanupForeignSyncTargets (doctor repair --check sync_target_closed_space)
// first so they are retargeted to the legacy cloud target for delivery; a
// target with enrolled pending mutations is reported with StateRemoved=false
// instead. When project is non-blank, only the cloud:<project> target is
// affected; blank means every foreign target.
func (s *Store) DropForeignSyncTargetMutations(apply bool, project string) (ForeignSyncTargetDropReport, error) {
	report := ForeignSyncTargetDropReport{Actions: []ForeignSyncTargetDropAction{}}
	runTx := s.withTx
	if !apply {
		runTx = s.withReadTx
	}
	err := runTx(func(tx *sql.Tx) error {
		query := `
			SELECT ss.target_key,
				SUM(CASE WHEN sm.seq IS NOT NULL AND NOT EXISTS(SELECT 1 FROM sync_enrolled_projects sep WHERE sep.project = sm.project) THEN 1 ELSE 0 END),
				SUM(CASE WHEN sm.seq IS NOT NULL AND EXISTS(SELECT 1 FROM sync_enrolled_projects sep WHERE sep.project = sm.project) THEN 1 ELSE 0 END)
			FROM sync_state ss` +
			foreignSyncTargetAttributionJoin + `
			WHERE ss.target_key NOT IN (?, ?, ?)
			  AND NOT EXISTS (
				SELECT 1 FROM sync_enrolled_projects sep
				WHERE ss.target_key = ? || sep.project
			  )`
		args := []any{DefaultSyncTargetKey + ":", SyncInboxTargetKey, DefaultSyncTargetKey, len(DefaultSyncTargetKey) + 1, DefaultSyncTargetKey, SyncInboxTargetKey, DefaultSyncTargetKey, DefaultSyncTargetKey + ":"}
		if project != "" {
			query += `
			  AND ss.target_key = ? || ?`
			args = append(args, DefaultSyncTargetKey+":", project)
		}
		query += `
			GROUP BY ss.target_key
			ORDER BY ss.target_key ASC`
		rows, err := s.queryItHook(tx, query, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var action ForeignSyncTargetDropAction
			if err := rows.Scan(&action.TargetKey, &action.DroppedMutations, &action.RetainedEnrolled); err != nil {
				return closeRowsWithError(rows, err)
			}
			action.StateRemoved = action.RetainedEnrolled == 0
			report.Actions = append(report.Actions, action)
		}
		if err := closeRowsWithError(rows, rows.Err()); err != nil {
			return err
		}
		if !apply || len(report.Actions) == 0 {
			return nil
		}

		anyDropped, anyStateRemoved := false, false
		for _, action := range report.Actions {
			droppedHere := 0
			evidence := fmt.Sprintf(`{"target_key":%q,"dropped":%d}`, action.TargetKey, action.DroppedMutations)
			if action.DroppedMutations > 0 {
				// Scope 1: rows stored under the foreign key itself.
				result, err := s.execHook(tx,
					`UPDATE sync_mutations
					 SET target_key = ?, acked_at = datetime('now'), disposition = ?, disposition_reason = ?, disposition_evidence = ?, disposition_at = datetime('now')
					 WHERE target_key = ? AND acked_at IS NULL AND disposition = 'pending'
					   AND NOT EXISTS(SELECT 1 FROM sync_enrolled_projects sep WHERE sep.project = sync_mutations.project)`,
					SyncInboxTargetKey, SyncMutationDispositionDiscarded, "unenrolled_project_drop", evidence, action.TargetKey)
				if err != nil {
					return err
				}
				if affected, _ := result.RowsAffected(); affected > 0 {
					droppedHere += int(affected)
				}
				// Scope 2: rows stored under the legacy cloud key carrying this
				// target's project column (see ListSyncStates attribution).
				if derivedProject := strings.TrimPrefix(action.TargetKey, DefaultSyncTargetKey+":"); derivedProject != "" {
					result, err := s.execHook(tx,
						`UPDATE sync_mutations
						 SET target_key = ?, acked_at = datetime('now'), disposition = ?, disposition_reason = ?, disposition_evidence = ?, disposition_at = datetime('now')
						 WHERE target_key = ? AND project = ? AND acked_at IS NULL AND disposition = 'pending'
						   AND NOT EXISTS(SELECT 1 FROM sync_enrolled_projects sep WHERE sep.project = sync_mutations.project)`,
						SyncInboxTargetKey, SyncMutationDispositionDiscarded, "unenrolled_project_drop", evidence, DefaultSyncTargetKey, derivedProject)
					if err != nil {
						return err
					}
					if affected, _ := result.RowsAffected(); affected > 0 {
						droppedHere += int(affected)
					}
				}
				if droppedHere > 0 {
					anyDropped = true
				}
			}
			// Remove the foreign state row only when nothing pending remains
			// attributable to it. Remaining forensic rows move to the reserved
			// inbox target (disposition kept untouched) so the FK from
			// sync_mutations.target_key to sync_state lets the row go.
			var pendingLeft int
			if err := tx.QueryRow(`
				SELECT COUNT(*)
				FROM sync_mutations sm
				WHERE sm.acked_at IS NULL AND sm.disposition = 'pending' AND (
					sm.target_key = ?
					OR (
						? LIKE ? || '%'
						AND ? <> ?
						AND sm.target_key = ?
						AND sm.project = substr(?, ?)
					)
				)`, action.TargetKey, action.TargetKey, DefaultSyncTargetKey, action.TargetKey, SyncInboxTargetKey, DefaultSyncTargetKey, action.TargetKey, len(DefaultSyncTargetKey)+1).Scan(&pendingLeft); err != nil {
				return err
			}
			if pendingLeft == 0 {
				if _, err := s.execHook(tx,
					`UPDATE sync_mutations SET target_key = ? WHERE target_key = ?`,
					SyncInboxTargetKey, action.TargetKey); err != nil {
					return err
				}
				var derivedProject string
				if strings.HasPrefix(action.TargetKey, DefaultSyncTargetKey+":") {
					derivedProject = strings.TrimPrefix(action.TargetKey, DefaultSyncTargetKey+":")
				}
				if derivedProject != "" {
					if _, err := s.execHook(tx,
						`UPDATE sync_mutations SET target_key = ? WHERE target_key = ? AND project = ?`,
						SyncInboxTargetKey, DefaultSyncTargetKey, derivedProject); err != nil {
						return err
					}
				}
				if _, err := s.execHook(tx, `DELETE FROM sync_state WHERE target_key = ?`, action.TargetKey); err != nil {
					return err
				}
				anyStateRemoved = true
			}
		}
		report.Applied = anyDropped || anyStateRemoved
		return nil
	})
	if err != nil {
		return ForeignSyncTargetDropReport{}, fmt.Errorf("drop foreign sync target mutations: %w", err)
	}
	return report, nil
}

// ListSyncStates returns every sync_state row with its pending mutation count,
// ordered by target key. Doctor uses it to verify the closed set of legitimate
// sync targets.
func (s *Store) ListSyncStates() ([]SyncTargetState, error) {
	rows, err := s.queryItHook(s.db, `
		SELECT ss.target_key, ss.lifecycle, (
			SELECT COUNT(*)
			FROM sync_mutations sm
			WHERE sm.acked_at IS NULL
			  AND sm.disposition = 'pending'
			  AND (
				sm.target_key = ss.target_key
				OR (
					ss.target_key LIKE ?
					AND ss.target_key <> ?
					AND sm.target_key = ?
					AND sm.project = substr(ss.target_key, 7)
				)
			  )
		)
		FROM sync_state ss
		ORDER BY ss.target_key ASC`,
		cloudProjectTargetKeyPattern, SyncInboxTargetKey, DefaultSyncTargetKey,
	)
	if err != nil {
		return nil, err
	}

	var states []SyncTargetState
	for rows.Next() {
		var state SyncTargetState
		if err := rows.Scan(&state.TargetKey, &state.Lifecycle, &state.UnackedMutations); err != nil {
			return nil, closeRowsWithError(rows, err)
		}
		states = append(states, state)
	}
	return states, closeRowsWithError(rows, rows.Err())
}

func (s *Store) getSyncState(targetKey string) (*SyncState, error) {
	row := s.db.QueryRow(`
		SELECT target_key, lifecycle, last_enqueued_seq, last_acked_seq, last_pulled_seq,
		       consecutive_failures, backoff_until, lease_owner, lease_until, reason_code, reason_message, last_error, last_success_at, updated_at
		FROM sync_state WHERE target_key = ?`, targetKey)
	var state SyncState
	if err := row.Scan(&state.TargetKey, &state.Lifecycle, &state.LastEnqueuedSeq, &state.LastAckedSeq, &state.LastPulledSeq, &state.ConsecutiveFailures, &state.BackoffUntil, &state.LeaseOwner, &state.LeaseUntil, &state.ReasonCode, &state.ReasonMessage, &state.LastError, &state.LastSuccessAt, &state.UpdatedAt); err != nil {
		return nil, err
	}
	return &state, nil
}

// Explicit operational writes retain their state even before enrollment.
func (s *Store) getSyncStateTx(tx *sql.Tx, targetKey string) (*SyncState, error) {
	return s.syncStateTx(tx, targetKey, true)
}

// Refreshes may update existing diagnostics, but never mint an unenrolled target.
func (s *Store) getSyncStateForRefreshTx(tx *sql.Tx, targetKey string) (*SyncState, error) {
	allowInsert := true
	if project := foreignCloudProject(targetKey); project != "" {
		enrolled, err := isProjectEnrolledTx(tx, project)
		if err != nil {
			return nil, err
		}
		allowInsert = enrolled
	}
	return s.syncStateTx(tx, targetKey, allowInsert)
}

func (s *Store) syncStateTx(tx *sql.Tx, targetKey string, allowInsert bool) (*SyncState, error) {
	if allowInsert {
		if _, err := s.execHook(tx,
			`INSERT OR IGNORE INTO sync_state (target_key, lifecycle, updated_at) VALUES (?, ?, datetime('now'))`,
			targetKey, SyncLifecycleIdle,
		); err != nil {
			return nil, err
		}
	}
	row := tx.QueryRow(`
		SELECT target_key, lifecycle, last_enqueued_seq, last_acked_seq, last_pulled_seq,
		       consecutive_failures, backoff_until, lease_owner, lease_until, reason_code, reason_message, last_error, last_success_at, updated_at
		FROM sync_state WHERE target_key = ?`, targetKey)
	var state SyncState
	if err := row.Scan(&state.TargetKey, &state.Lifecycle, &state.LastEnqueuedSeq, &state.LastAckedSeq, &state.LastPulledSeq, &state.ConsecutiveFailures, &state.BackoffUntil, &state.LeaseOwner, &state.LeaseUntil, &state.ReasonCode, &state.ReasonMessage, &state.LastError, &state.LastSuccessAt, &state.UpdatedAt); err != nil {
		if !allowInsert && errors.Is(err, sql.ErrNoRows) {
			return &SyncState{TargetKey: targetKey, Lifecycle: SyncLifecycleIdle}, nil
		}
		return nil, err
	}
	return &state, nil
}

func (s *Store) backfillProjectSyncMutationsTx(tx *sql.Tx, project string, source ...string) error {
	if err := s.backfillSessionSyncMutationsTx(tx, project, source...); err != nil {
		return err
	}
	if err := s.backfillObservationSyncMutationsTx(tx, project, source...); err != nil {
		return err
	}
	if err := s.backfillPromptSyncMutationsTx(tx, project, source...); err != nil {
		return err
	}
	if err := s.backfillSyncDeleteTombstonesTx(tx, project, source...); err != nil {
		return err
	}
	return s.backfillRelationSyncMutationsTx(tx, project, source...)
}

func backfillMutationSource(source []string) string {
	if len(source) == 0 || strings.TrimSpace(source[0]) == "" {
		return SyncSourceLocal
	}
	return strings.TrimSpace(source[0])
}

func syncDeleteTombstoneNeedsBackfill(alias string) string {
	// Restrict to the entities sync_mutations can journal ('observation',
	// 'session'). Project-level tombstones carry delete evidence only and have
	// no transportable delete mutation, so they must never look like missing
	// backfill work.
	return fmt.Sprintf(`%[1]s.active = 1 AND %[1]s.entity IN ('observation', 'session') AND %[1]s.last_remote_mutation_seq IS NULL AND NOT EXISTS (
		SELECT 1 FROM sync_mutations sm WHERE sm.target_key = ? AND sm.entity = %[1]s.entity
		AND sm.entity_key = %[1]s.entity_key AND sm.op = ? AND sm.source = ? AND sm.disposition IN ('pending', 'quarantined')
		AND sm.seq > %[1]s.last_mutation_seq
	)`, alias)
}

// recordSyncDeleteTombstoneTx preserves delete intent for entities whose local
// row is physically removed. Prompt tombstones predate this table and retain
// their own identity and stale-upsert semantics. Project tombstones (entity
// 'project', entity_key = normalized project name) record whole-project delete
// evidence; sync_mutations never journals 'project' rows, so backfill scans
// must keep skipping them (see syncDeleteTombstoneNeedsBackfill).
func (s *Store) recordSyncDeleteTombstoneTx(tx *sql.Tx, entity, entityKey, sessionID, project, deletedAt string) error {
	if entity != SyncEntitySession && entity != SyncEntityObservation && entity != SyncEntityProject {
		return fmt.Errorf("unsupported sync delete tombstone entity %q", entity)
	}
	entityKey = strings.TrimSpace(entityKey)
	if entityKey == "" {
		return fmt.Errorf("sync delete tombstone entity key is required")
	}
	var floor, history int64
	if err := tx.QueryRow(`SELECT COALESCE(last_mutation_seq, 0) FROM sync_delete_tombstones WHERE entity = ? AND entity_key = ?`, entity, entityKey).Scan(&floor); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := tx.QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND op = ?`, entity, entityKey, SyncOpDelete).Scan(&history); err != nil {
		return err
	}
	if history > floor {
		floor = history
	}
	project, _ = NormalizeProject(strings.TrimSpace(project))
	_, err := s.execHook(tx, `
		INSERT INTO sync_delete_tombstones (entity, entity_key, session_id, project, deleted_at, hard_delete, active, last_mutation_seq)
		VALUES (?, ?, ?, ?, ?, 1, 1, ?)
		ON CONFLICT(entity, entity_key) DO UPDATE SET
			session_id = excluded.session_id, project = excluded.project, deleted_at = excluded.deleted_at,
			hard_delete = excluded.hard_delete, active = 1,
			last_mutation_seq = MAX(sync_delete_tombstones.last_mutation_seq, excluded.last_mutation_seq),
			last_remote_mutation_seq = NULL`,
		entity, entityKey, nullableString(sessionID), project, deletedAt, floor,
	)
	if err != nil {
		return err
	}
	_, err = s.execHook(tx, `DELETE FROM sync_delete_tombstone_remote_floors WHERE entity = ? AND entity_key = ?`, entity, entityKey)
	return err
}

func (s *Store) clearSyncDeleteTombstoneForUpsertTx(tx *sql.Tx, entity, entityKey string) error {
	if entity != SyncEntitySession && entity != SyncEntityObservation {
		return nil
	}
	_, err := s.execHook(tx, `UPDATE sync_delete_tombstones SET active = 0 WHERE entity = ? AND entity_key = ?`, entity, entityKey)
	return err
}

func (s *Store) localUpsertBlockedByTombstoneTx(tx *sql.Tx, entity, entityKey, generation string) (bool, error) {
	var deletedAt string
	var hardDelete bool
	err := tx.QueryRow(`SELECT deleted_at, hard_delete FROM sync_delete_tombstones WHERE entity = ? AND entity_key = ?`, entity, entityKey).Scan(&deletedAt, &hardDelete)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || !hardDelete {
		return false, err
	}
	generation = normalizeComparableTimestamp(generation)
	deletedAt = normalizeComparableTimestamp(deletedAt)
	return generation != "" && deletedAt != "" && generation <= deletedAt, nil
}

// A local snapshot may restore a soft-deleted row only when its generation
// proves it is newer than the deletion. Cloud replication orders by sequence
// instead and does not use this timestamp admission rule.
func (s *Store) localObservationRestoreBlockedTx(tx *sql.Tx, syncID, generation string) (bool, error) {
	var deletedAt sql.NullString
	// Match the latest-row identity used by getObservationBySyncIDTx, including
	// legacy databases where sync_id is indexed but not unique.
	err := tx.QueryRow(`SELECT deleted_at FROM observations WHERE sync_id = ? ORDER BY id DESC LIMIT 1`, syncID).Scan(&deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !deletedAt.Valid {
		return false, nil
	}
	generation = normalizeComparableTimestamp(generation)
	deletion := normalizeComparableTimestamp(deletedAt.String)
	return generation == "" || deletion == "" || generation <= deletion, nil
}

func (s *Store) cloudUpsertBlockedByTombstoneTx(tx *sql.Tx, targetKey, entity, entityKey string, seq int64) (bool, error) {
	if targetKey == DefaultSyncTargetKey {
		var active int
		var floor sql.NullInt64
		err := tx.QueryRow(`SELECT active, last_remote_mutation_seq FROM sync_delete_tombstones WHERE entity = ? AND entity_key = ?`, entity, entityKey).Scan(&active, &floor)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if floor.Valid {
			return seq <= floor.Int64, nil
		}
		return active == 1, nil
	}
	var active int
	err := tx.QueryRow(`SELECT active FROM sync_delete_tombstones WHERE entity = ? AND entity_key = ?`, entity, entityKey).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var floor int64
	err = tx.QueryRow(`SELECT last_mutation_seq FROM sync_delete_tombstone_remote_floors WHERE target_key = ? AND entity = ? AND entity_key = ?`, targetKey, entity, entityKey).Scan(&floor)
	if err == nil {
		return seq <= floor, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	var hasTargetFloor bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sync_delete_tombstone_remote_floors WHERE entity = ? AND entity_key = ?)`, entity, entityKey).Scan(&hasTargetFloor); err != nil {
		return false, err
	}
	if hasTargetFloor {
		return false, nil
	}
	return active == 1, nil
}

func (s *Store) recordCloudDeleteTombstoneTx(tx *sql.Tx, targetKey, entity, entityKey, sessionID, project string, deletedAt *string, hardDelete bool, seq int64) error {
	project, _ = NormalizeProject(strings.TrimSpace(project))
	deleted := Now()
	if deletedAt != nil && strings.TrimSpace(*deletedAt) != "" {
		deleted = *deletedAt
	}
	_, err := s.execHook(tx, `
		INSERT INTO sync_delete_tombstones (entity, entity_key, session_id, project, deleted_at, hard_delete, active)
		VALUES (?, ?, ?, ?, ?, ?, 1)
		ON CONFLICT(entity, entity_key) DO UPDATE SET
			session_id = excluded.session_id, project = excluded.project, deleted_at = excluded.deleted_at,
			hard_delete = excluded.hard_delete, active = 1`,
		entity, entityKey, nullableString(sessionID), project, deleted, hardDelete,
	)
	if err != nil {
		return err
	}
	if targetKey == DefaultSyncTargetKey {
		_, err = s.execHook(tx, `UPDATE sync_delete_tombstones SET last_remote_mutation_seq = CASE WHEN last_remote_mutation_seq IS NULL OR ? > last_remote_mutation_seq THEN ? ELSE last_remote_mutation_seq END WHERE entity = ? AND entity_key = ?`, seq, seq, entity, entityKey)
		return err
	}
	_, err = s.execHook(tx, `
		INSERT INTO sync_delete_tombstone_remote_floors (target_key, entity, entity_key, last_mutation_seq)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(target_key, entity, entity_key) DO UPDATE SET
			last_mutation_seq = MAX(sync_delete_tombstone_remote_floors.last_mutation_seq, excluded.last_mutation_seq)`,
		targetKey, entity, entityKey, seq,
	)
	return err
}

func promptInboxDeletedTx(tx *sql.Tx, sessionID, inboxID string) (bool, error) {
	var exists bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM prompt_tombstones WHERE session_id = ? AND source_inbox_id = ?)`, sessionID, inboxID).Scan(&exists)
	return exists, err
}

// recordLocalPromptTombstoneTx preserves only a verified original live marker.
// Existing tombstones are never promoted, even when their ordinary identity matches.
func (s *Store) recordLocalPromptTombstoneTx(tx *sql.Tx, id int64, syncID, sessionID string, project *string, inboxID, deletedAt string) error {
	var existing, count int
	if syncID != "" {
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM prompt_tombstones WHERE sync_id=?)`, syncID).Scan(&existing); err != nil {
			return err
		}
		if err := tx.QueryRow(`SELECT COUNT(*) FROM user_prompts WHERE sync_id=?`, syncID).Scan(&count); err != nil {
			return err
		}
	}
	var originalSession, originalInbox, originalProject sql.NullString
	if err := tx.QueryRow(`SELECT local_creation_session_id, local_creation_inbox_id, local_creation_project FROM user_prompts WHERE id=?`, id).
		Scan(&originalSession, &originalInbox, &originalProject); err != nil {
		return err
	}
	if err := s.recordPromptTombstoneTx(tx, syncID, sessionID, project, inboxID, deletedAt); err != nil {
		return err
	}
	if existing != 0 || count != 1 || originalSession.String == "" || originalInbox.String == "" || originalProject.String == "" ||
		originalSession.String != sessionID || originalInbox.String != inboxID || originalProject.String != derefString(project) {
		return nil
	}
	_, err := s.execHook(tx, `UPDATE prompt_tombstones SET local_creation_session_id=?, local_creation_inbox_id=?, local_creation_project=?
		WHERE sync_id=? AND local_creation_session_id IS NULL AND local_creation_inbox_id IS NULL AND local_creation_project IS NULL`,
		originalSession.String, originalInbox.String, originalProject.String, syncID)
	return err
}

func (s *Store) recordPromptTombstoneTx(tx *sql.Tx, syncID, sessionID string, project *string, inboxID, deletedAt string) error {
	if project != nil {
		normalized, _ := NormalizeProject(strings.TrimSpace(*project))
		project = nullableString(normalized)
	}
	var existingSession, existingInbox, existingProject string
	err := tx.QueryRow(`SELECT ifnull(session_id, ''), ifnull(source_inbox_id, ''), ifnull(project, '') FROM prompt_tombstones WHERE sync_id = ?`, syncID).Scan(&existingSession, &existingInbox, &existingProject)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && ((sessionID != "" && existingSession != "" && sessionID != existingSession) || (inboxID != "" && existingInbox != "" && inboxID != existingInbox) || (project != nil && existingProject != "" && *project != existingProject)) {
		return fmt.Errorf("%w: prompt tombstone %q conflicts with established identity", ErrPulledPromptIdentityInvalid, syncID)
	}
	_, err = s.execHook(tx,
		`INSERT INTO prompt_tombstones (sync_id, session_id, project, source_inbox_id, deleted_at)
         VALUES (?, ?, ?, ?, ?)
         ON CONFLICT(sync_id) DO UPDATE SET session_id = COALESCE(NULLIF(excluded.session_id, ''), prompt_tombstones.session_id),
             project = COALESCE(excluded.project, prompt_tombstones.project), source_inbox_id = COALESCE(excluded.source_inbox_id, prompt_tombstones.source_inbox_id),
             deleted_at = excluded.deleted_at`,
		syncID, sessionID, project, nullableString(inboxID), deletedAt,
	)
	return err
}

// enqueueRescuedProjectMutationsTx journals the rescued rows. sessionIDs covers
// the explicitly requested sessions plus every dependent parent session, so a
// rescued observation is never pushed ahead of the session that now owns it.
func (s *Store) enqueueRescuedProjectMutationsTx(tx *sql.Tx, target string, sessionIDs []string, modeStamped map[string]bool, p ProjectRescueParams) (bool, error) {
	journaled := false
	for _, id := range sessionIDs {
		var payload syncSessionPayload
		err := tx.QueryRow(`SELECT id, ifnull(project, ''), ifnull(ownership_mode, ''), directory, started_at, ended_at, summary FROM sessions WHERE id = ?`, id).
			Scan(&payload.ID, &payload.Project, &payload.OwnershipMode, &payload.Directory, &payload.StartedAt, &payload.EndedAt, &payload.Summary)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		payload.Project, _ = NormalizeProject(strings.TrimSpace(payload.Project))
		if payload.Project != target {
			continue
		}
		if modeStamped[id] {
			refreshed, err := s.refreshPendingLocalSessionMutationTx(tx, payload)
			if err != nil {
				return false, err
			}
			journaled = journaled || refreshed
		}
		canonical, err := s.enqueueMissingLocalMutationTx(tx, SyncEntitySession, payload.ID, payload)
		if err != nil {
			return false, err
		}
		journaled = journaled || canonical
	}
	for _, id := range p.ObservationIDs {
		var payload syncObservationPayload
		err := tx.QueryRow(`SELECT sync_id, session_id, type, title, content, tool_name, project, scope, org, topic_key, revision_count, duplicate_count, last_seen_at, created_at, updated_at, deleted_at FROM observations WHERE id = ? AND project = ?`, id, target).
			Scan(&payload.SyncID, &payload.SessionID, &payload.Type, &payload.Title, &payload.Content, &payload.ToolName, &payload.Project, &payload.Scope, &payload.Org, &payload.TopicKey, &payload.RevisionCount, &payload.DuplicateCount, &payload.LastSeenAt, &payload.CreatedAt, &payload.UpdatedAt, &payload.DeletedAt)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		op := SyncOpUpsert
		if payload.DeletedAt != nil {
			op = SyncOpDelete
			payload.Deleted = true
		}
		canonical, err := s.enqueueMissingLocalMutationTx(tx, SyncEntityObservation, payload.SyncID, payload, op)
		if err != nil {
			return false, err
		}
		journaled = journaled || canonical
	}
	for _, id := range p.PromptIDs {
		var payload syncPromptPayload
		err := tx.QueryRow(`SELECT sync_id, session_id, content, project, created_at, ifnull(source_inbox_id, '') FROM user_prompts WHERE id = ? AND project = ?`, id, target).
			Scan(&payload.SyncID, &payload.SessionID, &payload.Content, &payload.Project, &payload.CreatedAt, &payload.SourceInboxID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		canonical, err := s.enqueueMissingLocalMutationTx(tx, SyncEntityPrompt, payload.SyncID, payload)
		if err != nil {
			return false, err
		}
		journaled = journaled || canonical
	}
	return journaled, nil
}

func (s *Store) refreshPendingLocalSessionMutationTx(tx *sql.Tx, payload syncSessionPayload) (bool, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return false, err
	}
	res, err := s.execHook(tx, `UPDATE sync_mutations SET project = ?, payload = ?
		WHERE target_key = ? AND entity = ? AND entity_key = ? AND op = ? AND source = ? AND acked_at IS NULL`,
		payload.Project, string(encoded), DefaultSyncTargetKey, SyncEntitySession, payload.ID, SyncOpUpsert, SyncSourceLocal,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) enqueueMissingLocalMutationTx(tx *sql.Tx, entity, entityKey string, payload any, ops ...string) (bool, error) {
	project, _ := NormalizeProject(strings.TrimSpace(extractProjectFromPayload(payload)))
	// A blank-owned payload has no project identity to reconcile against, so it
	// must never reach the journal — pushing it would recreate the unowned rows
	// this rescue exists to repair.
	if project == "" {
		return false, ErrProjectRequired
	}
	op := SyncOpUpsert
	if len(ops) > 0 {
		op = ops[0]
	}
	var canonical bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sync_mutations WHERE target_key = ? AND entity = ? AND entity_key = ? AND op = ? AND source = ? AND project = ? AND acked_at IS NULL AND json_extract(payload, '$.project') = ?)`, DefaultSyncTargetKey, entity, entityKey, op, SyncSourceLocal, project, project).Scan(&canonical); err != nil {
		return false, err
	}
	if canonical {
		return true, nil
	}
	enrolled, err := isProjectEnrolledTx(tx, project)
	if err != nil {
		return false, err
	}
	if !enrolled {
		return false, nil
	}
	if err := s.enqueueSyncMutationTx(tx, entity, entityKey, op, payload); err != nil {
		return false, err
	}
	return true, nil
}

// projectNeedsBackfill returns true when a project has any backfillable source
// row missing its corresponding sync_mutation row. It runs lightweight COUNT
// queries — no cursor is held open. The predicates mirror the six backfill
// sources: sessions, live/deleted observations, live/tombstoned prompts, and
// eligible relations.
func (s *Store) projectNeedsBackfill(project string) (bool, error) {
	type countQuery struct {
		q    string
		args []any
	}
	queries := []countQuery{
		{
			// Blank source identities can never be enqueued (enqueueSyncMutationTx
			// rejects them), so counting them here would make every open of an
			// affected store run a backfill transaction that can only fail or
			// no-op. The predicate must stay identical to the one in
			// backfillSessionSyncMutationsTx and to isBlankSessionID.
			q: `SELECT COUNT(*) FROM sessions
			    WHERE project = ?
			      AND ` + sqlSessionIDNotBlank("id") + `
			      AND (trim(sessions.directory, ?) != '' OR sessions.ownership_mode = 'project_owned')
			      AND NOT EXISTS (
			        SELECT 1 FROM sync_mutations sm
			        WHERE sm.target_key = ? AND sm.entity = ? AND sm.entity_key = sessions.id AND sm.source = ? AND sm.disposition IN ('pending', 'quarantined')
			      )`,
			args: []any{project, sqlWhitespaceTrimSet, sqlWhitespaceTrimSet, DefaultSyncTargetKey, SyncEntitySession, SyncSourceLocal},
		},
		{
			q: `SELECT COUNT(*) FROM observations o
			    LEFT JOIN sessions s ON s.id = o.session_id
			    WHERE (ifnull(o.project,'') = ? OR (ifnull(o.project,'') = '' AND ifnull(s.project,'') = ?))
			      AND o.deleted_at IS NULL
			      AND NOT EXISTS (
			        SELECT 1 FROM sync_mutations sm
			        WHERE sm.target_key = ? AND sm.entity = ? AND sm.entity_key = o.sync_id AND sm.source = ? AND sm.disposition IN ('pending', 'quarantined')
			      )`,
			args: []any{project, project, DefaultSyncTargetKey, SyncEntityObservation, SyncSourceLocal},
		},
		{
			q: `SELECT COUNT(*) FROM observations o
			    LEFT JOIN sessions s ON s.id = o.session_id
			    WHERE (ifnull(o.project,'') = ? OR (ifnull(o.project,'') = '' AND ifnull(s.project,'') = ?))
			      AND o.deleted_at IS NOT NULL
			      AND NOT EXISTS (
			        SELECT 1 FROM sync_mutations sm
			        WHERE sm.target_key = ? AND sm.entity = ? AND sm.entity_key = o.sync_id AND sm.op = ? AND sm.source = ? AND sm.disposition IN ('pending', 'quarantined')
			      )`,
			args: []any{project, project, DefaultSyncTargetKey, SyncEntityObservation, SyncOpDelete, SyncSourceLocal},
		},
		{
			q: `SELECT COUNT(*) FROM sync_delete_tombstones tombstone
			    WHERE tombstone.project = ? AND ` + syncDeleteTombstoneNeedsBackfill("tombstone"),
			args: []any{project, DefaultSyncTargetKey, SyncOpDelete, SyncSourceLocal},
		},
		{
			q: `SELECT COUNT(*) FROM user_prompts p
			    LEFT JOIN sessions s ON s.id = p.session_id
			    WHERE (ifnull(p.project,'') = ? OR (ifnull(p.project,'') = '' AND ifnull(s.project,'') = ?))
			      AND NOT EXISTS (
			        SELECT 1 FROM sync_mutations sm
			        WHERE sm.target_key = ? AND sm.entity = ? AND sm.entity_key = p.sync_id AND sm.source = ? AND sm.disposition IN ('pending', 'quarantined')
			      )`,
			args: []any{project, project, DefaultSyncTargetKey, SyncEntityPrompt, SyncSourceLocal},
		},
		{
			q: `SELECT COUNT(*) FROM prompt_tombstones p
			    LEFT JOIN sessions s ON s.id = p.session_id
			    WHERE (ifnull(p.project,'') = ? OR (ifnull(p.project,'') = '' AND ifnull(s.project,'') = ?))
			      AND NOT EXISTS (
			        SELECT 1 FROM sync_mutations sm
			        WHERE sm.target_key = ? AND sm.entity = ? AND sm.entity_key = p.sync_id AND sm.source = ? AND sm.op = ? AND sm.disposition IN ('pending', 'quarantined')
			      )`,
			args: []any{project, project, DefaultSyncTargetKey, SyncEntityPrompt, SyncSourceLocal, SyncOpDelete},
		},
		{
			// Count only fully-judged relations (not orphaned, not pending, with
			// marked_by_actor/kind populated) whose source and target observations
			// are locally available and that have no local upsert sync_mutations row.
			// Mirrors the SELECT in backfillRelationSyncMutationsTx exactly — any
			// divergence causes the fast-path skip to desync from the write path.
			// Pending/unmarked rows lack marked_by_* and would be rejected by cloud
			// validation (HTTP 400), so we exclude them from both the count and the
			// backfill to avoid polluting the sync journal with undeliverable mutations.
			q: `SELECT COUNT(*)
			    FROM memory_relations r
			    JOIN observations src ON src.sync_id = r.source_id AND src.deleted_at IS NULL
			    JOIN observations tgt ON tgt.sync_id = r.target_id AND tgt.deleted_at IS NULL
			    LEFT JOIN sessions src_s ON src_s.id = src.session_id
			    WHERE r.judgment_status NOT IN (?, ?)
			      AND ifnull(r.marked_by_actor, '') != ''
			      AND ifnull(r.marked_by_kind, '') != ''
			      AND coalesce(nullif(src.project, ''), src_s.project, '') = ?
			      AND NOT EXISTS (
			        SELECT 1 FROM sync_mutations sm
			        WHERE sm.target_key = ? AND sm.entity = ? AND sm.entity_key = r.sync_id AND sm.source = ? AND sm.disposition IN ('pending', 'quarantined')
			      )`,
			args: []any{JudgmentStatusOrphaned, JudgmentStatusPending, project, DefaultSyncTargetKey, SyncEntityRelation, SyncSourceLocal},
		},
	}
	for _, cq := range queries {
		var n int
		if err := s.db.QueryRow(cq.q, cq.args...).Scan(&n); err != nil {
			return false, err
		}
		if n > 0 {
			return true, nil
		}
	}
	return false, nil
}

// enrolledProjectsNeedingBackfill discovers all enrolled projects with at least
// one journal row missing from the corresponding backfill SELECT. Keeping this
// as one set-based query avoids running the detector once per enrolled project;
// the actual backfill remains per-project and transactional.
func (s *Store) enrolledProjectsNeedingBackfill() ([]string, error) {
	rows, err := s.db.Query(`
		SELECT ep.project
		FROM sync_enrolled_projects ep
		JOIN (
			SELECT x.project
			FROM sessions x
			WHERE trim(x.id, ?) != ''
			  AND (trim(x.directory, ?) != '' OR x.ownership_mode = 'project_owned')
			  AND NOT EXISTS (SELECT 1 FROM sync_mutations sm WHERE sm.target_key = ? AND sm.entity = ? AND sm.entity_key = x.id AND sm.source = ? AND sm.disposition IN ('pending', 'quarantined'))
			UNION
			SELECT coalesce(nullif(x.project, ''), ifnull(xs.project, ''))
			FROM observations x LEFT JOIN sessions xs ON xs.id = x.session_id
			WHERE x.deleted_at IS NULL
			  AND NOT EXISTS (SELECT 1 FROM sync_mutations sm WHERE sm.target_key = ? AND sm.entity = ? AND sm.entity_key = x.sync_id AND sm.source = ? AND sm.disposition IN ('pending', 'quarantined'))
			UNION
			SELECT coalesce(nullif(x.project, ''), ifnull(xs.project, ''))
			FROM observations x LEFT JOIN sessions xs ON xs.id = x.session_id
			WHERE x.deleted_at IS NOT NULL
			  AND NOT EXISTS (SELECT 1 FROM sync_mutations sm WHERE sm.target_key = ? AND sm.entity = ? AND sm.entity_key = x.sync_id AND sm.op = ? AND sm.source = ? AND sm.disposition IN ('pending', 'quarantined'))
			UNION
			SELECT coalesce(nullif(x.project, ''), ifnull(xs.project, ''))
			FROM user_prompts x LEFT JOIN sessions xs ON xs.id = x.session_id
			WHERE NOT EXISTS (SELECT 1 FROM sync_mutations sm WHERE sm.target_key = ? AND sm.entity = ? AND sm.entity_key = x.sync_id AND sm.source = ? AND sm.disposition IN ('pending', 'quarantined'))
			UNION
			SELECT coalesce(nullif(x.project, ''), ifnull(xs.project, ''))
			FROM prompt_tombstones x LEFT JOIN sessions xs ON xs.id = x.session_id
			WHERE NOT EXISTS (SELECT 1 FROM sync_mutations sm WHERE sm.target_key = ? AND sm.entity = ? AND sm.entity_key = x.sync_id AND sm.source = ? AND sm.op = ? AND sm.disposition IN ('pending', 'quarantined'))
			UNION
			SELECT x.project
			FROM sync_delete_tombstones x
			WHERE `+syncDeleteTombstoneNeedsBackfill("x")+`
			UNION
			SELECT coalesce(nullif(src.project, ''), src_s.project, '')
			FROM memory_relations r
			JOIN observations src ON src.sync_id = r.source_id AND src.deleted_at IS NULL
			JOIN observations tgt ON tgt.sync_id = r.target_id AND tgt.deleted_at IS NULL
			LEFT JOIN sessions src_s ON src_s.id = src.session_id
			WHERE r.judgment_status NOT IN (?, ?)
			  AND ifnull(r.marked_by_actor, '') != ''
			  AND ifnull(r.marked_by_kind, '') != ''
			  AND NOT EXISTS (SELECT 1 FROM sync_mutations sm WHERE sm.target_key = ? AND sm.entity = ? AND sm.entity_key = r.sync_id AND sm.source = ? AND sm.disposition IN ('pending', 'quarantined'))
		) candidates ON candidates.project = ep.project
		ORDER BY ep.project ASC`,
		sqlWhitespaceTrimSet, sqlWhitespaceTrimSet, DefaultSyncTargetKey, SyncEntitySession, SyncSourceLocal,
		DefaultSyncTargetKey, SyncEntityObservation, SyncSourceLocal,
		DefaultSyncTargetKey, SyncEntityObservation, SyncOpDelete, SyncSourceLocal,
		DefaultSyncTargetKey, SyncEntityPrompt, SyncSourceLocal,
		DefaultSyncTargetKey, SyncEntityPrompt, SyncSourceLocal, SyncOpDelete,
		DefaultSyncTargetKey, SyncOpDelete, SyncSourceLocal,
		JudgmentStatusOrphaned, JudgmentStatusPending, DefaultSyncTargetKey, SyncEntityRelation, SyncSourceLocal,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var projects []string
	for rows.Next() {
		var project string
		if err := rows.Scan(&project); err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return projects, nil
}

// EnsureEnrolledProjectSyncMutations repairs legacy enrolled-project journal
// entries before a sync operation reads them. A successful repair is memoized
// for this Store's lifetime; failures are returned to callers and retried by a
// later synchronization attempt.
func (s *Store) EnsureEnrolledProjectSyncMutations(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.repairMu.Lock()
	if s.repairDone {
		s.repairMu.Unlock()
		return nil
	}
	if inFlight := s.repairInFlight; inFlight != nil {
		s.repairMu.Unlock()
		select {
		case <-inFlight.done:
			return inFlight.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	inFlight := &enrolledProjectRepair{done: make(chan struct{})}
	s.repairInFlight = inFlight
	s.repairMu.Unlock()

	var err error
	if s.repairOperation != nil {
		err = s.repairOperation()
	} else {
		err = s.repairEnrolledProjectSyncMutations(ctx)
	}

	s.repairMu.Lock()
	inFlight.err = err
	if err == nil {
		s.repairDone = true
	}
	s.repairInFlight = nil
	close(inFlight.done)
	s.repairMu.Unlock()
	return err
}

func (s *Store) repairEnrolledProjectSyncMutations(contexts ...context.Context) error {
	ctx := context.Background()
	if len(contexts) > 0 {
		ctx = contexts[0]
	}
	return s.repairEnrolledProjectSyncMutationsContext(ctx)
}

func (s *Store) backfillSessionSyncMutationsTx(tx *sql.Tx, project string, source ...string) error {
	return s.backfillSessionSyncMutationsBatchTx(tx, project, nil, source...)
}

func (s *Store) backfillSessionSyncMutationsBatchTx(tx *sql.Tx, project string, batch *repairBatch, source ...string) error {
	mutationSource := backfillMutationSource(source)
	// Blank source identities are skipped, not enqueued: enqueueSyncMutationTx
	// rejects them and a single corrupt row would otherwise roll back the whole
	// backfill transaction. The predicate must stay identical to the COUNT in
	// projectNeedsBackfill and to isBlankSessionID.
	rows, err := s.queryItHook(tx, `
		SELECT id, project, ifnull(ownership_mode, ''), directory, started_at, ended_at, summary
		FROM sessions
		WHERE project = ?
		  AND `+sqlSessionIDNotBlank("id")+`
		  AND (trim(sessions.directory, ?) != '' OR sessions.ownership_mode = 'project_owned')
		  AND NOT EXISTS (
			SELECT 1
			FROM sync_mutations sm
			WHERE sm.target_key = ?
			  AND sm.entity = ?
			  AND sm.entity_key = sessions.id
			  AND sm.source = ?
			  AND sm.disposition IN ('pending', 'quarantined')
		  )
		`+batch.page("sessions", "id", " ORDER BY started_at ASC, id ASC"),
		append([]any{project, sqlWhitespaceTrimSet, sqlWhitespaceTrimSet, DefaultSyncTargetKey, SyncEntitySession, mutationSource}, batch.args("sessions")...)...,
	)
	if err != nil {
		return err
	}

	// Phase 1: collect all missing sessions into memory before any INSERT.
	// Keeping the cursor open while inserting into sync_mutations causes SQLite
	// to re-evaluate the NOT EXISTS subquery against the in-progress write set,
	// which can produce an O(N*M) busy loop on large stores.
	var pending []syncSessionPayload
	for rows.Next() {
		var payload syncSessionPayload
		if err := rows.Scan(&payload.ID, &payload.Project, &payload.OwnershipMode, &payload.Directory, &payload.StartedAt, &payload.EndedAt, &payload.Summary); err != nil {
			return closeRowsWithError(rows, err)
		}
		pending = append(pending, payload)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	// Phase 2: insert now that the read cursor is closed.
	for _, payload := range pending {
		if err := s.enqueueSyncMutationWithSourceTx(tx, SyncEntitySession, payload.ID, SyncOpUpsert, payload, mutationSource); err != nil {
			return err
		}
		batch.record("sessions", payload.ID)
	}
	return nil
}

func (s *Store) backfillObservationSyncMutationsTx(tx *sql.Tx, project string, source ...string) error {
	return s.backfillObservationSyncMutationsBatchTx(tx, project, nil, source...)
}

func (s *Store) backfillObservationSyncMutationsBatchTx(tx *sql.Tx, project string, batch *repairBatch, source ...string) error {
	mutationSource := backfillMutationSource(source)
	// ── Live observations ─────────────────────────────────────────────────────
	rows, err := s.queryItHook(tx, `
		SELECT o.sync_id, o.session_id, o.type, o.title, o.content, o.tool_name, o.project, o.scope, o.topic_key,
		       o.revision_count, o.duplicate_count, o.last_seen_at, o.created_at, o.updated_at
		FROM observations o
		LEFT JOIN sessions s ON s.id = o.session_id
		WHERE (
			ifnull(o.project, '') = ?
			OR (ifnull(o.project, '') = '' AND ifnull(s.project, '') = ?)
		)
		  AND deleted_at IS NULL
		  AND NOT EXISTS (
			SELECT 1
			FROM sync_mutations sm
			WHERE sm.target_key = ?
			  AND sm.entity = ?
			  AND sm.entity_key = o.sync_id
			  AND sm.source = ?
			  AND sm.disposition IN ('pending', 'quarantined')
		  )
		`+batch.page("observations", "o.sync_id", " ORDER BY o.id ASC"),
		append([]any{project, project, DefaultSyncTargetKey, SyncEntityObservation, mutationSource}, batch.args("observations")...)...,
	)
	if err != nil {
		return err
	}

	// Phase 1: collect live observations before any INSERT.
	var pending []syncObservationPayload
	for rows.Next() {
		var payload syncObservationPayload
		if err := rows.Scan(
			&payload.SyncID,
			&payload.SessionID,
			&payload.Type,
			&payload.Title,
			&payload.Content,
			&payload.ToolName,
			&payload.Project,
			&payload.Scope,
			&payload.TopicKey,
			&payload.RevisionCount,
			&payload.DuplicateCount,
			&payload.LastSeenAt,
			&payload.CreatedAt,
			&payload.UpdatedAt,
		); err != nil {
			return closeRowsWithError(rows, err)
		}
		pending = append(pending, payload)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	// Phase 2: insert live observation mutations.
	for _, payload := range pending {
		if err := s.enqueueSyncMutationWithSourceTx(tx, SyncEntityObservation, payload.SyncID, SyncOpUpsert, payload, mutationSource); err != nil {
			return err
		}
		batch.record("observations", payload.SyncID)
	}

	// ── Deleted observations ──────────────────────────────────────────────────
	deletedRows, err := s.queryItHook(tx, `
		SELECT o.sync_id, o.session_id, o.project, o.deleted_at
		FROM observations o
		LEFT JOIN sessions s ON s.id = o.session_id
		WHERE (
			ifnull(o.project, '') = ?
			OR (ifnull(o.project, '') = '' AND ifnull(s.project, '') = ?)
		)
		  AND o.deleted_at IS NOT NULL
		  AND NOT EXISTS (
			SELECT 1
			FROM sync_mutations sm
			WHERE sm.target_key = ?
			  AND sm.entity = ?
			  AND sm.entity_key = o.sync_id
			  AND sm.op = ?
			  AND sm.source = ?
			  AND sm.disposition IN ('pending', 'quarantined')
		  )
		`+batch.page("deleted-observations", "o.sync_id", " ORDER BY o.id ASC"),
		append([]any{project, project, DefaultSyncTargetKey, SyncEntityObservation, SyncOpDelete, mutationSource}, batch.args("deleted-observations")...)...,
	)
	if err != nil {
		return err
	}

	// Phase 1: collect deleted observations before any INSERT.
	var deletedPending []syncObservationPayload
	for deletedRows.Next() {
		var payload syncObservationPayload
		if err := deletedRows.Scan(&payload.SyncID, &payload.SessionID, &payload.Project, &payload.DeletedAt); err != nil {
			return closeRowsWithError(deletedRows, err)
		}
		payload.Deleted = true
		payload.HardDelete = false
		deletedPending = append(deletedPending, payload)
	}
	if err := deletedRows.Close(); err != nil {
		return err
	}
	if err := deletedRows.Err(); err != nil {
		return err
	}

	// Phase 2: insert deleted observation mutations.
	for _, payload := range deletedPending {
		if err := s.enqueueSyncMutationWithSourceTx(tx, SyncEntityObservation, payload.SyncID, SyncOpDelete, payload, mutationSource); err != nil {
			return err
		}
		batch.record("deleted-observations", payload.SyncID)
	}
	return nil
}

func (s *Store) backfillSyncDeleteTombstonesTx(tx *sql.Tx, project string, source ...string) error {
	return s.backfillSyncDeleteTombstonesBatchTx(tx, project, nil, source...)
}

func (s *Store) backfillSyncDeleteTombstonesBatchTx(tx *sql.Tx, project string, batch *repairBatch, source ...string) error {
	mutationSource := backfillMutationSource(source)
	rows, err := s.queryItHook(tx, `
		SELECT entity, entity_key, ifnull(session_id, ''), project, deleted_at, hard_delete
		FROM sync_delete_tombstones tombstone
		WHERE project = ? AND `+syncDeleteTombstoneNeedsBackfill("tombstone")+`
		`+batch.page("tombstones", "entity || ':' || entity_key", " ORDER BY CASE entity WHEN 'observation' THEN 0 WHEN 'session' THEN 1 ELSE 2 END, deleted_at ASC, entity_key ASC"),
		append([]any{project, DefaultSyncTargetKey, SyncOpDelete, mutationSource}, batch.args("tombstones")...)...,
	)
	if err != nil {
		return err
	}
	type tombstone struct {
		entity, entityKey, sessionID, project, deletedAt string
		hardDelete                                       bool
	}
	var pending []tombstone
	for rows.Next() {
		var item tombstone
		if err := rows.Scan(&item.entity, &item.entityKey, &item.sessionID, &item.project, &item.deletedAt, &item.hardDelete); err != nil {
			return closeRowsWithError(rows, err)
		}
		pending = append(pending, item)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range pending {
		batch.record("tombstones", item.entity+":"+item.entityKey)
		switch item.entity {
		case SyncEntityObservation:
			payload := syncObservationPayload{
				SyncID:     item.entityKey,
				SessionID:  item.sessionID,
				Project:    nullableString(item.project),
				Deleted:    true,
				DeletedAt:  &item.deletedAt,
				HardDelete: item.hardDelete,
			}
			if err := s.enqueueSyncMutationWithSourceTx(tx, item.entity, item.entityKey, SyncOpDelete, payload, mutationSource); err != nil {
				return err
			}
		case SyncEntitySession:
			payload := syncSessionPayload{
				ID:         item.entityKey,
				Project:    item.project,
				Deleted:    true,
				DeletedAt:  &item.deletedAt,
				HardDelete: item.hardDelete,
			}
			if err := s.enqueueSyncMutationWithSourceTx(tx, item.entity, item.entityKey, SyncOpDelete, payload, mutationSource); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported sync delete tombstone entity %q", item.entity)
		}
	}
	return nil
}

func (s *Store) backfillPromptSyncMutationsTx(tx *sql.Tx, project string, source ...string) error {
	return s.backfillPromptSyncMutationsBatchTx(tx, project, nil, source...)
}

func (s *Store) backfillPromptSyncMutationsBatchTx(tx *sql.Tx, project string, batch *repairBatch, source ...string) error {
	mutationSource := backfillMutationSource(source)
	// ── Live prompts ──────────────────────────────────────────────────────────
	rows, err := s.queryItHook(tx, `
		SELECT p.sync_id, p.session_id, p.content, p.project, p.created_at, ifnull(p.source_inbox_id, '')
		FROM user_prompts p
		LEFT JOIN sessions s ON s.id = p.session_id
		WHERE (
			ifnull(p.project, '') = ?
			OR (ifnull(p.project, '') = '' AND ifnull(s.project, '') = ?)
		)
		  AND NOT EXISTS (
			SELECT 1
			FROM sync_mutations sm
			WHERE sm.target_key = ?
			  AND sm.entity = ?
			  AND sm.entity_key = p.sync_id
			  AND sm.source = ?
			  AND sm.disposition IN ('pending', 'quarantined')
		  )
		`+batch.page("prompts", "p.sync_id", " ORDER BY p.id ASC"),
		append([]any{project, project, DefaultSyncTargetKey, SyncEntityPrompt, mutationSource}, batch.args("prompts")...)...,
	)
	if err != nil {
		return err
	}

	// Phase 1: collect live prompts before any INSERT.
	var pending []syncPromptPayload
	for rows.Next() {
		var payload syncPromptPayload
		if err := rows.Scan(&payload.SyncID, &payload.SessionID, &payload.Content, &payload.Project, &payload.CreatedAt, &payload.SourceInboxID); err != nil {
			return closeRowsWithError(rows, err)
		}
		pending = append(pending, payload)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	// Phase 2: insert live prompt mutations.
	for _, payload := range pending {
		if err := s.enqueueSyncMutationWithSourceTx(tx, SyncEntityPrompt, payload.SyncID, SyncOpUpsert, payload, mutationSource); err != nil {
			return err
		}
		batch.record("prompts", payload.SyncID)
	}

	// ── Tombstoned prompts ────────────────────────────────────────────────────
	tombstoneRows, err := s.queryItHook(tx, `
		SELECT prompt_tombstones.sync_id, prompt_tombstones.session_id, prompt_tombstones.project, prompt_tombstones.deleted_at, ifnull(prompt_tombstones.source_inbox_id, '')
		FROM prompt_tombstones
		LEFT JOIN sessions s ON s.id = prompt_tombstones.session_id
		WHERE (
			ifnull(prompt_tombstones.project, '') = ?
			OR (ifnull(prompt_tombstones.project, '') = '' AND ifnull(s.project, '') = ?)
		)
		  AND NOT EXISTS (
			SELECT 1
			FROM sync_mutations sm
			WHERE sm.target_key = ?
			  AND sm.entity = ?
			  AND sm.entity_key = prompt_tombstones.sync_id
			  AND sm.source = ?
			  AND sm.op = ?
			  AND sm.disposition IN ('pending', 'quarantined')
		  )
		`+batch.page("prompt-tombstones", "prompt_tombstones.sync_id", " ORDER BY deleted_at ASC"),
		append([]any{project, project, DefaultSyncTargetKey, SyncEntityPrompt, mutationSource, SyncOpDelete}, batch.args("prompt-tombstones")...)...,
	)
	if err != nil {
		return err
	}

	// Phase 1: collect tombstones before any INSERT.
	var tombstonePending []syncPromptPayload
	for tombstoneRows.Next() {
		var payload syncPromptPayload
		if err := tombstoneRows.Scan(&payload.SyncID, &payload.SessionID, &payload.Project, &payload.DeletedAt, &payload.SourceInboxID); err != nil {
			return closeRowsWithError(tombstoneRows, err)
		}
		payload.Deleted = true
		payload.HardDelete = true
		tombstonePending = append(tombstonePending, payload)
	}
	if err := tombstoneRows.Close(); err != nil {
		return err
	}
	if err := tombstoneRows.Err(); err != nil {
		return err
	}

	// Phase 2: insert tombstone mutations.
	for _, payload := range tombstonePending {
		if err := s.enqueueSyncMutationWithSourceTx(tx, SyncEntityPrompt, payload.SyncID, SyncOpDelete, payload, mutationSource); err != nil {
			return err
		}
		batch.record("prompt-tombstones", payload.SyncID)
	}
	return nil
}

// backfillRelationSyncMutationsTx creates sync_mutations rows for non-orphaned
// relations that have no corresponding local sync_mutations row.
//
// This fills the cloud-journal gap described in issue #496: a relation can exist
// in memory_relations with no sync_mutations row and therefore never replicates.
//
// Design mirrors backfillObservationSyncMutationsTx exactly:
//   - Phase 1: collect all missing rows into a slice (close cursor first).
//   - Phase 2: insert, avoiding the SQLite cursor-open-during-write busy loop.
//
// The SELECT mirrors ExportRelationMutations' join/orphan-filter structure
// (join both observations, exclude orphaned status, exclude rows that already
// have a local upsert mutation), but scopes by source-observation project only.
// ExportRelationMutations additionally filters by tgt.project; the backfill
// intentionally omits that filter to avoid skipping cross-project edges where
// only the source belongs to this project.
func (s *Store) backfillRelationSyncMutationsTx(tx *sql.Tx, project string, source ...string) error {
	return s.backfillRelationSyncMutationsBatchTx(tx, project, nil, source...)
}

func (s *Store) backfillRelationSyncMutationsBatchTx(tx *sql.Tx, project string, batch *repairBatch, source ...string) error {
	mutationSource := backfillMutationSource(source)
	// Only backfill fully-judged relations: exclude orphaned/pending and any row
	// that is missing marked_by_actor or marked_by_kind.  Cloud validation
	// (chunkcodec + server) hard-rejects mutations without those fields (HTTP 400),
	// so enqueueing them would block the entire sync batch.
	// This predicate must stay identical to the COUNT in projectNeedsBackfill.
	rows, err := s.queryItHook(tx, `
		SELECT r.sync_id, r.source_id, r.target_id, r.relation, r.reason, r.evidence, r.confidence,
		       r.judgment_status, r.marked_by_actor, r.marked_by_kind, r.marked_by_model,
		       r.session_id,
		       coalesce(nullif(src.project, ''), src_s.project, ''),
		       r.created_at, r.updated_at
		FROM memory_relations r
		JOIN observations src ON src.sync_id = r.source_id AND src.deleted_at IS NULL
		JOIN observations tgt ON tgt.sync_id = r.target_id AND tgt.deleted_at IS NULL
		LEFT JOIN sessions src_s ON src_s.id = src.session_id
		WHERE r.judgment_status NOT IN (?, ?)
		  AND ifnull(r.marked_by_actor, '') != ''
		  AND ifnull(r.marked_by_kind, '') != ''
		  AND coalesce(nullif(src.project, ''), src_s.project, '') = ?
		  AND NOT EXISTS (
		    SELECT 1 FROM sync_mutations sm
		    WHERE sm.target_key = ?
		      AND sm.entity = ?
		      AND sm.entity_key = r.sync_id
		      AND sm.source = ?
		      AND sm.disposition IN ('pending', 'quarantined')
		  )
		`+batch.page("relations", "r.sync_id", " ORDER BY r.created_at ASC, r.sync_id ASC"),
		append([]any{JudgmentStatusOrphaned, JudgmentStatusPending, project, DefaultSyncTargetKey, SyncEntityRelation, mutationSource}, batch.args("relations")...)...,
	)
	if err != nil {
		return err
	}

	// Phase 1: collect into memory before any INSERT to avoid cursor-open-during-write.
	var pending []syncRelationPayload
	for rows.Next() {
		var p syncRelationPayload
		if err := rows.Scan(
			&p.SyncID, &p.SourceID, &p.TargetID, &p.Relation, &p.Reason, &p.Evidence, &p.Confidence,
			&p.JudgmentStatus, &p.MarkedByActor, &p.MarkedByKind, &p.MarkedByModel,
			&p.SessionID, &p.Project, &p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return closeRowsWithError(rows, err)
		}
		pending = append(pending, p)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	// Phase 2: insert now that the read cursor is closed.
	for _, p := range pending {
		if err := s.enqueueSyncMutationWithSourceTx(tx, SyncEntityRelation, p.SyncID, SyncOpUpsert, p, mutationSource); err != nil {
			return err
		}
		batch.record("relations", p.SyncID)
	}
	return nil
}

func (s *Store) enqueueSyncMutationTx(tx *sql.Tx, entity, entityKey, op string, payload any) error {
	return s.enqueueSyncMutationWithSourceTx(tx, entity, entityKey, op, payload, SyncSourceLocal)
}

func (s *Store) enqueueSyncMutationWithSourceTx(tx *sql.Tx, entity, entityKey, op string, payload any, source string) error {
	if entity == SyncEntitySession && strings.TrimSpace(entityKey) == "" {
		return ErrSessionIDRequired
	}
	// Deletion and backfill payloads are intentionally partial. Preserve the
	// structured link from the row or tombstone at the journal boundary.
	if observation, ok := payload.(syncObservationPayload); ok {
		link, err := s.observationProvenanceTx(tx, entityKey, observation.SupersededBySyncID)
		if err != nil {
			return err
		}
		observation.SupersededBySyncID = link
		payload = observation
	}
	source = strings.TrimSpace(source)
	if source == "" {
		source = SyncSourceLocal
	}
	if source == SyncSourceLocal && entity == SyncEntitySession && op == SyncOpUpsert {
		if session, ok := payload.(syncSessionPayload); ok && strings.TrimSpace(session.Directory) == "" && session.OwnershipMode != SessionOwnershipProjectOwned {
			return nil
		}
	}
	if op == SyncOpUpsert {
		if err := s.clearSyncDeleteTombstoneForUpsertTx(tx, entity, entityKey); err != nil {
			return err
		}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	project := extractProjectFromPayload(payload)
	project, _ = NormalizeProject(strings.TrimSpace(project))
	if project == "" {
		sessionID := extractSessionIDFromPayload(payload)
		if sessionID != "" {
			if derived, err := s.resolveSessionProjectTx(tx, sessionID); err != nil {
				return err
			} else {
				project = derived
			}
		}
	}
	// Cloud journal delivery is opt-in per project. Local writes remain durable in
	// SQLite while an unenrolled project accumulates no cloud mutation rows; the
	// enrollment backfill materializes its current local state once it opts in.
	if source == SyncSourceLocal && project != "" {
		enrolled, err := isProjectEnrolledTx(tx, project)
		if err != nil {
			return err
		}
		if !enrolled {
			return nil
		}
	}
	if source == SyncSourceLocal && entity == SyncEntitySession && op == SyncOpUpsert {
		if _, err := s.execHook(tx, `DELETE FROM sync_mutations
			WHERE target_key = ? AND entity = ? AND entity_key = ? AND op = ? AND source = ? AND project = ? AND acked_at IS NULL AND disposition = ?`,
			DefaultSyncTargetKey, entity, entityKey, op, source, project, SyncMutationDispositionPending,
		); err != nil {
			return err
		}
	}
	if _, err := s.execHook(tx,
		`INSERT OR IGNORE INTO sync_state (target_key, lifecycle, updated_at) VALUES (?, ?, datetime('now'))`,
		DefaultSyncTargetKey, SyncLifecycleIdle,
	); err != nil {
		return err
	}
	// Stamp occurred_at explicitly with Now(): the column default
	// datetime('now') carries only second precision, while delete tombstones
	// record deleted_at with sub-second precision. Relying on the default let
	// a mutation enqueued after a same-second project deletion compare
	// occurred_at <= deleted_at and be wrongly superseded.
	res, err := s.execHook(tx,
		`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project, occurred_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		DefaultSyncTargetKey, entity, entityKey, op, string(encoded), source, project, Now(),
	)
	if err != nil {
		return err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return err
	}
	_, err = s.execHook(tx,
		`UPDATE sync_state
		 SET lifecycle = ?, last_enqueued_seq = ?, updated_at = datetime('now')
		 WHERE target_key = ?`,
		SyncLifecyclePending, seq, DefaultSyncTargetKey,
	)
	if err != nil {
		return err
	}
	if project == "" {
		return nil
	}
	projectTargetKey := syncTargetKeyForProject(project)
	if _, err := s.execHook(tx,
		`INSERT OR IGNORE INTO sync_state (target_key, lifecycle, updated_at) VALUES (?, ?, datetime('now'))`,
		projectTargetKey, SyncLifecycleIdle,
	); err != nil {
		return err
	}
	_, err = s.execHook(tx,
		`UPDATE sync_state
		 SET lifecycle = ?, last_enqueued_seq = ?, updated_at = datetime('now')
		 WHERE target_key = ?`,
		SyncLifecyclePending, seq, projectTargetKey,
	)
	return err
}

func syncTargetKeyForProject(project string) string {
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return DefaultSyncTargetKey
	}
	return fmt.Sprintf("%s:%s", DefaultSyncTargetKey, project)
}

func extractSessionIDFromPayload(payload any) string {
	switch p := payload.(type) {
	case syncObservationPayload:
		return strings.TrimSpace(p.SessionID)
	case syncPromptPayload:
		return strings.TrimSpace(p.SessionID)
	default:
		data, err := json.Marshal(payload)
		if err != nil {
			return ""
		}
		var generic struct {
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal(data, &generic); err != nil {
			return ""
		}
		return strings.TrimSpace(generic.SessionID)
	}
}

func (s *Store) resolveSessionProjectTx(tx *sql.Tx, sessionID string) (string, error) {
	if strings.TrimSpace(sessionID) == "" {
		return "", nil
	}
	var project string
	err := tx.QueryRow(`SELECT ifnull(project, '') FROM sessions WHERE id = ?`, sessionID).Scan(&project)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	project, _ = NormalizeProject(strings.TrimSpace(project))
	return project, nil
}

// RescueOwnershipCommand is the repair an operator can always run, whatever the
// server authorization configuration is: it reaches the local store directly and
// never goes through the HTTP endpoint. Every ownership error names it, so the
// failure carries its own remedy instead of pointing at a changelog.
const RescueOwnershipCommand = "engram projects rescue-ownership"

// rescueOwnershipHint renders the exact repair for one session.
func rescueOwnershipHint(sessionID string) string {
	return fmt.Sprintf("%s --project <name> --session %s", RescueOwnershipCommand, sessionID)
}

// sessionOwnershipTx reads one session's ownership. found reports whether the
// session row exists; project is empty when the row carries NULL or blank
// ownership, which are the two legacy shapes that identify no project.
func sessionOwnershipTx(tx *sql.Tx, sessionID string) (project, mode string, found bool, err error) {
	var rawProject, rawMode sql.NullString
	err = tx.QueryRow(`SELECT project, ownership_mode FROM sessions WHERE id = ?`, sessionID).Scan(&rawProject, &rawMode)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	normalized, _ := NormalizeProject(strings.TrimSpace(rawProject.String))
	return normalized, strings.TrimSpace(rawMode.String), true, nil
}

// sessionRegistrationProjectError applies the normal registration ownership
// rules both to a requested root and to its selected runtime identity.
func sessionRegistrationProjectError(id, owner, ownerMode, project, mode string) error {
	if mode == SessionOwnershipProjectOwned && owner != "" && owner != project {
		return &SessionProjectConflictError{SessionID: id, OwnerProject: owner, RequestedProject: project}
	}
	return sessionProjectWriteError(id, owner, ownerMode, project)
}

func sessionProjectWriteError(sessionID, sessionProject, mode, requested string) error {
	if sessionProject == "" || sessionProject == requested || mode == SessionOwnershipShared {
		return nil
	}
	if mode == SessionOwnershipProjectOwned {
		return fmt.Errorf("%w: session %q belongs to %q, not %q", ErrSessionOwnershipMismatch, sessionID, sessionProject, requested)
	}
	return fmt.Errorf("%w: session %q has unclassified ownership for %q and cannot accept %q", ErrProjectOwnershipAmbiguous, sessionID, sessionProject, requested)
}

// foreignRecordOwnerTx returns the first project, other than exclude, that owns
// a record parented by this session. It is how a would-be adoption discovers it
// would split an existing record away from its session. kind reads as a noun
// phrase inside the error message, so it carries its own article.
func foreignRecordOwnerTx(tx *sql.Tx, sessionID, exclude string) (string, string, error) {
	for _, source := range []struct{ kind, query string }{
		{"an observation", `SELECT project FROM observations WHERE session_id = ? AND ifnull(trim(project), '') <> '' AND deleted_at IS NULL`},
		{"a prompt", `SELECT project FROM user_prompts WHERE session_id = ? AND ifnull(trim(project), '') <> ''`},
	} {
		rows, err := tx.Query(source.query, sessionID)
		if err != nil {
			return "", "", err
		}
		owner, findErr := func() (string, error) {
			defer rows.Close()
			for rows.Next() {
				var raw sql.NullString
				if err := rows.Scan(&raw); err != nil {
					return "", err
				}
				owned, _ := NormalizeProject(strings.TrimSpace(raw.String))
				if owned != "" && owned != exclude {
					return owned, nil
				}
			}
			return "", rows.Err()
		}()
		if findErr != nil {
			return "", "", findErr
		}
		if owner != "" {
			return source.kind, owner, nil
		}
	}
	return "", "", nil
}

// resolveWriteProjectTx settles the project one write lands in, and repairs the
// parent session's ownership on the way through.
//
// A database upgraded from the schema where sessions.project was nullable still
// carries sessions that identify no project. Demanding ownership those rows
// never had would make every later write to them fail permanently, so ownership
// is established forward instead: when the write already knows its project, the
// unowned session adopts it inside this same transaction and is journaled like
// any other ownership move. The record and its session therefore agree, which is
// the invariant the hard gate was reaching for, without the lockout.
//
// Adoption is refused in the one genuinely ambiguous case — an unowned session
// that already parents a record owned by a different project — because claiming
// it there would split that record from its session.
func (s *Store) resolveWriteProjectTx(tx *sql.Tx, sessionID, requested string) (string, error) {
	requested, _ = NormalizeProject(strings.TrimSpace(requested))
	sessionProject, mode, found, err := sessionOwnershipTx(tx, sessionID)
	if err != nil {
		return "", err
	}

	if requested == "" {
		// Nothing on the request to fall back on: the session is the only
		// source of identity left.
		if !found {
			return "", fmt.Errorf("%w: session %q does not exist, so the write has no project to inherit", ErrProjectRequired, sessionID)
		}
		if sessionProject == "" {
			return "", fmt.Errorf(
				"%w: session %q carries no project ownership and the write supplied none; assign ownership with: %s",
				ErrProjectRequired, sessionID, rescueOwnershipHint(sessionID),
			)
		}
		return sessionProject, nil
	}
	if err := sessionProjectWriteError(sessionID, sessionProject, mode, requested); err != nil {
		return "", err
	}

	// The session already agrees, or does not exist yet (callers create it
	// separately); nothing to repair.
	if !found || sessionProject == requested {
		return requested, nil
	}
	if sessionProject != "" {
		// Shared sessions deliberately accept writes for multiple projects.
		return requested, nil
	}

	kind, owner, err := foreignRecordOwnerTx(tx, sessionID, requested)
	if err != nil {
		return "", err
	}
	if owner != "" {
		return "", fmt.Errorf(
			"%w: session %q carries no project ownership but already parents %s owned by %q, so it cannot adopt %q; resolve it explicitly with: %s",
			ErrProjectOwnershipAmbiguous, sessionID, kind, owner, requested, rescueOwnershipHint(sessionID),
		)
	}

	if err := s.adoptSessionOwnershipTx(tx, sessionID, requested); err != nil {
		return "", err
	}
	return requested, nil
}

// adoptSessionOwnershipTx claims an unowned session for project and journals the
// move, so the cloud converges on the same ownership the local store now holds.
func (s *Store) adoptSessionOwnershipTx(tx *sql.Tx, sessionID, project string) error {
	res, err := s.execHook(tx,
		`UPDATE sessions SET project = ? WHERE id = ? AND ifnull(trim(project), '') = ''`,
		project, sessionID,
	)
	if err != nil {
		return err
	}
	if affected, err := res.RowsAffected(); err != nil || affected == 0 {
		return err
	}
	var payload syncSessionPayload
	err = tx.QueryRow(
		`SELECT id, project, ifnull(ownership_mode, ''), directory, started_at, ended_at, summary FROM sessions WHERE id = ?`, sessionID,
	).Scan(&payload.ID, &payload.Project, &payload.OwnershipMode, &payload.Directory, &payload.StartedAt, &payload.EndedAt, &payload.Summary)
	if err != nil {
		return err
	}
	_, err = s.enqueueMissingLocalMutationTx(tx, SyncEntitySession, payload.ID, payload)
	return err
}

func (s *Store) applyPulledMutationTx(tx *sql.Tx, mutation SyncMutation) error {
	return s.applyPulledMutationForDomainTx(tx, mutation, false, "", pulledSessionDirectoryLocal)
}

// applyCloudPulledMutationTx admits the historical blank-string session shape
// that only the per-mutation Cloud pull carries; Cloud chunks stay strict.
func (s *Store) applyCloudPulledMutationTx(tx *sql.Tx, targetKey string, mutation SyncMutation) error {
	return s.applyPulledMutationForDomainTx(tx, mutation, true, targetKey, pulledSessionDirectoryCloudMutation)
}

// supersededSessionDelete classifies only validated actual session upserts.
// Invalid candidates still reach normal validation/quarantine at their own
// mutation position. The delete records its tombstone, but its physical effects
// are suppressed when a valid recreation exists, preserving local children.
// Called after delete validation and, locally, after recording the actual
// tombstone: admission uses exactly the execution timestamp, including Now().
func (s *Store) supersededSessionDeleteTx(tx *sql.Tx, mutation SyncMutation, later []SyncMutation, admission pulledSessionDirectoryAdmission, cloud bool) (bool, error) {
	for _, candidate := range later {
		if candidate.Entity != SyncEntitySession || candidate.Op != SyncOpUpsert || candidate.EntityKey != mutation.EntityKey {
			continue
		}
		var next syncSessionPayload
		if err := decodeSyncPayload([]byte(candidate.Payload), &next); err != nil {
			continue
		}
		if strings.TrimSpace(next.ID) == "" {
			next.ID = candidate.EntityKey
		}
		if err := validateSessionMutationIdentity(next.ID, candidate.EntityKey); err != nil {
			continue
		}
		if isSessionDeletePayload(next) {
			continue
		}
		if err := validatePulledSessionDirectoryAdmission(admission, []byte(candidate.Payload)); err != nil {
			continue
		}
		if !cloud {
			blocked, err := s.localUpsertBlockedByTombstoneTx(tx, SyncEntitySession, next.ID, next.StartedAt)
			if err != nil {
				return false, err
			}
			if blocked {
				continue
			}
		}
		return true, nil
	}
	return false, nil
}

func (s *Store) applyPulledMutationForDomainTx(tx *sql.Tx, mutation SyncMutation, cloud bool, targetKey string, directoryAdmission pulledSessionDirectoryAdmission) error {
	return s.applyPulledMutationWithSessionContextTx(tx, mutation, cloud, targetKey, directoryAdmission, nil)
}

func (s *Store) applyPulledMutationWithSessionContextTx(tx *sql.Tx, mutation SyncMutation, cloud bool, targetKey string, directoryAdmission pulledSessionDirectoryAdmission, later []SyncMutation) error {
	switch mutation.Entity {
	case SyncEntityRelation:
		return s.applyRelationUpsertTx(tx, mutation)
	case SyncEntitySession:
		var payload syncSessionPayload
		if err := decodeSyncPayload([]byte(mutation.Payload), &payload); err != nil {
			return err
		}
		entityKey := mutation.EntityKey
		if strings.TrimSpace(payload.ID) == "" && strings.TrimSpace(entityKey) != "" {
			payload.ID = entityKey
		}
		if err := validateSessionMutationIdentity(payload.ID, entityKey); err != nil {
			return fmt.Errorf("%w: %v", ErrPulledSessionIdentityInvalid, err)
		}
		if mutation.Op == SyncOpDelete || isSessionDeletePayload(payload) {
			// Local admission must see the tombstone this delete actually writes.
			// Record once before lookahead; any later failure rolls it back too.
			recorded := !cloud && len(later) > 0
			if recorded {
				deletedAt := strings.TrimSpace(derefString(payload.DeletedAt))
				if deletedAt == "" {
					deletedAt = Now()
				}
				if err := s.recordSyncDeleteTombstoneTx(tx, SyncEntitySession, payload.ID, "", payload.Project, deletedAt); err != nil {
					return err
				}
			}
			preserveSession, err := s.supersededSessionDeleteTx(tx, mutation, later, directoryAdmission, cloud)
			if err != nil {
				return err
			}
			if !preserveSession {
				if err := s.applySessionDeleteTx(tx, payload); err != nil {
					return err
				}
			}
			if cloud {
				return s.recordCloudDeleteTombstoneTx(tx, targetKey, SyncEntitySession, payload.ID, "", payload.Project, payload.DeletedAt, payload.HardDelete, mutation.Seq)
			}
			if recorded {
				return nil
			}
			deletedAt := strings.TrimSpace(derefString(payload.DeletedAt))
			if deletedAt == "" {
				deletedAt = Now()
			}
			return s.recordSyncDeleteTombstoneTx(tx, SyncEntitySession, payload.ID, "", payload.Project, deletedAt)
		}
		if cloud {
			blocked, err := s.cloudUpsertBlockedByTombstoneTx(tx, targetKey, SyncEntitySession, payload.ID, mutation.Seq)
			if err != nil || blocked {
				return err
			}
		} else {
			blocked, err := s.localUpsertBlockedByTombstoneTx(tx, SyncEntitySession, payload.ID, payload.StartedAt)
			if err != nil || blocked {
				return err
			}
		}
		if err := validatePulledSessionDirectoryAdmission(directoryAdmission, []byte(mutation.Payload)); err != nil {
			return err
		}
		return s.applySessionPayloadTx(tx, payload)
	case SyncEntityObservation:
		var payload syncObservationPayload
		if err := decodeSyncPayload([]byte(mutation.Payload), &payload); err != nil {
			return err
		}
		entityKey := strings.TrimSpace(mutation.EntityKey)
		payload.SyncID = strings.TrimSpace(payload.SyncID)
		if payload.SyncID == "" {
			payload.SyncID = entityKey
		}
		if payload.SyncID != entityKey {
			return fmt.Errorf("%w: mutation entity_key %q does not match payload sync_id %q", ErrPulledObservationIdentityInvalid, entityKey, payload.SyncID)
		}
		if mutation.Op == SyncOpDelete {
			provenance, err := s.observationProvenanceTx(tx, payload.SyncID, payload.SupersededBySyncID)
			if err != nil {
				return err
			}
			payload.SupersededBySyncID = provenance
			deletedAt := strings.TrimSpace(derefString(payload.DeletedAt))
			if err := s.applyObservationDeleteTx(tx, payload); err != nil {
				return err
			}
			// A delete supersedes any upsert of the same observation that an
			// earlier mutation in this chunk parked in sync_apply_deferred while
			// its session was missing (the interleaved fresh-import shape from
			// PR #1520): without this cancellation, ReplayDeferredForScope
			// resurrects the observation after the source's history ends with
			// it deleted. Matching by entity, entity_key, target, and op keeps
			// the cancel precise: a delete that runs before its own upsert finds
			// nothing parked yet and stays a no-op.
			if _, err := s.execHook(tx, `DELETE FROM sync_apply_deferred WHERE entity = ? AND entity_key = ? AND target_key = ? AND op = ? AND apply_status = 'deferred'`,
				SyncEntityObservation, payload.SyncID, targetKey, SyncOpUpsert); err != nil {
				return err
			}
			if !cloud {
				if !payload.HardDelete {
					// Soft local deletes do not fence later cloud upserts. An
					// inactive tombstone retains metadata without changing admission.
					return s.preserveObservationDeleteProvenanceTx(tx, payload, false)
				}
				if deletedAt == "" {
					deletedAt = Now()
				}
				if err := s.recordSyncDeleteTombstoneTx(tx, SyncEntityObservation, payload.SyncID, payload.SessionID, derefString(payload.Project), deletedAt); err != nil {
					return err
				}
				return s.preserveObservationDeleteProvenanceTx(tx, payload, true)
			}
			if err := s.recordCloudDeleteTombstoneTx(tx, targetKey, SyncEntityObservation, payload.SyncID, payload.SessionID, derefString(payload.Project), payload.DeletedAt, payload.HardDelete, mutation.Seq); err != nil {
				return err
			}
			return s.preserveObservationDeleteProvenanceTx(tx, payload, true)
		}
		if cloud {
			blocked, err := s.cloudUpsertBlockedByTombstoneTx(tx, targetKey, SyncEntityObservation, payload.SyncID, mutation.Seq)
			if err != nil || blocked {
				return err
			}
		} else {
			generation := payload.UpdatedAt
			if strings.TrimSpace(generation) == "" {
				generation = payload.CreatedAt
			}
			blocked, err := s.localUpsertBlockedByTombstoneTx(tx, SyncEntityObservation, payload.SyncID, generation)
			if err != nil || blocked {
				return err
			}
			blocked, err = s.localObservationRestoreBlockedTx(tx, payload.SyncID, generation)
			if err != nil || blocked {
				return err
			}
		}
		return s.applyObservationUpsertTx(tx, payload)
	case SyncEntityPrompt:
		var payload syncPromptPayload
		if err := decodeSyncPayload([]byte(mutation.Payload), &payload); err != nil {
			return err
		}
		if mutation.Op == SyncOpDelete || payload.Deleted || payload.HardDelete {
			return s.applyPromptDeleteTx(tx, payload)
		}
		return s.applyPromptUpsertTx(tx, payload)
	default:
		return fmt.Errorf("unknown sync entity %q", mutation.Entity)
	}
}

// pulledSessionDirectoryAdmission names the directory rule a pulled session
// upsert must satisfy. The import path selects it explicitly; it is never
// inferred from the target key.
type pulledSessionDirectoryAdmission int

const (
	// pulledSessionDirectoryLocal accepts a missing key or any JSON string: the
	// local pull domain (ApplyPulledChunk and the deferred replay it feeds).
	pulledSessionDirectoryLocal pulledSessionDirectoryAdmission = iota
	// pulledSessionDirectoryCloudStrict requires a present non-blank string for
	// shared and legacy sessions: Cloud chunk import. Project-owned sessions
	// follow ValidateCloudSessionDirectory.
	pulledSessionDirectoryCloudStrict
	// pulledSessionDirectoryCloudMutation accepts a missing key or any JSON
	// string for every ownership mode: per-mutation Cloud pull
	// (ApplyPulledMutation / autosync).
	pulledSessionDirectoryCloudMutation
)

func pulledChunkDirectoryAdmission(cloud bool) pulledSessionDirectoryAdmission {
	if cloud {
		return pulledSessionDirectoryCloudStrict
	}
	return pulledSessionDirectoryLocal
}

// validatePulledSessionDirectoryAdmission applies the selected directory rule
// to a pulled session upsert payload.
func validatePulledSessionDirectoryAdmission(admission pulledSessionDirectoryAdmission, raw []byte) error {
	switch admission {
	case pulledSessionDirectoryCloudStrict:
		return validatePulledSessionDirectory(raw)
	case pulledSessionDirectoryCloudMutation:
		return validatePulledSessionDirectoryCloudMutation(raw)
	default:
		return validatePulledSessionDirectoryLocal(raw)
	}
}

// validatePulledSessionDirectory is the Cloud chunk import admission check.
// Shared and legacy sessions must name a concrete directory; project-owned
// sessions follow ValidateCloudSessionDirectory.
func validatePulledSessionDirectory(raw []byte) error {
	return ValidateCloudSessionDirectory(raw)
}

// ValidateCloudSessionDirectory admits omitted or blank string directories for
// project-owned sessions, including isolated registrations. Shared and legacy
// sessions still require a concrete directory. Null and non-string values never
// stand in for a blank directory.
func ValidateCloudSessionDirectory(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := decodeSyncPayload(raw, &fields); err != nil {
		return err
	}
	var mode string
	if err := json.Unmarshal(fields["ownership_mode"], &mode); err == nil && mode == SessionOwnershipProjectOwned {
		return validatePulledSessionDirectoryLocal(raw)
	}
	directory, ok := fields["directory"]
	if !ok {
		return fmt.Errorf("%w: directory is required", ErrPulledSessionDirectoryInvalid)
	}
	var value string
	if err := json.Unmarshal(directory, &value); err != nil || strings.TrimSpace(value) == "" {
		return fmt.Errorf("%w: directory must be non-blank", ErrPulledSessionDirectoryInvalid)
	}
	return nil
}

// validatePulledSessionDirectoryCloudMutation admits historical Cloud session
// events whose directory is a JSON string (blank included) or absent, for every
// ownership mode. The row is applied as carried: an inert partial session with
// no lease, invented ended_at or directory, and the existing upsert never
// erases a concrete directory or a project-owned owner. JSON null and
// non-string values stay fail-closed without moving the cursor.
func validatePulledSessionDirectoryCloudMutation(raw []byte) error {
	return validatePulledSessionDirectoryLocal(raw)
}

// validatePulledSessionDirectoryLocal is the local pull-path admission check.
// It accepts ONLY a missing directory key (decoding to blank) or a JSON string
// value (blank included), so a local partial session round-trips through pulled
// chunks without being rejected, spliced, or normalized: the payload bytes are
// applied as carried and the stored session keeps the blank directory
// (engram#1287). Transport-level faults (undecodable raw), JSON null, and
// non-string directory values stay rejected. The pointer decode is what keeps
// JSON null out: unmarshalling null into a plain string is a silent no-op that
// would otherwise masquerade as a blank value.
func validatePulledSessionDirectoryLocal(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := decodeSyncPayload(raw, &fields); err != nil {
		return err
	}
	directory, ok := fields["directory"]
	if !ok {
		return nil
	}
	var value *string
	if err := json.Unmarshal(directory, &value); err != nil || value == nil {
		return fmt.Errorf("%w: directory must be a string", ErrPulledSessionDirectoryInvalid)
	}
	return nil
}

// pulledIdentityDeadLetterSyncID derives the identity of quarantined pulled
// mutations from the mutation itself, never from their position in the pull.
//
// The row it identifies is the only record that remote data was discarded, and
// the insert resolves conflicts with ON CONFLICT(sync_id) DO UPDATE, so the
// identity carries two obligations at once. Two different dropped mutations must
// land on different rows, or the second silently erases the first and
// skip-plus-evidence degrades into the silent drop it exists to prevent. One
// dropped mutation redelivered must land on the same row, or a single discarded
// mutation accumulates an evidence row per delivery and overstates the loss.
//
// The pull sequence satisfies neither obligation. ApplyPulledChunk overwrites it
// with the local cursor position, so it describes when a mutation was applied
// rather than what was applied: two unrelated mutations can carry the same value
// (including zero), and one mutation redelivered inside a differently hashed
// chunk carries a new one. The mutation's own entity, key, operation and payload
// are what actually distinguish dropped data, so they are what the identity
// hashes. Each field is length-prefixed so no field content can imitate a
// separator and forge a collision.
func pulledIdentityDeadLetterSyncID(targetKey string, mutation SyncMutation) string {
	digest := sha256.New()
	for _, field := range []string{targetKey, mutation.Entity, mutation.EntityKey, mutation.Op, mutation.Payload} {
		digest.Write([]byte(strconv.Itoa(len(field))))
		digest.Write([]byte(":"))
		digest.Write([]byte(field))
	}
	return "pulled-" + mutation.Entity + "-" + hex.EncodeToString(digest.Sum(nil))
}

func pulledIdentityInvalidReasonCode(applyErr error) (string, bool) {
	switch {
	case errors.Is(applyErr, ErrPulledSessionIdentityInvalid):
		return SyncSessionIdentityInvalidReasonCode, true
	case errors.Is(applyErr, ErrPulledObservationIdentityInvalid):
		return SyncObservationIdentityInvalidReasonCode, true
	case errors.Is(applyErr, ErrPulledPromptIdentityInvalid):
		return SyncPromptIdentityInvalidReasonCode, true
	default:
		return "", false
	}
}

func pulledIdentityEvidenceProject(mutation SyncMutation) string {
	project := strings.TrimSpace(mutation.Project)
	if project == "" {
		switch mutation.Entity {
		case SyncEntitySession:
			var payload syncSessionPayload
			if err := decodeSyncPayload([]byte(mutation.Payload), &payload); err == nil {
				project = strings.TrimSpace(payload.Project)
			}
		case SyncEntityObservation:
			var payload syncObservationPayload
			if err := decodeSyncPayload([]byte(mutation.Payload), &payload); err == nil {
				project = strings.TrimSpace(derefString(payload.Project))
			}
		case SyncEntityPrompt:
			var payload syncPromptPayload
			if err := decodeSyncPayload([]byte(mutation.Payload), &payload); err == nil {
				project = strings.TrimSpace(derefString(payload.Project))
			}
		}
	}
	project, _ = NormalizeProject(project)
	return project
}

func (s *Store) deadLetterPulledIdentityTx(tx *sql.Tx, targetKey string, mutation SyncMutation, reasonCode string) error {
	syncID := pulledIdentityDeadLetterSyncID(targetKey, mutation)
	project := pulledIdentityEvidenceProject(mutation)
	scopeClass := "target_scoped"
	if project != "" {
		scopeClass = "scoped"
	}
	_, err := s.execHook(tx, `
		INSERT INTO sync_apply_deferred
			(sync_id, entity, payload, target_key, remote_seq, entity_key, op, reason_code, project, scope_class, apply_status, retry_count, first_seen_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'dead', 0, datetime('now'))
		ON CONFLICT(sync_id) DO UPDATE SET
			entity = excluded.entity, payload = excluded.payload, target_key = excluded.target_key,
			remote_seq = excluded.remote_seq, entity_key = excluded.entity_key, op = excluded.op,
			reason_code = excluded.reason_code, project = excluded.project, scope_class = excluded.scope_class,
			apply_status = 'dead', last_attempted_at = datetime('now')`,
		syncID, mutation.Entity, mutation.Payload, targetKey, mutation.Seq, mutation.EntityKey, mutation.Op, reasonCode, project, scopeClass,
	)
	if err != nil {
		return fmt.Errorf("write invalid pulled %s evidence: %w", mutation.Entity, err)
	}
	return nil
}

// relationApplyCleanupSQL removes the sync_apply_deferred rows that belong to a
// relation which has just applied successfully. It runs inside the apply write
// transaction on every successful relation upsert, so the test suite plans it
// directly to keep it off a full table scan.
//
// A row belongs to this relation when the relation it is about is this one. Two
// clauses say that, and both are index-satisfiable:
//
//   - The disjunction locates the row. It can be found under either identity it
//     may be stored with: as a primary-key point delete on sync_id, which is
//     where this relation's retry state lives — a 'deferred' row is proven to be
//     keyed on the relation's own sync_id, because applyRelationUpsertTx
//     validates the wire contract before it ever reports a missing endpoint, and
//     rows written by the old scheme are keyed the same way — or as an indexed
//     lookup on payload_sync_id, which is how evidence keyed on a discarded
//     mutation's own material is reached. Both terms are point lookups on the
//     relation identity, so the statement stays off a table scan no matter which
//     one the planner drives.
//   - The IN clause then keeps only the rows that really are about this
//     relation: ones whose payload names it, and ones that carry no identity of
//     their own and so are only known by the key they are stored under.
//
// The blank half of that IN clause is only sound because a blank payload_sync_id
// has exactly one meaning: the row's payload carries no relation identity at all,
// because it does not decode or names no sync_id. It can never mean "an identity
// exists in the payload but has not been derived yet", because the migration
// derives it unconditionally on every store open rather than only in the open
// that added the column — see the backfill in migrate(). Making that backfill
// conditional again, or gating it behind a schema-version marker, would restore
// the second meaning and with it the evidence loss this comment describes: a
// legacy row keyed on relation X whose payload really describes relation Y would
// satisfy both clauses and be deleted by a successful apply of X.
//
// A row's entity_key is deliberately never consulted, and a key that merely
// names this relation is not enough on its own. A dead row stores the discarded
// mutation's raw entity_key and may be stored under it, and that key may be
// blank or may name a completely different relation — the disagreement is one of
// the reasons the row is dead. Deleting on that match let a successful apply of
// relation X destroy the evidence that a mutation describing relation Y had been
// dropped, which is the evidence loss this table exists to prevent.
//
// Nothing is scoped by target_key or project, because a relation sync_id is
// global: rows for one relation collapse onto a single key regardless of which
// target delivered them, and the relation now exists locally for every scope.
//
// Arguments: entity, relation sync_id, relation sync_id, relation sync_id.
const relationApplyCleanupSQL = `
	DELETE FROM sync_apply_deferred
	WHERE entity = ?
	  AND (sync_id = ? OR payload_sync_id = ?)
	  AND payload_sync_id IN ('', ?)
`

// relationEndpointPredicate returns the observation lookup shared by relation
// apply and dead-letter rearm eligibility. A non-blank outer project requires
// both endpoints to resolve to that project regardless of observation scope;
// otherwise the payload's project retains legacy payload-scoped (or global)
// endpoint behavior.
func relationEndpointPredicate(sourceID, targetID, payloadProject, outerProject string) (string, []any, int) {
	effectiveProject := payloadProject
	if outerProject != "" {
		effectiveProject = outerProject
	}
	query := `SELECT count(DISTINCT sync_id) FROM observations WHERE sync_id IN (?, ?)`
	args := []any{sourceID, targetID}
	if effectiveProject != "" {
		query = `
			SELECT count(DISTINCT o.sync_id)
			FROM observations o
			LEFT JOIN sessions sess ON sess.id = o.session_id
			WHERE o.sync_id IN (?, ?)
			  AND coalesce(nullif(o.project, ''), sess.project, '') = ?`
		args = append(args, effectiveProject)
	}
	required := 2
	if sourceID == targetID {
		required = 1
	}
	return query, args, required
}

// applyRelationUpsertTx handles a pulled mutation with entity='relation' and
// op='upsert'. It implements the pull-side behavior for Phase 2:
//
//  1. JSON-decode the payload into syncRelationPayload. Decode errors return
//     ErrApplyDead (non-retryable).
//  2. Verify both source and target observations exist locally by sync_id.
//     If either is absent, return ErrRelationFKMissing; if both exist but fail
//     the effective-project check, return ErrRelationProjectMismatch. Both defer
//     the raw mutation to sync_apply_deferred and ACK the seq.
//  3. INSERT INTO memory_relations with ON CONFLICT(sync_id) DO UPDATE
//     (last-write-wins, preserving the original created_at).
//  4. On successful apply, DELETE any pre-existing deferred row for this sync_id
//     so it is not retried unnecessarily.
func (s *Store) applyRelationUpsertTx(tx *sql.Tx, mutation SyncMutation) error {
	if mutation.Op != SyncOpUpsert {
		return fmt.Errorf("%w: unsupported relation operation %q", ErrApplyDead, mutation.Op)
	}

	// Step 1: decode payload.
	var p syncRelationPayload
	if err := decodeSyncPayload([]byte(mutation.Payload), &p); err != nil {
		return fmt.Errorf("%w: decode relation payload: %v", ErrApplyDead, err)
	}

	p.SyncID = strings.TrimSpace(p.SyncID)
	p.SourceID = strings.TrimSpace(p.SourceID)
	p.TargetID = strings.TrimSpace(p.TargetID)
	p.Relation = strings.TrimSpace(p.Relation)
	p.JudgmentStatus = strings.TrimSpace(p.JudgmentStatus)
	p.Project, _ = NormalizeProject(strings.TrimSpace(p.Project))
	outerProject, _ := NormalizeProject(strings.TrimSpace(mutation.Project))
	if p.MarkedByActor != nil {
		actor := strings.TrimSpace(*p.MarkedByActor)
		p.MarkedByActor = &actor
	}
	if p.MarkedByKind != nil {
		kind := strings.TrimSpace(*p.MarkedByKind)
		p.MarkedByKind = &kind
	}

	// Step 1b: validate the relation wire contract before classifying an FK miss.
	// A malformed relation is terminal evidence, never a retryable dependency.
	missing := make([]string, 0, 5)
	if p.SyncID == "" {
		missing = append(missing, "sync_id")
	}
	if p.SourceID == "" {
		missing = append(missing, "source_id")
	}
	if p.TargetID == "" {
		missing = append(missing, "target_id")
	}
	if p.Relation == "" {
		missing = append(missing, "relation")
	}
	if p.JudgmentStatus == "" {
		missing = append(missing, "judgment_status")
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: relation payload missing required fields: %s", ErrApplyDead, strings.Join(missing, ", "))
	}
	if entityKey := strings.TrimSpace(mutation.EntityKey); entityKey == "" || entityKey != p.SyncID {
		return fmt.Errorf("%w: relation entity_key %q does not match payload sync_id %q", ErrApplyDead, mutation.EntityKey, p.SyncID)
	}

	// Step 2: FK precondition — both observations must exist locally (by sync_id).
	// A non-blank mutation project is authoritative for pulled relations: both
	// endpoints must use its normalized project scope. Blank outer projects retain
	// the legacy payload-scoped (or global) lookup behavior.
	observationQuery, observationArgs, requiredObservations := relationEndpointPredicate(p.SourceID, p.TargetID, p.Project, outerProject)
	var obsCount int
	if err := tx.QueryRow(observationQuery, observationArgs...).Scan(&obsCount); err != nil {
		return fmt.Errorf("applyRelationUpsertTx: check observations: %w", err)
	}
	if obsCount < requiredObservations {
		// Diagnose only after the unchanged scoped predicate fails. Distinct
		// identities preserve duplicate-row and self-edge absence checks.
		var existingCount int
		if err := tx.QueryRow(`SELECT count(DISTINCT sync_id) FROM observations WHERE sync_id IN (?, ?)`, p.SourceID, p.TargetID).Scan(&existingCount); err != nil {
			return fmt.Errorf("applyRelationUpsertTx: check endpoint existence: %w", err)
		}
		if existingCount < requiredObservations {
			return ErrRelationFKMissing
		}
		return ErrRelationProjectMismatch
	}

	// Step 3: upsert into memory_relations keyed on sync_id (idempotent re-apply).
	if _, err := s.execHook(tx, `
		INSERT INTO memory_relations
			(sync_id, source_id, target_id, relation, reason, evidence, confidence,
			 judgment_status, marked_by_actor, marked_by_kind, marked_by_model,
			 session_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(sync_id) DO UPDATE SET
			source_id       = excluded.source_id,
			target_id       = excluded.target_id,
			relation        = excluded.relation,
			reason          = excluded.reason,
			evidence        = excluded.evidence,
			confidence      = excluded.confidence,
			judgment_status = excluded.judgment_status,
			marked_by_actor = excluded.marked_by_actor,
			marked_by_kind  = excluded.marked_by_kind,
			marked_by_model = excluded.marked_by_model,
			session_id      = excluded.session_id,
			updated_at      = excluded.updated_at
	`,
		p.SyncID, p.SourceID, p.TargetID, p.Relation,
		p.Reason, p.Evidence, p.Confidence,
		p.JudgmentStatus, p.MarkedByActor, p.MarkedByKind, p.MarkedByModel,
		p.SessionID, p.CreatedAt, p.UpdatedAt,
	); err != nil {
		return fmt.Errorf("applyRelationUpsertTx: upsert: %w", err)
	}

	// Step 4: clean up the rows this relation left behind (its pending retry
	// state and any evidence about this same relation).
	if _, err := s.execHook(tx, relationApplyCleanupSQL,
		SyncEntityRelation, p.SyncID, p.SyncID, p.SyncID); err != nil {
		return fmt.Errorf("applyRelationUpsertTx: clear deferred: %w", err)
	}

	return nil
}

// extractProjectFromPayload returns the project string from a sync payload struct.
// It handles both string and *string Project fields across all entity payload types.
// Returns empty string if the payload has no project or project is nil.
func extractProjectFromPayload(payload any) string {
	switch p := payload.(type) {
	case syncSessionPayload:
		return p.Project
	case syncObservationPayload:
		if p.Project != nil {
			return *p.Project
		}
		return ""
	case syncPromptPayload:
		if p.Project != nil {
			return *p.Project
		}
		return ""
	case syncRelationPayload:
		return p.Project
	default:
		// Fallback: marshal to JSON and extract $.project via json.Unmarshal.
		data, err := json.Marshal(payload)
		if err != nil {
			return ""
		}
		var generic struct {
			Project *string `json:"project"`
		}
		if err := json.Unmarshal(data, &generic); err != nil || generic.Project == nil {
			return ""
		}
		return *generic.Project
	}
}

func decodeSyncPayload(payload []byte, dest any) error {
	trimmed := strings.TrimSpace(string(payload))
	if trimmed == "" {
		return fmt.Errorf("empty payload")
	}
	if trimmed[0] != '"' {
		return json.Unmarshal([]byte(trimmed), dest)
	}
	var encoded string
	if err := json.Unmarshal([]byte(trimmed), &encoded); err != nil {
		return err
	}
	return json.Unmarshal([]byte(encoded), dest)
}

func (s *Store) getObservationTx(tx *sql.Tx, id int64) (*Observation, error) {
	row := tx.QueryRow(
		`SELECT `+observationSelectColumns+`
		 FROM observations WHERE id = ? AND deleted_at IS NULL`, id,
	)
	var o Observation
	if err := scanObservationRow(row, &o); err != nil {
		return nil, err
	}
	return &o, nil
}

// captureObservationVersionTx snapshots an observation's pre-overwrite
// title/content into observation_versions with the next per-observation
// version number. Call it before the write that replaces the state.
func (s *Store) captureObservationVersionTx(tx *sql.Tx, obs *Observation) error {
	_, err := s.execHook(tx,
		`INSERT INTO observation_versions (observation_id, title, content, version, created_at)
		 SELECT ?, ?, ?, COALESCE(MAX(version), 0) + 1, datetime('now')
		 FROM observation_versions WHERE observation_id = ?`,
		obs.ID, obs.Title, obs.Content, obs.ID,
	)
	if err != nil {
		return fmt.Errorf("capture observation version: %w", err)
	}
	return nil
}

// GetObservationVersions returns every captured version for an observation,
// oldest first, numbering starting at 1. Versions survive soft deletes: they
// are immutable history, read directly from the version table. A missing or
// untouched observation yields an empty slice, never an error.
//
// Callers serving one bounded response should prefer GetObservationVersionPage,
// which never materializes the full unbounded history.
func (s *Store) GetObservationVersions(id int64) ([]ObservationVersion, error) {
	rows, err := s.queryItHook(s.db,
		`SELECT id, observation_id, ifnull(title, ''), content, version, ifnull(created_at, '')
		 FROM observation_versions WHERE observation_id = ? ORDER BY version ASC`, id,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var versions []ObservationVersion
	for rows.Next() {
		var v ObservationVersion
		if err := rows.Scan(&v.ID, &v.ObservationID, &v.Title, &v.Content, &v.Version, &v.CreatedAt); err != nil {
			return nil, err
		}
		versions = append(versions, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return versions, nil
}

// DefaultObservationVersionPageSize is the bound applied to a single history
// page when the caller does not choose a limit; MCP include_history renders
// exactly this many most recent versions per call.
const DefaultObservationVersionPageSize = 50

// MaxObservationVersionPageSize caps a caller-supplied history page so one
// bounded read stays resource-safe no matter how many snapshots are stored.
const MaxObservationVersionPageSize = 100

// ObservationVersionPage is one bounded page of an observation's captured
// version history, oldest first (ascending version numbers), plus the truthful
// total count of stored versions and a continuation cursor when older versions
// remain beyond the page.
type ObservationVersionPage struct {
	Versions []ObservationVersion
	Total    int
	HasMore  bool
	// NextCursor is the oldest version in Versions when HasMore is true: pass
	// it as the cursor argument to fetch the next (older) page.
	NextCursor int64
}

// GetObservationVersionPage returns one bounded page of an observation's
// version history, oldest first (ascending version number) so rendering stays
// chronological. Cursor 0 starts from the most recent versions; a cursor from a
// previous page's NextCursor (set only when HasMore is true) fetches the older
// page continuing before it. Total is the full stored count and is truthful
// even when the page is truncated. Versions survive soft deletes and a missing
// or untouched observation yields an empty page with Total 0, never an error.
//
// limit must be between 1 and MaxObservationVersionPageSize; cursor must be
// non-negative.
func (s *Store) GetObservationVersionPage(id int64, limit int, cursor int64) (ObservationVersionPage, error) {
	if limit < 1 || limit > MaxObservationVersionPageSize {
		return ObservationVersionPage{}, fmt.Errorf("GetObservationVersionPage: limit must be between 1 and %d", MaxObservationVersionPageSize)
	}
	if cursor < 0 {
		return ObservationVersionPage{}, fmt.Errorf("GetObservationVersionPage: cursor must be non-negative")
	}

	// Run the count and the page query inside one read transaction: a
	// concurrent version capture or hard delete can otherwise commit between
	// the two reads and leave Total, Versions, or HasMore mutually
	// inconsistent. The tx connection is shared, so the count rows are closed
	// once their value is read and before the page query starts.
	tx, err := s.beginTxHook()
	if err != nil {
		return ObservationVersionPage{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// Truthful total: the page count is the full stored count and never shrinks
	// when a page only carries the most recent versions.
	page := ObservationVersionPage{}
	totalRows, err := s.queryItHook(tx,
		`SELECT COUNT(*) FROM observation_versions WHERE observation_id = ?`, id,
	)
	if err != nil {
		return page, err
	}
	if totalRows.Next() {
		if err := totalRows.Scan(&page.Total); err != nil {
			return page, closeRowsWithError(totalRows, err)
		}
	}
	if err := closeRowsWithError(totalRows, totalRows.Err()); err != nil {
		return page, err
	}

	// Fetch limit+1 rows newest first: the extra row is discarded only to prove
	// whether an older page still exists, so HasMore is exact and never guessed.
	query := `SELECT id, observation_id, ifnull(title, ''), content, version, ifnull(created_at, '')
		 FROM observation_versions WHERE observation_id = ?`
	args := []any{id}
	if cursor > 0 {
		query += ` AND version < ?`
		args = append(args, cursor)
	}
	query += ` ORDER BY version DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := s.queryItHook(tx, query, args...)
	if err != nil {
		return page, err
	}
	defer func() { _ = rows.Close() }()

	fetched := make([]ObservationVersion, 0, limit+1)
	for rows.Next() {
		var v ObservationVersion
		if err := rows.Scan(&v.ID, &v.ObservationID, &v.Title, &v.Content, &v.Version, &v.CreatedAt); err != nil {
			return page, err
		}
		fetched = append(fetched, v)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}

	if len(fetched) > limit {
		page.HasMore = true
		fetched = fetched[:limit]
	}
	page.Versions = reverseObservationVersions(fetched)
	if page.HasMore {
		// Versions is ascending (oldest first): the continuation cursor is the
		// oldest version shown on this page, so the next page reads strictly
		// older versions (version < cursor) without re-shipping this page.
		oldest := page.Versions[0]
		page.NextCursor = int64(oldest.Version)
	}
	if err := s.commitHook(tx); err != nil {
		return page, err
	}
	return page, nil
}

// reverseObservationVersions returns versions in ascending version order. The
// page query fetches newest first so the bounded page reads chronologically.
func reverseObservationVersions(versions []ObservationVersion) []ObservationVersion {
	reversed := make([]ObservationVersion, len(versions))
	for i, v := range versions {
		reversed[len(versions)-1-i] = v
	}
	return reversed
}

// getObservationIncludingDeletedTx is reserved for explicit destructive paths.
// Ordinary reads and mutations must use getObservationTx so soft-deleted rows stay hidden.
func (s *Store) getObservationIncludingDeletedTx(tx *sql.Tx, id int64) (*Observation, error) {
	row := tx.QueryRow(
		`SELECT `+observationSelectColumns+`
		 FROM observations WHERE id = ?`, id,
	)
	var o Observation
	if err := scanObservationRow(row, &o); err != nil {
		return nil, err
	}
	return &o, nil
}

func (s *Store) getObservationBySyncIDTx(tx *sql.Tx, syncID string, includeDeleted bool) (*Observation, error) {
	query := `SELECT ` + observationSelectColumns + `
		 FROM observations WHERE sync_id = ?`
	if !includeDeleted {
		query += ` AND deleted_at IS NULL`
	}
	query += ` ORDER BY id DESC LIMIT 1`
	row := tx.QueryRow(query, syncID)
	var o Observation
	if err := scanObservationRow(row, &o); err != nil {
		return nil, err
	}
	return &o, nil
}

func observationPayloadFromObservation(obs *Observation) syncObservationPayload {
	// Missing dates carry no clear intent. MarkReviewed emits an explicit null
	// only when it actually removes a previously stored review date.
	var reviewAfter json.RawMessage
	if obs.ReviewAfter != nil {
		reviewAfter, _ = json.Marshal(obs.ReviewAfter)
	}
	return syncObservationPayload{
		SyncID:             obs.SyncID,
		SessionID:          obs.SessionID,
		Type:               obs.Type,
		Title:              obs.Title,
		Content:            obs.Content,
		ToolName:           obs.ToolName,
		Project:            obs.Project,
		Scope:              obs.Scope,
		Org:                obs.Org,
		TopicKey:           obs.TopicKey,
		RevisionCount:      obs.RevisionCount,
		DuplicateCount:     obs.DuplicateCount,
		LastSeenAt:         obs.LastSeenAt,
		ReviewAfter:        reviewAfter,
		SupersededBySyncID: obs.SupersededBySyncID,
		CreatedAt:          obs.CreatedAt,
		UpdatedAt:          obs.UpdatedAt,
	}
}

// applySessionPayloadTx upserts a pulled session with the same directory
// completion CASE as createSessionTx/startSessionTx: an existing concrete
// directory is preserved (a later blank payload cannot erase it) and an
// existing blank adopts an incoming concrete value. Cloud chunks pass the strict
// directory validation; a per-mutation Cloud pull may carry a present blank
// string, which leaves an existing concrete directory untouched.
func (s *Store) applySessionPayloadTx(tx *sql.Tx, payload syncSessionPayload) error {
	if err := validateSessionID(payload.ID); err != nil {
		return err
	}
	if isSessionDeletePayload(payload) {
		return s.applySessionDeleteTx(tx, payload)
	}
	if strings.TrimSpace(payload.OwnershipMode) != "" && !validSessionOwnershipMode(payload.OwnershipMode) {
		return fmt.Errorf("%w %q", ErrInvalidSessionOwnershipMode, payload.OwnershipMode)
	}
	_, err := s.execHook(tx,
		`INSERT INTO sessions (id, project, ownership_mode, directory, started_at, ended_at, summary)
		 VALUES (?, ?, COALESCE(?, 'shared'), ?, COALESCE(NULLIF(?, ''), datetime('now')), ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   project = CASE WHEN sessions.ownership_mode = 'project_owned' THEN sessions.project ELSE excluded.project END,
		   ownership_mode = CASE
		     WHEN sessions.ownership_mode = 'project_owned' OR excluded.ownership_mode IS NULL THEN sessions.ownership_mode
		     ELSE excluded.ownership_mode END,
		   directory = CASE WHEN trim(sessions.directory, ?) = '' THEN excluded.directory ELSE sessions.directory END,
		   started_at = COALESCE(NULLIF(excluded.started_at, ''), sessions.started_at),
		   ended_at = COALESCE(excluded.ended_at, sessions.ended_at),
		   summary = COALESCE(excluded.summary, sessions.summary)`,
		payload.ID, payload.Project, nullableOwnershipMode(payload.OwnershipMode), payload.Directory, strings.TrimSpace(payload.StartedAt), payload.EndedAt, payload.Summary, sqlWhitespaceTrimSet,
	)
	if err != nil {
		return err
	}
	return s.clearSyncDeleteTombstoneForUpsertTx(tx, SyncEntitySession, payload.ID)
}

func isSessionDeletePayload(payload syncSessionPayload) bool {
	if payload.Deleted || payload.HardDelete {
		return true
	}
	if payload.DeletedAt == nil {
		return false
	}
	return strings.TrimSpace(*payload.DeletedAt) != ""
}

func (s *Store) applySessionDeleteTx(tx *sql.Tx, payload syncSessionPayload) error {
	sessionID := payload.ID
	if err := validateSessionID(sessionID); err != nil {
		return err
	}
	if _, err := s.execHook(tx, `DELETE FROM user_prompts WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	_, err := s.execHook(tx, `DELETE FROM sessions WHERE id = ?`, sessionID)
	return err
}

// isBlankSessionID is the single authority on what "blank session identity"
// means. Everything else — the Go guards and the SQL predicates built from
// sqlWhitespaceTrimSet — must agree with it byte for byte.
func isBlankSessionID(id string) bool {
	return strings.TrimSpace(id) == ""
}

func validateSessionID(id string) error {
	if isBlankSessionID(id) {
		return ErrSessionIDRequired
	}
	return nil
}

// sqlWhitespaceTrimSet holds every rune strings.TrimSpace strips, so a SQL
// predicate can express exactly the rule isBlankSessionID applies in Go.
//
// SQLite's one-argument trim(X) only strips U+0020. Relying on it split the
// blank rule in two: a tab-, newline-, or CR-only legacy identity looked
// non-blank to SQL and blank to Go, so doctor's source-row scan skipped the
// corrupt row while the backfill SELECT kept it and enqueueSyncMutationTx then
// aborted the whole transaction, rolling back every valid session batched with
// it. Pass this value as the second argument of SQLite's trim(X, Y) — see
// sqlSessionIDBlank / sqlSessionIDNotBlank — to keep both sides on one rule.
var sqlWhitespaceTrimSet = buildSQLWhitespaceTrimSet()

func buildSQLWhitespaceTrimSet() string {
	var b strings.Builder
	appendRange := func(lo, hi, stride rune) {
		for r := lo; r <= hi; r += stride {
			b.WriteRune(r)
		}
	}
	for _, r := range unicode.White_Space.R16 {
		appendRange(rune(r.Lo), rune(r.Hi), rune(r.Stride))
	}
	for _, r := range unicode.White_Space.R32 {
		appendRange(rune(r.Lo), rune(r.Hi), rune(r.Stride))
	}
	return b.String()
}

// sqlSessionIDBlank and sqlSessionIDNotBlank render the blank-identity
// predicate for a session-identity column. Both expect sqlWhitespaceTrimSet to
// be bound as the next positional argument of the enclosing statement.
func sqlSessionIDBlank(column string) string {
	return "trim(" + column + ", ?) = ''"
}

func sqlSessionIDNotBlank(column string) string {
	return "trim(" + column + ", ?) != ''"
}

func validateSessionMutationIdentity(payloadID, entityKey string) error {
	if err := validateSessionID(payloadID); err != nil {
		return fmt.Errorf("session mutation payload id: %w", err)
	}
	if err := validateSessionID(entityKey); err != nil {
		return fmt.Errorf("session mutation entity_key: %w", err)
	}
	if payloadID != entityKey {
		return fmt.Errorf("session mutation entity_key %q does not match payload id %q", entityKey, payloadID)
	}
	return nil
}

func (s *Store) applyObservationUpsertTx(tx *sql.Tx, payload syncObservationPayload) error {
	if err := requirePulledParentSessionTx(tx, payload.SessionID); err != nil {
		return err
	}
	revisionCount := maxInt(payload.RevisionCount, 1)
	duplicateCount := maxInt(payload.DuplicateCount, 1)
	createdAt := strings.TrimSpace(payload.CreatedAt)
	updatedAt := strings.TrimSpace(payload.UpdatedAt)
	if createdAt == "" {
		createdAt = Now()
	}
	if updatedAt == "" {
		updatedAt = createdAt
	}

	var reviewAfter *string
	if len(payload.ReviewAfter) > 0 {
		if err := json.Unmarshal(payload.ReviewAfter, &reviewAfter); err != nil {
			return fmt.Errorf("decode review_after: %w", err)
		}
		if reviewAfter != nil {
			if _, err := parseObservationTime(*reviewAfter); err != nil {
				return fmt.Errorf("invalid review_after: %w", err)
			}
		}
	}

	existing, err := s.getObservationBySyncIDTx(tx, payload.SyncID, true)
	if err == sql.ErrNoRows {
		if len(payload.ReviewAfter) == 0 {
			if months, ok := legacySyncReviewAfterMonths[payload.Type]; ok {
				created, parseErr := parseObservationTime(createdAt)
				if parseErr != nil {
					return fmt.Errorf("derive review_after from created_at: %w", parseErr)
				}
				date := created.AddDate(0, months, 0).Format("2006-01-02 15:04:05")
				reviewAfter = &date
			}
		}
		_, err = s.execHook(tx,
			`INSERT INTO observations (sync_id, session_id, type, title, content, tool_name, project, scope, org, topic_key, normalized_hash, revision_count, duplicate_count, last_seen_at, review_after, created_at, updated_at, deleted_at)
			 VALUES (?, ?, ?, ?, ?, ?, CAST(? AS TEXT), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)`,
			payload.SyncID,
			payload.SessionID,
			payload.Type,
			payload.Title,
			payload.Content,
			payload.ToolName,
			payload.Project,
			normalizeScope(payload.Scope),
			payload.Org,
			payload.TopicKey,
			hashNormalized(payload.Content),
			revisionCount,
			duplicateCount,
			payload.LastSeenAt,
			reviewAfter,
			createdAt,
			updatedAt,
		)
		if err != nil {
			return err
		}
		if err := s.preserveObservationProvenanceTx(tx, payload.SyncID, payload.SupersededBySyncID); err != nil {
			return err
		}
		return s.clearSyncDeleteTombstoneForUpsertTx(tx, SyncEntityObservation, payload.SyncID)
	}
	if err != nil {
		return err
	}

	if payload.RevisionCount <= 0 {
		revisionCount = maxInt(existing.RevisionCount, 1)
	}
	if payload.DuplicateCount <= 0 {
		duplicateCount = maxInt(existing.DuplicateCount, 1)
	}
	if payload.LastSeenAt == nil {
		payload.LastSeenAt = existing.LastSeenAt
	}
	if len(payload.ReviewAfter) == 0 {
		reviewAfter = existing.ReviewAfter
	}
	if strings.TrimSpace(payload.CreatedAt) == "" {
		createdAt = existing.CreatedAt
	}
	if strings.TrimSpace(payload.UpdatedAt) == "" {
		updatedAt = existing.UpdatedAt
	}
	// A payload from before org existed (#776) omits the field entirely,
	// decoding to nil — preserve the existing org rather than clobbering it
	// with NULL. A payload that carries org (including an explicit empty
	// string) always wins, same as every other field here.
	if payload.Org == nil {
		payload.Org = existing.Org
	}

	_, err = s.execHook(tx,
		`UPDATE observations
		 SET session_id = ?, type = ?, title = ?, content = ?, tool_name = ?, project = CAST(? AS TEXT), scope = ?, org = ?, topic_key = ?, normalized_hash = ?, revision_count = ?, duplicate_count = ?, last_seen_at = ?, review_after = ?, created_at = ?, updated_at = ?, deleted_at = NULL
		 WHERE id = ?`,
		payload.SessionID,
		payload.Type,
		payload.Title,
		payload.Content,
		payload.ToolName,
		payload.Project,
		normalizeScope(payload.Scope),
		payload.Org,
		payload.TopicKey,
		hashNormalized(payload.Content),
		revisionCount,
		duplicateCount,
		payload.LastSeenAt,
		reviewAfter,
		createdAt,
		updatedAt,
		existing.ID,
	)
	if err != nil {
		return err
	}
	if err := s.preserveObservationProvenanceTx(tx, payload.SyncID, payload.SupersededBySyncID); err != nil {
		return err
	}
	return s.clearSyncDeleteTombstoneForUpsertTx(tx, SyncEntityObservation, payload.SyncID)
}

func (s *Store) applyObservationDeleteTx(tx *sql.Tx, payload syncObservationPayload) error {
	existing, err := s.getObservationBySyncIDTx(tx, payload.SyncID, true)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if payload.HardDelete {
		_, err = s.execHook(tx, `DELETE FROM observations WHERE id = ?`, existing.ID)
		return err
	}
	deletedAt := payload.DeletedAt
	updatedAt := strings.TrimSpace(payload.UpdatedAt)
	if deletedAt == nil {
		now := Now()
		deletedAt = &now
		if updatedAt == "" {
			updatedAt = now
		}
	}
	if updatedAt == "" {
		updatedAt = *deletedAt
	}
	_, err = s.execHook(tx,
		`UPDATE observations SET deleted_at = ?, updated_at = ?, superseded_by_sync_id = COALESCE(NULLIF(?, ''), superseded_by_sync_id) WHERE id = ?`,
		deletedAt, updatedAt, payload.SupersededBySyncID, existing.ID,
	)
	return err
}

func (s *Store) applyPromptUpsertTx(tx *sql.Tx, payload syncPromptPayload) error {
	var tombstoneDeletedAt string
	var deletedInboxID string
	err := tx.QueryRow(`SELECT deleted_at, ifnull(source_inbox_id, '') FROM prompt_tombstones WHERE sync_id = ?`, payload.SyncID).Scan(&tombstoneDeletedAt, &deletedInboxID)
	if err == nil && deletedInboxID != "" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && isStalePromptUpsert(payload, tombstoneDeletedAt) {
		return nil
	}
	if payload.SourceInboxID != "" {
		deleted, lookupErr := promptInboxDeletedTx(tx, payload.SessionID, payload.SourceInboxID)
		if lookupErr != nil {
			return lookupErr
		}
		if deleted {
			return nil
		}
	}
	if err := requirePulledParentSessionTx(tx, payload.SessionID); err != nil {
		return err
	}
	if err == nil {
		if _, err := s.execHook(tx, `DELETE FROM prompt_tombstones WHERE sync_id = ?`, payload.SyncID); err != nil {
			return err
		}
	}

	var existingID int64
	if payload.SourceInboxID != "" {
		var owner string
		err := tx.QueryRow(`SELECT sync_id FROM user_prompts WHERE session_id = ? AND source_inbox_id = ?`, payload.SessionID, payload.SourceInboxID).Scan(&owner)
		if err == nil && owner != payload.SyncID {
			return fmt.Errorf("prompt inbox identity conflict for session %q and inbox ID %q", payload.SessionID, payload.SourceInboxID)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	var existingSessionID, existingSourceInboxID string
	err = tx.QueryRow(`SELECT id, session_id, ifnull(source_inbox_id, '') FROM user_prompts WHERE sync_id = ? ORDER BY id DESC LIMIT 1`, payload.SyncID).Scan(&existingID, &existingSessionID, &existingSourceInboxID)
	if err == nil && existingSourceInboxID != "" && (existingSessionID != payload.SessionID || (payload.SourceInboxID != "" && existingSourceInboxID != payload.SourceInboxID)) {
		return fmt.Errorf("prompt inbox identity conflict for sync ID %q: existing session %q and inbox ID %q, received session %q and inbox ID %q", payload.SyncID, existingSessionID, existingSourceInboxID, payload.SessionID, payload.SourceInboxID)
	}
	if err == sql.ErrNoRows {
		if strings.TrimSpace(payload.CreatedAt) == "" {
			_, err = s.execHook(tx,
				`INSERT INTO user_prompts (sync_id, session_id, content, project, source_inbox_id) VALUES (?, ?, ?, ?, ?)`,
				payload.SyncID, payload.SessionID, payload.Content, payload.Project, nullableString(payload.SourceInboxID),
			)
		} else {
			_, err = s.execHook(tx,
				`INSERT INTO user_prompts (sync_id, session_id, content, project, created_at, source_inbox_id) VALUES (?, ?, ?, ?, ?, ?)`,
				payload.SyncID, payload.SessionID, payload.Content, payload.Project, payload.CreatedAt, nullableString(payload.SourceInboxID),
			)
		}
		return err
	}
	if err != nil {
		return err
	}
	_, err = s.execHook(tx,
		`UPDATE user_prompts
		 SET session_id = ?,
		     content = ?,
		     project = ?,
		     source_inbox_id = COALESCE(?, source_inbox_id),
		     created_at = CASE WHEN ? = '' THEN created_at ELSE ? END
		 WHERE id = ?`,
		payload.SessionID, payload.Content, payload.Project, nullableString(payload.SourceInboxID), strings.TrimSpace(payload.CreatedAt), payload.CreatedAt, existingID,
	)
	return err
}

func (s *Store) applyPromptDeleteTx(tx *sql.Tx, payload syncPromptPayload) error {
	if strings.TrimSpace(payload.SyncID) == "" {
		return nil
	}
	var sessionID, inboxID, promptProject string
	err := tx.QueryRow(`SELECT session_id, ifnull(source_inbox_id, ''), ifnull(project, '') FROM user_prompts WHERE sync_id = ?`, payload.SyncID).Scan(&sessionID, &inboxID, &promptProject)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if payload.SourceInboxID != "" && strings.TrimSpace(payload.SessionID) != "" {
		var otherID string
		lookupErr := tx.QueryRow(`SELECT sync_id FROM user_prompts WHERE session_id = ? AND source_inbox_id = ?`, payload.SessionID, payload.SourceInboxID).Scan(&otherID)
		if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
			return lookupErr
		}
		if lookupErr == nil && otherID != payload.SyncID {
			return fmt.Errorf("%w: delete prompt %q conflicts with inbox identity owned by %q", ErrPulledPromptIdentityInvalid, payload.SyncID, otherID)
		}
	}
	if err == nil {
		payload.SessionID = sessionID
		payload.SourceInboxID = inboxID
	}
	if payload.SourceInboxID != "" && strings.TrimSpace(payload.SessionID) == "" {
		return fmt.Errorf("%w: delete prompt %q: session id is required for source inbox id", ErrPulledPromptIdentityInvalid, payload.SyncID)
	}
	if payload.Project == nil || strings.TrimSpace(*payload.Project) == "" {
		owner := promptProject
		if strings.TrimSpace(owner) == "" {
			if err := tx.QueryRow(`SELECT ifnull(project, '') FROM prompt_tombstones WHERE sync_id = ?`, payload.SyncID).Scan(&owner); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if strings.TrimSpace(owner) == "" {
			err := tx.QueryRow(`SELECT coalesce((SELECT nullif(project, '') FROM sessions WHERE id = ?), (SELECT project FROM sync_delete_tombstones WHERE entity = 'session' AND entity_key = ? AND active = 1), '')`, payload.SessionID, payload.SessionID).Scan(&owner)
			if err != nil {
				return err
			}
		}
		payload.Project = nullableString(owner)
	}
	if _, err := s.execHook(tx, `DELETE FROM user_prompts WHERE sync_id = ?`, payload.SyncID); err != nil {
		return err
	}
	deletedAt := payload.DeletedAt
	if deletedAt == nil || strings.TrimSpace(*deletedAt) == "" {
		now := Now()
		deletedAt = &now
	}
	return s.recordPromptTombstoneTx(tx, payload.SyncID, payload.SessionID, payload.Project, payload.SourceInboxID, *deletedAt)
}

func isStalePromptUpsert(payload syncPromptPayload, tombstoneDeletedAt string) bool {
	upsertTime := normalizeComparableTimestamp(payload.CreatedAt)
	tombstoneTime := normalizeComparableTimestamp(tombstoneDeletedAt)
	if upsertTime == "" || tombstoneTime == "" {
		return true
	}
	return upsertTime <= tombstoneTime
}

func normalizeComparableTimestamp(value string) string {
	parsed, err := parseObservationTime(value)
	if err != nil {
		return ""
	}
	return parsed.UTC().Format("2006-01-02 15:04:05.000000000")
}

func parseObservationTime(value string) (time.Time, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return time.Time{}, fmt.Errorf("empty timestamp")
	}
	formats := []string{"2006-01-02 15:04:05", time.RFC3339, time.RFC3339Nano, "2006-01-02"}
	for _, layout := range formats {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unsupported timestamp %q", value)
}

type observationScanner interface {
	Scan(dest ...any) error
}

func scanObservationRow(scanner observationScanner, o *Observation) error {
	return scanner.Scan(
		&o.ID, &o.SyncID, &o.SessionID, &o.Type, &o.Title, &o.Content,
		&o.ToolName, &o.Project, &o.Scope, &o.Org, &o.TopicKey, &o.RevisionCount, &o.DuplicateCount, &o.LastSeenAt, &o.ReviewAfter,
		&o.Pinned, &o.CreatedAt, &o.UpdatedAt, &o.DeletedAt, &o.SupersededBySyncID,
	)
}

func scanSearchPreviewRow(scanner observationScanner, r *SearchPreviewResult, withRank bool) error {
	dest := []any{
		&r.ID, &r.SyncID, &r.Type, &r.Title, &r.Preview, &r.Truncated,
		&r.Project, &r.TopicKey, &r.Scope, &r.Org, &r.ReviewAfter, &r.Pinned, &r.CreatedAt,
	}
	if withRank {
		dest = append(dest, &r.Rank)
	}
	return scanner.Scan(dest...)
}

func (s *Store) queryObservations(query string, args ...any) ([]Observation, error) {
	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []Observation
	for rows.Next() {
		var o Observation
		if err := scanObservationRow(rows, &o); err != nil {
			return nil, err
		}
		results = append(results, o)
	}
	return results, rows.Err()
}

type migrationColumn struct {
	name       string
	definition string
}

// addColumnsIfNotExists reads schema once per ordered migration batch. The set
// is invocation-local: later batches re-read schema after intervening rebuilds.
func (s *Store) addColumnsIfNotExists(tableName string, columns ...migrationColumn) error {
	if len(columns) == 0 {
		return nil
	}
	rows, err := s.queryItHook(s.db, fmt.Sprintf("PRAGMA table_info(%s)", tableName))
	if err != nil {
		return err
	}

	existing := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var defaultValue any
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			return closeRowsWithError(rows, err)
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	for _, column := range columns {
		if existing[column.name] {
			continue
		}
		if _, err := s.db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", tableName, column.name, column.definition)); err != nil {
			return err
		}
		existing[column.name] = true
	}
	return nil
}

func (s *Store) migrateSyncChunksTable() error {
	rows, err := s.queryItHook(s.db, "PRAGMA table_info(sync_chunks)")
	if err != nil {
		return err
	}

	hasTargetKey := false
	targetKeyPK := 0
	chunkIDPK := 0
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var defaultValue any
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			return closeRowsWithError(rows, err)
		}
		switch name {
		case "target_key":
			hasTargetKey = true
			targetKeyPK = pk
		case "chunk_id":
			chunkIDPK = pk
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	// Already migrated: composite PK (target_key, chunk_id).
	if hasTargetKey && targetKeyPK == 1 && chunkIDPK == 2 {
		return nil
	}

	tx, err := s.beginTxHook()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := s.execHook(tx, `
		CREATE TABLE IF NOT EXISTS sync_chunks_new (
			target_key  TEXT NOT NULL DEFAULT 'local',
			chunk_id    TEXT NOT NULL,
			imported_at TEXT NOT NULL DEFAULT (datetime('now')),
			PRIMARY KEY (target_key, chunk_id)
		)
	`); err != nil {
		return err
	}

	if hasTargetKey {
		if _, err := s.execHook(tx, `
			INSERT OR IGNORE INTO sync_chunks_new (target_key, chunk_id, imported_at)
			SELECT CASE
				WHEN trim(ifnull(target_key, '')) = '' THEN ?
				ELSE trim(target_key)
			END,
			chunk_id,
			imported_at
			FROM sync_chunks
		`, LocalChunkTargetKey); err != nil {
			return err
		}
	} else {
		if _, err := s.execHook(tx, `
			INSERT OR IGNORE INTO sync_chunks_new (target_key, chunk_id, imported_at)
			SELECT ?, chunk_id, imported_at
			FROM sync_chunks
		`, LocalChunkTargetKey); err != nil {
			return err
		}
	}

	if _, err := s.execHook(tx, `DROP TABLE sync_chunks`); err != nil {
		return err
	}
	if _, err := s.execHook(tx, `ALTER TABLE sync_chunks_new RENAME TO sync_chunks`); err != nil {
		return err
	}

	return s.commitHook(tx)
}

func (s *Store) migrateLegacyObservationsTable() error {
	rows, err := s.queryItHook(s.db, "PRAGMA table_info(observations)")
	if err != nil {
		return err
	}

	var hasID bool
	var idIsPrimaryKey bool
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var defaultValue any
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			return closeRowsWithError(rows, err)
		}
		if name == "id" {
			hasID = true
			idIsPrimaryKey = pk == 1
			break
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	if !hasID || idIsPrimaryKey {
		return nil
	}

	tx, err := s.beginTxHook()
	if err != nil {
		return fmt.Errorf("migrate legacy observations: begin tx: %w", err)
	}
	defer tx.Rollback()

	if _, err := s.execHook(tx, `
		CREATE TABLE observations_migrated (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			sync_id    TEXT,
			session_id TEXT    NOT NULL,
			type       TEXT    NOT NULL,
			title      TEXT    NOT NULL,
			content    TEXT    NOT NULL,
			tool_name  TEXT,
			project    TEXT,
			scope      TEXT    NOT NULL DEFAULT 'project',
			topic_key  TEXT,
			normalized_hash TEXT,
			revision_count INTEGER NOT NULL DEFAULT 1,
			duplicate_count INTEGER NOT NULL DEFAULT 1,
			last_seen_at TEXT,
			pinned     BOOLEAN NOT NULL DEFAULT 0,
			created_at TEXT    NOT NULL DEFAULT (datetime('now')),
			updated_at TEXT    NOT NULL DEFAULT (datetime('now')),
			deleted_at TEXT,
			-- org (#776) is declared so the rebuilt table carries the column, but
			-- it is NOT copied from the source: this rebuild only fires for
			-- pre-org "id INT" schemas whose rows all predate org (always NULL),
			-- and the source may not have the column at all when this runs in
			-- isolation. It stays NULL for every migrated row, as it must.
			org TEXT,
			FOREIGN KEY (session_id) REFERENCES sessions(id)
		);
	`); err != nil {
		return fmt.Errorf("migrate legacy observations: create table: %w", err)
	}

	if _, err := s.execHook(tx, `
		INSERT INTO observations_migrated (
			id, sync_id, session_id, type, title, content, tool_name, project,
			scope, topic_key, normalized_hash, revision_count, duplicate_count,
			last_seen_at, pinned, created_at, updated_at, deleted_at
		)
		SELECT
			CASE
				WHEN id IS NULL THEN NULL
				WHEN ROW_NUMBER() OVER (PARTITION BY id ORDER BY rowid) = 1 THEN CAST(id AS INTEGER)
				ELSE NULL
			END,
			'obs-' || lower(hex(randomblob(16))),
			session_id,
			COALESCE(NULLIF(type, ''), 'manual'),
			COALESCE(NULLIF(title, ''), 'Untitled observation'),
			COALESCE(content, ''),
			tool_name,
			project,
			CASE WHEN scope IS NULL OR scope = '' THEN 'project' ELSE scope END,
			NULLIF(topic_key, ''),
			normalized_hash,
			CASE WHEN revision_count IS NULL OR revision_count < 1 THEN 1 ELSE revision_count END,
			CASE WHEN duplicate_count IS NULL OR duplicate_count < 1 THEN 1 ELSE duplicate_count END,
			last_seen_at,
			0,
			COALESCE(NULLIF(created_at, ''), datetime('now')),
			COALESCE(NULLIF(updated_at, ''), NULLIF(created_at, ''), datetime('now')),
			deleted_at
		FROM observations
		ORDER BY rowid;
	`); err != nil {
		return fmt.Errorf("migrate legacy observations: copy rows: %w", err)
	}

	if _, err := s.execHook(tx, "DROP TABLE observations"); err != nil {
		return fmt.Errorf("migrate legacy observations: drop old table: %w", err)
	}

	if _, err := s.execHook(tx, "ALTER TABLE observations_migrated RENAME TO observations"); err != nil {
		return fmt.Errorf("migrate legacy observations: rename table: %w", err)
	}

	if _, err := s.execHook(tx, `
		DROP TRIGGER IF EXISTS obs_fts_insert;
		DROP TRIGGER IF EXISTS obs_fts_update;
		DROP TRIGGER IF EXISTS obs_fts_delete;
		DROP TABLE IF EXISTS observations_fts;
		CREATE VIRTUAL TABLE observations_fts USING fts5(
			title,
			content,
			tool_name,
			type,
			project,
			topic_key,
			content='observations',
			content_rowid='id'
		);
		INSERT INTO observations_fts(rowid, title, content, tool_name, type, project, topic_key)
		SELECT id, title, content, tool_name, type, project, topic_key
		FROM observations
		WHERE deleted_at IS NULL;
	`); err != nil {
		return fmt.Errorf("migrate legacy observations: rebuild fts: %w", err)
	}

	if err := s.commitHook(tx); err != nil {
		return fmt.Errorf("migrate legacy observations: commit: %w", err)
	}

	return nil
}

func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func truncate(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "..."
}

func normalizeScope(scope string) string {
	v := strings.TrimSpace(strings.ToLower(scope))
	switch v {
	case "personal", "global":
		return v
	default:
		return "project"
	}
}

// NormalizeProject applies canonical project name normalization:
// Unicode NFC + lowercase + trim whitespace + collapse consecutive hyphens/underscores.
// Returns the normalized name and a warning message if the name was changed
// (empty string if no change was needed).
// Exported so MCP and CLI handlers can surface the warning to users.
func NormalizeProject(project string) (normalized string, warning string) {
	if project == "" {
		return "", ""
	}
	n := projectpkg.CanonicalizeProjectName(project)
	if n == project {
		return n, ""
	}
	return n, fmt.Sprintf("⚠️ Project name normalized: %q → %q", project, n)
}

// SuggestTopicKey generates a stable topic key suggestion from type/title/content.
// It infers a topic family (e.g. architecture/*, bug/*) and then appends
// a normalized segment from title/content for stable cross-session keys.
func SuggestTopicKey(typ, title, content string) string {
	family := inferTopicFamily(typ, title, content)
	segmentSource := stripPrivateTags(title)
	segment := normalizeTopicSegment(segmentSource)

	if segment == "" {
		words := strings.Fields(stripPrivateTags(content))
		if len(words) > 8 {
			words = words[:8]
		}
		segmentSource = strings.Join(words, " ")
		segment = normalizeTopicSegment(segmentSource)
	}

	if segment == "" {
		segment = "general"
	}

	if strings.HasPrefix(segment, family+"-") {
		segment = strings.TrimPrefix(segment, family+"-")
	}
	if segment == "" || segment == family {
		segment = "general"
	}

	segment = appendUnicodeTopicIdentity(segment, segmentSource, 120-len(family)-1)
	return family + "/" + segment
}

func inferTopicFamily(typ, title, content string) string {
	t := strings.TrimSpace(strings.ToLower(typ))
	switch t {
	case "architecture", "design", "adr", "refactor":
		return "architecture"
	case "bug", "bugfix", "fix", "incident", "hotfix":
		return "bug"
	case "decision":
		return "decision"
	case "pattern", "convention", "guideline":
		return "pattern"
	case "config", "setup", "infra", "infrastructure", "ci":
		return "config"
	case "discovery", "investigation", "root_cause", "root-cause":
		return "discovery"
	case "learning", "learn":
		return "learning"
	case "session_summary":
		return "session"
	}

	text := strings.ToLower(title + " " + content)
	if hasAny(text, "bug", "fix", "panic", "error", "crash", "regression", "incident", "hotfix") {
		return "bug"
	}
	if hasAny(text, "architecture", "design", "adr", "boundary", "hexagonal", "refactor") {
		return "architecture"
	}
	if hasAny(text, "decision", "tradeoff", "chose", "choose", "decide") {
		return "decision"
	}
	if hasAny(text, "pattern", "convention", "naming", "guideline") {
		return "pattern"
	}
	if hasAny(text, "config", "setup", "environment", "env", "docker", "pipeline") {
		return "config"
	}
	if hasAny(text, "discovery", "investigate", "investigation", "found", "root cause") {
		return "discovery"
	}
	if hasAny(text, "learned", "learning") {
		return "learning"
	}

	if t != "" && t != "manual" {
		return normalizeTopicSegment(t)
	}

	return "topic"
}

func hasAny(text string, words ...string) bool {
	for _, w := range words {
		if strings.Contains(text, w) {
			return true
		}
	}
	return false
}

// appendUnicodeTopicIdentity distinguishes automatic suggestions whose source
// contains characters normalizeTopicSegment cannot retain. It leaves ASCII-only
// suggestions unchanged and keeps the segment within the existing key limits.
func appendUnicodeTopicIdentity(segment, source string, maxLen int) string {
	for _, r := range source {
		if r <= unicode.MaxASCII {
			continue
		}
		hash := sha256.Sum256([]byte(source))
		suffix := "-u-" + hex.EncodeToString(hash[:6])
		if maxLen > 100 {
			maxLen = 100
		}
		if len(segment) > maxLen-len(suffix) {
			segment = segment[:maxLen-len(suffix)]
		}
		return segment + suffix
	}
	return segment
}

func normalizeTopicSegment(s string) string {
	v := strings.ToLower(strings.TrimSpace(s))
	if v == "" {
		return ""
	}
	re := regexp.MustCompile(`[^a-z0-9]+`)
	v = re.ReplaceAllString(v, " ")
	v = strings.Join(strings.Fields(v), "-")
	if len(v) > 100 {
		v = v[:100]
	}
	return v
}

func normalizeTopicKey(topic string) string {
	v := strings.TrimSpace(strings.ToLower(topic))
	if v == "" {
		return ""
	}
	v = strings.Join(strings.Fields(v), "-")
	if len(v) > 120 {
		v = v[:120]
	}
	return v
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func hashNormalized(content string) string {
	normalized := strings.ToLower(strings.Join(strings.Fields(content), " "))
	h := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(h[:])
}

func dedupeWindowExpression(window time.Duration) string {
	if window <= 0 {
		window = 15 * time.Minute
	}
	minutes := int(window.Minutes())
	if minutes < 1 {
		minutes = 1
	}
	return "-" + strconv.Itoa(minutes) + " minutes"
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func normalizeSyncTargetKey(targetKey string) string {
	if strings.TrimSpace(targetKey) == "" {
		return DefaultSyncTargetKey
	}
	return strings.TrimSpace(strings.ToLower(targetKey))
}

func normalizeChunkTargetKey(targetKey string) string {
	if strings.TrimSpace(targetKey) == "" {
		return LocalChunkTargetKey
	}
	return strings.TrimSpace(strings.ToLower(targetKey))
}

func newSyncID(prefix string) string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().UTC().UnixNano())
	}
	return prefix + "-" + hex.EncodeToString(b)
}

func normalizeExistingSyncID(existing, prefix string) string {
	if strings.TrimSpace(existing) != "" {
		return existing
	}
	return newSyncID(prefix)
}

// privateTagRegex matches one opening or closing private tag. Case-insensitive.
var privateTagRegex = regexp.MustCompile(`(?i)</?private>`)

// stripPrivateTags removes all <private>...</private> content from a string.
// This ensures sensitive information (API keys, passwords, personal data)
// is never persisted to the memory database. Nested blocks end at their outer
// closing tag. A loose opening tag redacts through the next closing tag only, so
// later public text is kept.
func stripPrivateTags(s string) string {
	var open []int
	var blocks [][2]int
	first := -1
	for _, tag := range privateTagRegex.FindAllStringIndex(s, -1) {
		if s[tag[0]+1] != '/' {
			open = append(open, tag[0])
			if first < 0 {
				first = tag[0]
			}
			continue
		}
		if len(open) == 0 {
			continue
		}
		start := open[len(open)-1]
		open = open[:len(open)-1]
		if first >= 0 {
			start = first
		}
		first = -1
		for len(blocks) > 0 && blocks[len(blocks)-1][1] > start {
			start = min(start, blocks[len(blocks)-1][0])
			blocks = blocks[:len(blocks)-1]
		}
		blocks = append(blocks, [2]int{start, tag[1]})
	}
	var b strings.Builder
	copied := 0
	for _, block := range blocks {
		b.WriteString(s[copied:block[0]])
		b.WriteString("[REDACTED]")
		copied = block[1]
	}
	b.WriteString(s[copied:])
	return strings.TrimSpace(b.String())
}

func validateFTSQueryLength(query string) error {
	if len(query) > maxFTSQueryBytes {
		return fmt.Errorf("%w: got %d bytes; maximum is %d bytes; shorten the query and retry", ErrFTSQueryTooLarge, len(query), maxFTSQueryBytes)
	}
	return nil
}

func validateShortTermFTSQuery(query string) error {
	if terms := len(searchTerms(query)); terms > maxFTSShortTermQueryTerms {
		return fmt.Errorf("%w: got %d terms; maximum is %d terms for short-term search; shorten the query and retry", ErrFTSQueryTooLarge, terms, maxFTSShortTermQueryTerms)
	}
	return nil
}

// sanitizeFTS wraps each word in quotes so FTS5 doesn't choke on special chars.
// "fix auth bug" → `"fix" "auth" "bug"`
func sanitizeFTS(query string) string {
	words := strings.Fields(query)
	for i, w := range words {
		// Strip existing quotes to avoid double-quoting
		w = strings.Trim(w, `"`)
		// Double interior double-quotes: FTS5 escapes a literal " inside a
		// quoted phrase by doubling it (""). Without this, `hello"world`
		// becomes `"hello"world"` — an unterminated string literal that crashes
		// the query with "SQL logic error: unterminated string". See #574.
		w = strings.ReplaceAll(w, `"`, `""`)
		words[i] = `"` + w + `"`
	}
	return strings.Join(words, " ")
}

// ─── Passive Capture ─────────────────────────────────────────────────────────

// PassiveCaptureParams holds the input for passive memory capture.
type PassiveCaptureParams struct {
	ProjectProvenance *ProjectProvenance `json:"project_provenance,omitempty"`
	SessionID         string             `json:"session_id"`
	Content           string             `json:"content"`
	Project           string             `json:"project,omitempty"`
	Source            string             `json:"source,omitempty"` // e.g. "subagent-stop", "session-end"
	Timings           *WriteTimings      `json:"-"`
}

// PassiveCaptureResult holds the output of passive memory capture.
type PassiveCaptureResult struct {
	Extracted  int `json:"extracted"`  // Total learnings found in text
	Saved      int `json:"saved"`      // New observations created
	Duplicates int `json:"duplicates"` // Skipped because already existed
}

// learningHeaderPattern matches section headers for learnings in both English and Spanish.
var learningHeaderPattern = regexp.MustCompile(
	`(?im)^#{2,3}\s+(?:Aprendizajes(?:\s+Clave)?|Key\s+Learnings?|Learnings?):?\s*$`,
)

const (
	minLearningLength = 20
	minLearningWords  = 4
)

// ExtractLearnings parses structured learning items from text.
// It looks for sections like "## Key Learnings:" or "## Aprendizajes Clave:"
// and extracts numbered (1. text) or bullet (- text) items.
// Returns learnings from the LAST matching section (most recent output).
func ExtractLearnings(text string) []string {
	matches := learningHeaderPattern.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}

	// Process sections in reverse — use first valid one (most recent)
	for i := len(matches) - 1; i >= 0; i-- {
		sectionStart := matches[i][1]
		sectionText := text[sectionStart:]

		// Cut off at next major section header
		if nextHeader := regexp.MustCompile(`\n#{1,3} `).FindStringIndex(sectionText); nextHeader != nil {
			sectionText = sectionText[:nextHeader[0]]
		}

		var learnings []string

		// Try numbered items: "1. text" or "1) text"
		numbered := regexp.MustCompile(`(?m)^\s*\d+[.)]\s+(.+)`).FindAllStringSubmatch(sectionText, -1)
		if len(numbered) > 0 {
			for _, m := range numbered {
				cleaned := cleanMarkdown(m[1])
				if len(cleaned) >= minLearningLength && len(strings.Fields(cleaned)) >= minLearningWords {
					learnings = append(learnings, cleaned)
				}
			}
		}

		// Fall back to bullet items: "- text" or "* text"
		if len(learnings) == 0 {
			bullets := regexp.MustCompile(`(?m)^\s*[-*]\s+(.+)`).FindAllStringSubmatch(sectionText, -1)
			for _, m := range bullets {
				cleaned := cleanMarkdown(m[1])
				if len(cleaned) >= minLearningLength && len(strings.Fields(cleaned)) >= minLearningWords {
					learnings = append(learnings, cleaned)
				}
			}
		}

		if len(learnings) > 0 {
			return learnings
		}
	}

	return nil
}

// cleanMarkdown strips basic markdown formatting and collapses whitespace.
func cleanMarkdown(text string) string {
	text = regexp.MustCompile(`\*\*([^*]+)\*\*`).ReplaceAllString(text, "$1") // bold
	text = regexp.MustCompile("`([^`]+)`").ReplaceAllString(text, "$1")       // inline code
	text = regexp.MustCompile(`\*([^*]+)\*`).ReplaceAllString(text, "$1")     // italic
	return strings.TrimSpace(strings.Join(strings.Fields(text), " "))
}

// passiveCaptureOrg returns the org label the captured project carries in
// .engram/config.json. Passive capture has no explicit org argument, so it
// resolves the label through the session's registered directory, the same
// source a normal save inherits from its working directory (#2511). An
// unresolvable session or directory leaves the org unset, keeping the previous
// no-org behavior for projects without a label.
func (s *Store) passiveCaptureOrg(sessionID string) string {
	session, err := s.GetSession(sessionID)
	if err != nil || session == nil || strings.TrimSpace(session.Directory) == "" {
		return ""
	}
	return strings.TrimSpace(s.InspectProject(session.Directory).Org)
}

// PassiveCapture extracts learnings from text and saves them as observations.
// It deduplicates against existing observations using content hash matching.
func (s *Store) PassiveCapture(p PassiveCaptureParams) (*PassiveCaptureResult, error) {
	if err := p.ProjectProvenance.Validate(); err != nil {
		return nil, err
	}
	// Normalize project name before storing
	p.Project, _ = NormalizeProject(p.Project)

	result := &PassiveCaptureResult{}

	learnings := ExtractLearnings(p.Content)
	result.Extracted = len(learnings)

	if len(learnings) == 0 {
		return result, nil
	}

	org := s.passiveCaptureOrg(p.SessionID)

	for _, learning := range learnings {
		// Check if this learning already exists (by content hash) within this project
		normHash := hashNormalized(learning)
		var existingID int64
		err := s.db.QueryRow(
			`SELECT id FROM observations
			 WHERE normalized_hash = ?
			   AND ifnull(project, '') = ifnull(?, '')
			   AND deleted_at IS NULL
			 LIMIT 1`,
			normHash, nullableString(p.Project),
		).Scan(&existingID)

		if err == nil {
			// Already exists — skip
			result.Duplicates++
			continue
		}

		// Keep the 60-byte title prefix on a complete UTF-8 boundary.
		title := learning
		if len(title) > 60 {
			title = truncateUTF8Prefix(title, 60) + "..."
		}

		_, err = s.AddObservation(AddObservationParams{
			ProjectProvenance: p.ProjectProvenance,
			SessionID:         p.SessionID,
			Type:              "passive",
			Title:             title,
			Content:           learning,
			Project:           p.Project,
			Scope:             "project",
			Org:               org,
			ToolName:          p.Source,
			Timings:           p.Timings,
		})
		if err != nil {
			return result, fmt.Errorf("passive capture save: %w", err)
		}
		result.Saved++
	}

	return result, nil
}

// ClassifyTool returns the observation type for a given tool name.
func ClassifyTool(toolName string) string {
	switch toolName {
	case "write", "edit", "patch":
		return "file_change"
	case "bash":
		return "command"
	case "read", "view":
		return "file_read"
	case "grep", "glob", "ls":
		return "search"
	default:
		return "tool_use"
	}
}

// Now returns the current time formatted for SQLite with persisted generation precision.
func Now() string {
	return time.Now().UTC().Format("2006-01-02 15:04:05.000000000")
}

// ─── Test-accessor helpers (REQ-009 / Phase G integration tests) ──────────────

// CountRelationSyncMutations returns the number of sync_mutations rows whose
// entity is NOT 'session', 'observation', or 'prompt'. Used by integration
// tests to verify the enrollment gate: an UNENROLLED project must never enqueue
// relation sync mutations (the enqueue in JudgeBySemantic/JudgeRelation is
// guarded by an enrollment check). The test that calls this uses an unenrolled
// store, so the count must remain zero.
//
// Note: relation sync mutations ARE valid for enrolled projects (#313/#379/#383
// enabled cloud relation sync; #496 extends it with backfill). This function
// is not a blanket "relations are local-only" check — it is an enrollment-gate
// regression guard scoped to the unenrolled test context that uses it.
func (s *Store) CountRelationSyncMutations() (int, error) {
	var count int
	err := s.db.QueryRow(`
		SELECT count(*)
		FROM sync_mutations
		WHERE entity NOT IN ('session', 'observation', 'prompt')
	`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("CountRelationSyncMutations: %w", err)
	}
	return count, nil
}

// ─── Phase E: sync_apply_deferred helpers ────────────────────────────────────

// ReplayDeferredResult holds counts returned by ReplayDeferred.
type ReplayDeferredResult struct {
	Retried   int
	Succeeded int
	Failed    int
	Dead      int
}

// ReplayDeferred retries every deferred row, including legacy-unscoped rows. It is
// reserved for deliberate administrative operations such as conflict recovery.
func (s *Store) ReplayDeferred() (ReplayDeferredResult, error) {
	return s.ReplayDeferredForScope("", "")
}

func (s *Store) ListDeferredProjectsForTarget(targetKey string) ([]string, error) {
	rows, err := s.db.Query(`
		SELECT DISTINCT project
		FROM sync_apply_deferred
		WHERE target_key = ?
		  AND scope_class = 'scoped'
		  AND apply_status = 'deferred'
		  AND project != ''
		ORDER BY project
	`, normalizeSyncTargetKey(targetKey))
	if err != nil {
		return nil, fmt.Errorf("ListDeferredProjectsForTarget: query: %w", err)
	}
	defer rows.Close()

	projects := make([]string, 0)
	for rows.Next() {
		var project string
		if err := rows.Scan(&project); err != nil {
			return nil, fmt.Errorf("ListDeferredProjectsForTarget: scan: %w", err)
		}
		projects = append(projects, project)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ListDeferredProjectsForTarget: rows: %w", err)
	}
	return projects, nil
}

// ReplayDeferredForScope retries deferred rows for one sync target and optional
// project. An empty project includes all safely target-scoped rows for that target;
// an empty target is reserved for ReplayDeferred's administrative global replay.
// Legacy-unscoped rows are excluded whenever a target or project scope is supplied.
//
// It retries rows with apply_status='deferred'
// (up to 50 per call, ordered by first_seen_at). For each row:
//   - Calls applyPulledMutationTx inside a transaction.
//   - On success: the apply itself deletes the deferred row (applyRelationUpsertTx
//     already includes DELETE FROM sync_apply_deferred on success path).
//   - On ErrRelationFKMissing or ErrRelationProjectMismatch: increments retry_count; if retry_count reaches 5,
//     marks apply_status='dead'. Otherwise updates last_error + last_attempted_at.
//   - On ErrApplyDead or other decode errors: marks apply_status='dead'.
//
// Dead rows are never retried. Idempotent: calling twice in one cycle does not
// double-retry because successful rows are deleted and failed rows update retry_count
// in place.
//
// Returns counts (retried, succeeded, failed, dead) for caller logging.
func (s *Store) ReplayDeferredForScope(targetKey, project string) (result ReplayDeferredResult, err error) {
	const limit = 50
	const deadThreshold = 5
	targetKey = strings.TrimSpace(targetKey)
	project, _ = NormalizeProject(strings.TrimSpace(project))

	query := `
		SELECT sync_id, entity, payload, entity_key, op, project, reason_code, retry_count
		FROM sync_apply_deferred
		WHERE apply_status = 'deferred'`
	args := []any{}
	if targetKey != "" {
		query += ` AND target_key = ? AND scope_class != 'legacy_unscoped'`
		args = append(args, normalizeSyncTargetKey(targetKey))
	}
	if project != "" {
		query += ` AND project = ? AND scope_class = 'scoped'`
		args = append(args, project)
	}
	query += ` ORDER BY first_seen_at LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return result, fmt.Errorf("ReplayDeferred: list deferred: %w", err)
	}

	type deferredRow struct {
		syncID     string
		entity     string
		payload    string
		entityKey  string
		op         string
		project    string
		reasonCode string
		retryCount int
	}

	var pending []deferredRow
	for rows.Next() {
		var r deferredRow
		if err := rows.Scan(&r.syncID, &r.entity, &r.payload, &r.entityKey, &r.op, &r.project, &r.reasonCode, &r.retryCount); err != nil {
			rows.Close()
			return result, fmt.Errorf("ReplayDeferred: scan: %w", err)
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return result, fmt.Errorf("ReplayDeferred: rows error: %w", err)
	}

	for _, row := range pending {
		result.Retried++
		// Rows written before entity_key and op were stored carry the mutation's
		// entity key as their row key and no operation, so fall back to those.
		entityKey := row.entityKey
		if entityKey == "" {
			entityKey = row.syncID
		}
		op := row.op
		if op == "" {
			op = SyncOpUpsert
		}
		outerProject := ""
		if row.reasonCode == relationDeferredOuterProjectAuthoritativeReasonCode {
			outerProject = row.project
		}
		mut := SyncMutation{
			Entity:    row.entity,
			EntityKey: entityKey,
			Op:        op,
			Payload:   row.payload,
			Source:    SyncSourceRemote,
			TargetKey: targetKey,
			Project:   outerProject,
		}

		applyErr := s.withTx(func(tx *sql.Tx) error {
			return s.applyPulledMutationTx(tx, mut)
		})

		if applyErr == nil {
			// Relation applies remove their own retry row; observation and prompt
			// replay removes the exact deferred mutation after it succeeds.
			if _, err := s.execHook(s.db, `DELETE FROM sync_apply_deferred WHERE sync_id = ?`, row.syncID); err != nil {
				return result, fmt.Errorf("ReplayDeferred: remove applied row: %w", err)
			}
			result.Succeeded++
			log.Printf("[store] replayDeferred: applied sync_id=%s", row.syncID)
			continue
		}

		// Classify the error and update the deferred row.
		newRetry := row.retryCount + 1
		var newStatus string
		if (errors.Is(applyErr, ErrRelationFKMissing) || errors.Is(applyErr, ErrRelationProjectMismatch) || errors.Is(applyErr, errPulledParentSessionMissing)) && newRetry < deadThreshold {
			// Still retryable.
			newStatus = "deferred"
			result.Failed++
		} else {
			// Dead: either retry cap reached or non-retryable error.
			newStatus = "dead"
			result.Dead++
			log.Printf("[store] replayDeferred: marking dead sync_id=%s retry_count=%d err=%v",
				row.syncID, newRetry, applyErr)
		}

		if _, uErr := s.db.Exec(`
			UPDATE sync_apply_deferred
			SET retry_count = ?, apply_status = ?, last_error = ?, last_attempted_at = datetime('now')
			WHERE sync_id = ?
		`, newRetry, newStatus, applyErr.Error(), row.syncID); uErr != nil {
			log.Printf("[store] replayDeferred: update row sync_id=%s: %v", row.syncID, uErr)
		}
	}

	return result, nil
}

// RearmEligibleDeadRelationsForScope gives a retry-cap dead relation one fresh
// replay window only when its original retryable mutation is now satisfiable in
// this exact target/project scope. Terminal dead evidence is deliberately left
// untouched: malformed payloads, mismatched identities, unsupported operations,
// hash-keyed rows, session dead letters, and non-FK failures cannot satisfy every
// eligibility predicate below.
func (s *Store) RearmEligibleDeadRelationsForScope(targetKey, project string) (int, error) {
	const deadThreshold = 5
	targetKey = normalizeSyncTargetKey(targetKey)
	project, _ = NormalizeProject(strings.TrimSpace(project))
	if project == "" {
		return 0, nil
	}

	rows, err := s.db.Query(`
		SELECT sync_id, payload, entity_key, op, reason_code, payload_sync_id
		FROM sync_apply_deferred
		WHERE target_key = ?
		  AND project = ?
		  AND scope_class = 'scoped'
		  AND entity = ?
		  AND apply_status = 'dead'
		  AND retry_count = ?
		  AND last_error IN (?, ?)
		  AND sync_id = payload_sync_id
		  AND entity_key = payload_sync_id
		  AND op = ?
		ORDER BY first_seen_at
	`, targetKey, project, SyncEntityRelation, deadThreshold, ErrRelationFKMissing.Error(), ErrRelationProjectMismatch.Error(), SyncOpUpsert)
	if err != nil {
		return 0, fmt.Errorf("rearm eligible dead relations: list: %w", err)
	}
	type deadRow struct {
		syncID, payload, entityKey, op, reasonCode string
	}
	var candidates []deadRow
	for rows.Next() {
		var row deadRow
		var payloadSyncID string
		if err := rows.Scan(&row.syncID, &row.payload, &row.entityKey, &row.op, &row.reasonCode, &payloadSyncID); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("rearm eligible dead relations: scan: %w", err)
		}
		candidates = append(candidates, row)
	}
	// A driver iteration error stops rows.Next early; without this check the
	// candidates read before the error would be re-armed and the call would
	// report success over an incomplete eligible set.
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("rearm eligible dead relations: iterate: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("rearm eligible dead relations: close: %w", err)
	}

	rearmed := 0
	for _, row := range candidates {
		outerProject := ""
		if row.reasonCode == relationDeferredOuterProjectAuthoritativeReasonCode {
			outerProject = project
		}
		mutation := SyncMutation{
			Entity:    SyncEntityRelation,
			EntityKey: row.entityKey,
			Op:        row.op,
			Payload:   row.payload,
			TargetKey: targetKey,
			Project:   outerProject,
		}
		eligible, err := s.relationMutationSatisfiableForReplay(mutation)
		if err != nil {
			return rearmed, err
		}
		if !eligible {
			continue
		}
		result, err := s.db.Exec(`
			UPDATE sync_apply_deferred
			SET apply_status = 'deferred', retry_count = 0, last_attempted_at = datetime('now')
			WHERE sync_id = ?
			  AND target_key = ?
			  AND project = ?
			  AND scope_class = 'scoped'
			  AND entity = ?
			  AND apply_status = 'dead'
			  AND retry_count = ?
			  AND last_error IN (?, ?)
			  AND sync_id = payload_sync_id
			  AND entity_key = payload_sync_id
			  AND op = ?
		`, row.syncID, targetKey, project, SyncEntityRelation, deadThreshold, ErrRelationFKMissing.Error(), ErrRelationProjectMismatch.Error(), SyncOpUpsert)
		if err != nil {
			return rearmed, fmt.Errorf("rearm eligible dead relation %s: %w", row.syncID, err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return rearmed, fmt.Errorf("rearm eligible dead relation %s: rows affected: %w", row.syncID, err)
		}
		rearmed += int(changed)
	}
	return rearmed, nil
}

// relationMutationSatisfiableForReplay accepts only the same well-formed
// relation upsert identity that applyRelationUpsertTx would accept before its FK
// check, then checks both endpoints including tombstones.
func (s *Store) relationMutationSatisfiableForReplay(mutation SyncMutation) (bool, error) {
	if mutation.Entity != SyncEntityRelation || mutation.Op != SyncOpUpsert {
		return false, nil
	}
	var payload syncRelationPayload
	if err := decodeSyncPayload([]byte(mutation.Payload), &payload); err != nil {
		return false, nil
	}
	payload.SyncID = strings.TrimSpace(payload.SyncID)
	payload.SourceID = strings.TrimSpace(payload.SourceID)
	payload.TargetID = strings.TrimSpace(payload.TargetID)
	payload.Relation = strings.TrimSpace(payload.Relation)
	payload.JudgmentStatus = strings.TrimSpace(payload.JudgmentStatus)
	payload.Project, _ = NormalizeProject(strings.TrimSpace(payload.Project))
	if payload.SyncID == "" || payload.SourceID == "" || payload.TargetID == "" || payload.Relation == "" || payload.JudgmentStatus == "" || strings.TrimSpace(mutation.EntityKey) != payload.SyncID {
		return false, nil
	}
	outerProject, _ := NormalizeProject(strings.TrimSpace(mutation.Project))
	query, args, required := relationEndpointPredicate(payload.SourceID, payload.TargetID, payload.Project, outerProject)
	var count int
	if err := s.db.QueryRow(query, args...).Scan(&count); err != nil {
		return false, fmt.Errorf("rearm eligible dead relations: check endpoints: %w", err)
	}
	return count >= required, nil
}

// CountDeferredAndDead returns global administrative totals, including legacy
// unscoped rows that normal scoped imports intentionally leave untouched.
func (s *Store) CountDeferredAndDead() (deferred, dead int, err error) {
	return s.CountDeferredAndDeadForScope("", "")
}

// CountDeferredAndDeadForScope returns queue totals for an optional target and
// project. Scoped totals exclude legacy-unscoped rows; empty filters return the
// global administrative totals.
func (s *Store) CountDeferredAndDeadForScope(targetKey, project string) (deferred, dead int, err error) {
	targetKey = strings.TrimSpace(targetKey)
	project, _ = NormalizeProject(strings.TrimSpace(project))
	query := `
		SELECT apply_status, count(*)
		FROM sync_apply_deferred
		WHERE apply_status IN ('deferred', 'dead')`
	args := []any{}
	if targetKey != "" {
		query += ` AND target_key = ? AND scope_class != 'legacy_unscoped'`
		args = append(args, normalizeSyncTargetKey(targetKey))
	}
	if project != "" {
		query += ` AND project = ? AND scope_class = 'scoped'`
		args = append(args, project)
	}
	query += ` GROUP BY apply_status`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return 0, 0, fmt.Errorf("CountDeferredAndDead: query: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return 0, 0, fmt.Errorf("CountDeferredAndDead: scan: %w", err)
		}
		switch status {
		case "deferred":
			deferred = n
		case "dead":
			dead = n
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("CountDeferredAndDead: rows error: %w", err)
	}
	return deferred, dead, nil
}

// ─── Phase 3: ListDeferred / GetDeferred ─────────────────────────────────────

// ListDeferred returns rows from sync_apply_deferred with optional status filter
// and pagination. The payload field is decoded to map[string]any; on malformed
// JSON, PayloadValid is false and PayloadRaw is preserved.
func (s *Store) ListDeferred(opts ListDeferredOptions) ([]DeferredRow, error) {
	query := `
		SELECT sync_id, entity, payload, target_key, project, scope_class, remote_seq, entity_key, op, reason_code, apply_status, retry_count,
		       last_error, last_attempted_at, first_seen_at
		FROM sync_apply_deferred
		WHERE 1=1`
	var args []any

	if opts.Status != "" {
		query += ` AND apply_status = ?`
		args = append(args, opts.Status)
	}
	query += ` ORDER BY first_seen_at`
	if opts.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, opts.Limit)
	}
	if opts.Offset > 0 {
		query += ` OFFSET ?`
		args = append(args, opts.Offset)
	}

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("ListDeferred: query: %w", err)
	}
	defer rows.Close()

	var result []DeferredRow
	for rows.Next() {
		row, err := scanDeferredRow(rows)
		if err != nil {
			return nil, fmt.Errorf("ListDeferred: scan: %w", err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ListDeferred: rows error: %w", err)
	}
	if result == nil {
		result = []DeferredRow{}
	}
	return result, nil
}

// GetDeferred returns a single row from sync_apply_deferred by sync_id.
// Returns an error wrapping "not found" when no row exists (matches FindCandidates style).
func (s *Store) GetDeferred(syncID string) (DeferredRow, error) {
	row := s.db.QueryRow(`
		SELECT sync_id, entity, payload, target_key, project, scope_class, remote_seq, entity_key, op, reason_code, apply_status, retry_count,
		       last_error, last_attempted_at, first_seen_at
		FROM sync_apply_deferred
		WHERE sync_id = ?
	`, syncID)
	result, err := scanDeferredRow(row)
	if err == sql.ErrNoRows {
		return DeferredRow{}, fmt.Errorf("GetDeferred: deferred row %q not found", syncID)
	}
	if err != nil {
		return DeferredRow{}, fmt.Errorf("GetDeferred: %w", err)
	}
	return result, nil
}

// scannable is a common interface for *sql.Row and *sql.Rows.Scan.
type scannable interface {
	Scan(dest ...any) error
}

// scanDeferredRow scans a single sync_apply_deferred row into a DeferredRow.
// The payload is decoded to map[string]any; malformed JSON sets PayloadValid=false.
func scanDeferredRow(row scannable) (DeferredRow, error) {
	var r DeferredRow
	var rawPayload string
	if err := row.Scan(
		&r.SyncID, &r.Entity, &rawPayload, &r.TargetKey, &r.Project, &r.ScopeClass, &r.RemoteSeq, &r.EntityKey, &r.Op, &r.ReasonCode, &r.ApplyStatus, &r.RetryCount,
		&r.LastError, &r.LastAttemptedAt, &r.FirstSeenAt,
	); err != nil {
		return r, err
	}
	r.PayloadRaw = rawPayload
	var decoded map[string]any
	if err := json.Unmarshal([]byte(rawPayload), &decoded); err == nil {
		r.Payload = decoded
		r.PayloadValid = true
	} else {
		r.PayloadValid = false
	}
	return r, nil
}

// ListObservationSyncPayloads returns the decoded payloads of all sync_mutations
// rows whose entity = 'observation'. Used by integration tests to assert that
// local-only observation columns (expires_at, embedding*) remain absent from
// the sync wire format; review_after is replicated.
func (s *Store) ListObservationSyncPayloads() ([]any, error) {
	rows, err := s.db.Query(`
		SELECT payload
		FROM sync_mutations
		WHERE entity = 'observation'
		ORDER BY seq ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("ListObservationSyncPayloads: query: %w", err)
	}
	defer rows.Close()

	var payloads []any
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("ListObservationSyncPayloads: scan: %w", err)
		}
		var p syncObservationPayload
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return nil, fmt.Errorf("ListObservationSyncPayloads: unmarshal: %w", err)
		}
		payloads = append(payloads, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ListObservationSyncPayloads: rows error: %w", err)
	}
	return payloads, nil
}
