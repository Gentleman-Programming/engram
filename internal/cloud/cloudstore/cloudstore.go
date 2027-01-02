package cloudstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/chunkcodec"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
	engramsync "github.com/Gentleman-Programming/engram/v3/internal/sync"
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
)

type CloudStore struct {
	db                      *sql.DB
	dashboardAllowedScopes  map[string]struct{}
	dashboardAllowedAll     bool
	dashboardReadModelMu    sync.RWMutex
	dashboardReadModel      dashboardReadModel
	dashboardReadModelOK    bool
	dashboardReadModelDirty map[string]struct{}
	dashboardReadModelLoad  func(context.Context) (dashboardReadModel, error)
	// dashboardReadModelGen is bumped by every invalidation; a build only
	// publishes its result when the generation it started under is current.
	dashboardReadModelGen   uint64
	dashboardReadModelBuild *dashboardReadModelBuild
}

var ErrChunkNotFound = errors.New("cloudstore: chunk not found")
var ErrChunkConflict = errors.New("cloudstore: chunk id conflict")
var ErrSessionIndexHistoricalResolutionRequired = errors.New("cloudstore: session index requires explicit historical resolution")
var ErrMutationChunkBackfillStalePlan = errors.New("cloudstore: mutation chunk backfill plan is stale; retry backfill")

// ErrMutationChunkBackfillIncompleteCoverage reports a journal mutation that
// repair cannot prove replay-preserved by the newer materialized mutation
// that supersedes it. Repair fails explicitly instead of counting the row as
// materialized, so receipt preparation cannot later refuse coverage that a
// successful repair appeared to leave (thread 4951731160).
var ErrMutationChunkBackfillIncompleteCoverage = errors.New("cloudstore: mutation chunk backfill coverage incomplete for superseded mutation")

func New(cfg cloud.Config) (*CloudStore, error) {
	return NewContext(context.Background(), cfg)
}

// NewContext opens the Store and initializes its schema and session index.
func NewContext(ctx context.Context, cfg cloud.Config) (*CloudStore, error) {
	store, err := openCloudStore(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := store.migrate(ctx); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

func openCloudStore(ctx context.Context, cfg cloud.Config) (*CloudStore, error) {
	dsn := strings.TrimSpace(cfg.DSN)
	if dsn == "" {
		return nil, fmt.Errorf("cloudstore: database dsn is required")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("cloudstore: open postgres: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("cloudstore: ping postgres: %w", err)
	}
	return &CloudStore{db: db}, nil
}

func (cs *CloudStore) Close() error {
	if cs == nil || cs.db == nil {
		return nil
	}
	return cs.db.Close()
}

func (cs *CloudStore) SetDashboardAllowedProjects(projects []string) {
	if cs == nil {
		return
	}
	cs.dashboardAllowedAll = false
	cs.dashboardAllowedScopes = make(map[string]struct{})
	for _, project := range projects {
		project = strings.TrimSpace(project)
		if project == "*" {
			cs.dashboardAllowedAll = true
			cs.dashboardAllowedScopes = nil
			cs.invalidateDashboardReadModel()
			return
		}
		if project == "" {
			continue
		}
		cs.dashboardAllowedScopes[project] = struct{}{}
	}
	cs.invalidateDashboardReadModel()
}

type User struct {
	ID           string
	Username     string
	Email        string
	PasswordHash string
}

func (cs *CloudStore) CreateUser(username, email, _ string) (*User, error) {
	if cs == nil || cs.db == nil {
		return nil, fmt.Errorf("cloudstore: not initialized")
	}
	const q = `
		INSERT INTO cloud_users (username, email, password_hash)
		VALUES ($1, $2, '')
		ON CONFLICT (username) DO UPDATE SET email = EXCLUDED.email
		RETURNING id::text, username, email, password_hash`
	var u User
	if err := cs.db.QueryRowContext(context.Background(), q, strings.TrimSpace(username), strings.TrimSpace(email)).Scan(&u.ID, &u.Username, &u.Email, &u.PasswordHash); err != nil {
		return nil, fmt.Errorf("cloudstore: create user: %w", err)
	}
	return &u, nil
}

func (cs *CloudStore) GetUserByUsername(username string) (*User, error) {
	if cs == nil || cs.db == nil {
		return nil, fmt.Errorf("cloudstore: not initialized")
	}
	const q = `SELECT id::text, username, email, password_hash FROM cloud_users WHERE username = $1`
	var u User
	err := cs.db.QueryRowContext(context.Background(), q, strings.TrimSpace(username)).Scan(&u.ID, &u.Username, &u.Email, &u.PasswordHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cloudstore: lookup user by username: %w", err)
	}
	return &u, nil
}

func (cs *CloudStore) GetUserByEmail(email string) (*User, error) {
	if cs == nil || cs.db == nil {
		return nil, fmt.Errorf("cloudstore: not initialized")
	}
	const q = `SELECT id::text, username, email, password_hash FROM cloud_users WHERE email = $1`
	var u User
	err := cs.db.QueryRowContext(context.Background(), q, strings.TrimSpace(email)).Scan(&u.ID, &u.Username, &u.Email, &u.PasswordHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cloudstore: lookup user by email: %w", err)
	}
	return &u, nil
}

func (cs *CloudStore) ReadManifest(ctx context.Context, project string) (*engramsync.Manifest, error) {
	if cs == nil || cs.db == nil {
		return nil, fmt.Errorf("cloudstore: not initialized")
	}
	project = strings.TrimSpace(project)
	if project == "" {
		return nil, fmt.Errorf("cloudstore: project is required")
	}
	rows, err := cs.db.QueryContext(ctx, `
		SELECT chunk_id, created_by, COALESCE(client_created_at, created_at) AS manifest_created_at, sessions_count, observations_count, prompts_count, created_at
		FROM cloud_chunks
		WHERE project_name = $1
		ORDER BY created_at ASC, chunk_id ASC`, project)
	if err != nil {
		return nil, fmt.Errorf("cloudstore: query manifest: %w", err)
	}
	defer rows.Close()

	manifestRows := make([]manifestRow, 0)
	for rows.Next() {
		var row manifestRow
		if err := rows.Scan(&row.chunkID, &row.createdBy, &row.manifestTime, &row.sessions, &row.observations, &row.prompts, &row.serverCreated); err != nil {
			return nil, fmt.Errorf("cloudstore: scan manifest: %w", err)
		}
		manifestRows = append(manifestRows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cloudstore: iterate manifest: %w", err)
	}
	return &engramsync.Manifest{Version: 2, Chunks: toManifestEntries(manifestRows)}, nil
}

type manifestRow struct {
	chunkID       string
	createdBy     string
	manifestTime  time.Time
	sessions      int
	observations  int
	prompts       int
	serverCreated time.Time
}

func toManifestEntries(rows []manifestRow) []engramsync.ChunkEntry {
	sort.Slice(rows, func(i, j int) bool {
		left, right := rows[i], rows[j]
		if !left.serverCreated.Equal(right.serverCreated) {
			return left.serverCreated.Before(right.serverCreated)
		}
		return left.chunkID < right.chunkID
	})
	entries := make([]engramsync.ChunkEntry, 0, len(rows))
	for _, row := range rows {
		entries = append(entries, engramsync.ChunkEntry{
			ID:        row.chunkID,
			CreatedBy: row.createdBy,
			CreatedAt: row.manifestTime.UTC().Format(time.RFC3339),
			Sessions:  row.sessions,
			Memories:  row.observations,
			Prompts:   row.prompts,
		})
	}
	return entries
}

func (cs *CloudStore) WriteChunk(ctx context.Context, project, chunkID, createdBy, clientCreatedAt string, payload []byte) error {
	if cs == nil || cs.db == nil {
		return fmt.Errorf("cloudstore: not initialized")
	}
	project = strings.TrimSpace(project)
	if project == "" {
		return fmt.Errorf("cloudstore: project is required")
	}
	if strings.TrimSpace(chunkID) == "" {
		return fmt.Errorf("cloudstore: chunk id is required")
	}
	expectedChunkID := chunkIDFromPayload(payload)
	if chunkID != expectedChunkID {
		return fmt.Errorf("cloudstore: chunk id does not match payload hash (expected %s)", expectedChunkID)
	}
	originCreatedAt, err := parseClientCreatedAt(clientCreatedAt)
	if err != nil {
		return err
	}

	var existingPayload []byte
	err = cs.db.QueryRowContext(ctx, `SELECT payload::text FROM cloud_chunks WHERE project_name = $1 AND chunk_id = $2`, project, chunkID).Scan(&existingPayload)
	if err == nil {
		normalizedIncoming := normalizeJSON(payload)
		normalizedExisting := normalizeJSON(existingPayload)
		if string(normalizedIncoming) != string(normalizedExisting) {
			return fmt.Errorf("%w: existing chunk %q has different payload", ErrChunkConflict, chunkID)
		}
		if err := cs.indexChunkSessions(ctx, project, payload); err != nil {
			return err
		}
		cs.invalidateDashboardProjects(project)
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("cloudstore: read existing chunk: %w", err)
	}

	chunk, err := parseChunkData(payload)
	if err != nil {
		return fmt.Errorf("cloudstore: parse chunk for materialization: %w", err)
	}
	mutations, err := materializedChunkMutations(project, chunk)
	if err != nil {
		return err
	}

	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("cloudstore: begin write chunk tx: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	if err := lockMutationChunkOrder(ctx, tx, []string{project}); err != nil {
		return err
	}
	var writeNow time.Time
	if err := tx.QueryRowContext(ctx, `SELECT NOW()`).Scan(&writeNow); err != nil {
		return fmt.Errorf("cloudstore: read chunk write database clock: %w", err)
	}
	writeBase, err := mutationChunkCreatedAtBase(ctx, tx, project, writeNow)
	if err != nil {
		return err
	}
	counts := summarizeChunk(payload)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO cloud_chunks (project_name, chunk_id, created_by, created_at, client_created_at, payload, sessions_count, observations_count, prompts_count, submitted_by_principal_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		project, strings.TrimSpace(chunkID), strings.TrimSpace(createdBy), mutationBackfillChunkCreatedAt(writeBase, 0), originCreatedAt, payload, counts.sessions, counts.observations, counts.prompts, managedChunkSubmitter(ctx))
	if err != nil {
		if isUniqueViolation(err) {
			conflictErr := cs.resolveChunkConflict(ctx, project, chunkID, payload)
			if conflictErr != nil {
				return conflictErr
			}
			cs.invalidateDashboardProjects(project)
			return nil
		}
		return fmt.Errorf("cloudstore: write chunk: %w", err)
	}
	if err := cs.indexChunkSessionsWith(ctx, tx, project, payload); err != nil {
		return err
	}
	if err := insertMaterializedMutations(ctx, tx, mutations); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("cloudstore: commit write chunk: %w", err)
	}
	tx = nil
	cs.invalidateDashboardProjects(project)
	return nil
}

func (cs *CloudStore) invalidateDashboardReadModel() {
	if cs == nil {
		return
	}
	cs.dashboardReadModelMu.Lock()
	defer cs.dashboardReadModelMu.Unlock()
	cs.dashboardReadModel = dashboardReadModel{}
	cs.dashboardReadModelOK = false
	cs.dashboardReadModelDirty = nil
	cs.dashboardReadModelGen++
	// Detach the in-flight build so later callers start a fresh one; its
	// existing waiters still receive its (unpublished) result.
	cs.dashboardReadModelBuild = nil
}

func (cs *CloudStore) KnownSessionIDs(ctx context.Context, project string) (map[string]struct{}, error) {
	if cs == nil || cs.db == nil {
		return nil, fmt.Errorf("cloudstore: not initialized")
	}
	project = strings.TrimSpace(project)
	if project == "" {
		return nil, fmt.Errorf("cloudstore: project is required")
	}
	rows, err := cs.db.QueryContext(ctx, `SELECT session_id FROM cloud_project_sessions WHERE project_name = $1`, project)
	if err != nil {
		return nil, fmt.Errorf("cloudstore: query session index: %w", err)
	}
	defer rows.Close()

	known := make(map[string]struct{})
	for rows.Next() {
		var sessionID string
		if err := rows.Scan(&sessionID); err != nil {
			return nil, fmt.Errorf("cloudstore: scan session index: %w", err)
		}
		if strings.TrimSpace(sessionID) == "" {
			continue
		}
		known[sessionID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cloudstore: iterate session index: %w", err)
	}
	return known, nil
}

func (cs *CloudStore) indexChunkSessions(ctx context.Context, project string, payload []byte) error {
	return cs.indexChunkSessionsWith(ctx, cs.db, project, payload)
}

type chunkSessionIndexer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (cs *CloudStore) indexChunkSessionsWith(ctx context.Context, execer chunkSessionIndexer, project string, payload []byte) error {
	return indexSessionIDs(ctx, execer, project, collectSessionIDsFromPayload(payload))
}

func indexSessionIDs(ctx context.Context, execer chunkSessionIndexer, project string, sessionIDs map[string]struct{}) error {
	for sessionID := range sessionIDs {
		if _, err := execer.ExecContext(ctx,
			`INSERT INTO cloud_project_sessions (project_name, session_id) VALUES ($1, $2) ON CONFLICT (project_name, session_id) DO NOTHING`,
			project, sessionID,
		); err != nil {
			return fmt.Errorf("cloudstore: index session %q: %w", sessionID, err)
		}
	}
	return nil
}

// mutationEntityKey retains the local opaque session contract while preserving
// the existing normalization for generated observation, prompt and relation keys.
func mutationEntityKey(entity, key string) string {
	if strings.TrimSpace(entity) == store.SyncEntitySession {
		return key
	}
	return strings.TrimSpace(key)
}

func materializedChunkMutations(project string, chunk engramsync.ChunkData) ([]MutationEntry, error) {
	project = strings.TrimSpace(project)
	entries := make([]MutationEntry, 0, len(chunk.Sessions)+len(chunk.Observations)+len(chunk.Prompts)+len(chunk.Mutations))
	typedUpserts := make(map[string]struct{}, len(chunk.Sessions)+len(chunk.Observations)+len(chunk.Prompts))

	addTypedUpsert := func(entry MutationEntry) {
		entries = append(entries, entry)
		typedUpserts[entry.Entity+"\x00"+entry.EntityKey] = struct{}{}
	}
	for i, session := range chunk.Sessions {
		entityKey := session.ID
		if strings.TrimSpace(entityKey) == "" {
			return nil, fmt.Errorf("cloudstore: materialize chunk: sessions[%d].id is required", i)
		}
		payload, err := json.Marshal(session)
		if err != nil {
			return nil, fmt.Errorf("cloudstore: materialize chunk session %q: %w", entityKey, err)
		}
		addTypedUpsert(MutationEntry{Project: project, Entity: store.SyncEntitySession, EntityKey: entityKey, Op: store.SyncOpUpsert, Payload: payload})
	}

	for i, observation := range chunk.Observations {
		entityKey := strings.TrimSpace(observation.SyncID)
		if entityKey == "" {
			return nil, fmt.Errorf("cloudstore: materialize chunk: observations[%d].sync_id is required", i)
		}
		payload, err := json.Marshal(observation)
		if err != nil {
			return nil, fmt.Errorf("cloudstore: materialize chunk observation %q: %w", entityKey, err)
		}
		addTypedUpsert(MutationEntry{Project: project, Entity: store.SyncEntityObservation, EntityKey: entityKey, Op: store.SyncOpUpsert, Payload: payload})
	}

	for i, prompt := range chunk.Prompts {
		entityKey := strings.TrimSpace(prompt.SyncID)
		if entityKey == "" {
			return nil, fmt.Errorf("cloudstore: materialize chunk: prompts[%d].sync_id is required", i)
		}
		payload, err := json.Marshal(prompt)
		if err != nil {
			return nil, fmt.Errorf("cloudstore: materialize chunk prompt %q: %w", entityKey, err)
		}
		addTypedUpsert(MutationEntry{Project: project, Entity: store.SyncEntityPrompt, EntityKey: entityKey, Op: store.SyncOpUpsert, Payload: payload})
	}

	// Relations always travel in chunk.Mutations. Typed entity upserts can also travel
	// there: materialize them when their typed counterpart is absent, but retain only
	// one row when both representations are present. Deletes remain ordered after typed
	// entries so their tombstone wins during replay.
	for i, mutation := range chunk.Mutations {
		entry, err := materializeChunkMutation(project, mutation)
		if err != nil {
			return nil, fmt.Errorf("cloudstore: materialize chunk: mutations[%d].%w", i, err)
		}
		if entry == nil {
			continue
		}
		if entry.Op == store.SyncOpUpsert {
			if _, duplicate := typedUpserts[entry.Entity+"\x00"+entry.EntityKey]; duplicate {
				continue
			}
		}
		entries = append(entries, *entry)
	}

	return entries, nil
}

// materializeChunkMutation normalizes the mutation representation shared by direct
// chunk uploads and mutation-push chunks before either path materializes it.
func materializeChunkMutation(project string, mutation store.SyncMutation) (*MutationEntry, error) {
	entity := strings.TrimSpace(mutation.Entity)
	if !isChunkMaterializableMutationEntity(entity) {
		return nil, nil
	}
	op := strings.TrimSpace(mutation.Op)
	if op == "" {
		op = store.SyncOpUpsert
	}
	if entity != store.SyncEntityRelation && op != store.SyncOpUpsert && op != store.SyncOpDelete {
		return nil, nil
	}
	entityKey := mutationEntityKey(entity, mutation.EntityKey)
	if strings.TrimSpace(entityKey) == "" {
		return nil, fmt.Errorf("entity_key is required for %s", entity)
	}
	payload := json.RawMessage(strings.TrimSpace(mutation.Payload))
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}
	if entity == store.SyncEntityRelation {
		if field, ok := chunkcodec.ValidateRelationPayload(payload); !ok {
			return nil, fmt.Errorf("payload.%s is required for relation", field)
		}
	}
	entry := MutationEntry{Project: strings.TrimSpace(project), Entity: entity, EntityKey: entityKey, Op: op, Payload: payload}
	if op == store.SyncOpUpsert || (entity == store.SyncEntitySession && op == store.SyncOpDelete) {
		if err := validateMaterializedChunkPayload(entry); err != nil {
			return nil, fmt.Errorf("invalid %s %s payload: %w", entity, op, err)
		}
	}
	return &entry, nil
}

// validateMaterializedChunkPayload rejects malformed typed upserts and inconsistent
// session delete identities before either producer path can materialize them.
func validateMaterializedChunkPayload(entry MutationEntry) error {
	if entry.Op == store.SyncOpUpsert && strings.TrimSpace(string(entry.Payload)) == "null" {
		return errors.New("payload must be a JSON object")
	}
	var identity, field string
	switch entry.Entity {
	case store.SyncEntitySession:
		session, err := sessionFromMaterializedMutation(entry)
		if err != nil {
			return err
		}
		identity, field = session.ID, "id"
	case store.SyncEntityObservation:
		var observation store.Observation
		if err := json.Unmarshal(entry.Payload, &observation); err != nil {
			return err
		}
		identity, field = observation.SyncID, "sync_id"
	case store.SyncEntityPrompt:
		var prompt store.Prompt
		if err := json.Unmarshal(entry.Payload, &prompt); err != nil {
			return err
		}
		identity, field = prompt.SyncID, "sync_id"
	default:
		return nil
	}
	if entry.Entity != store.SyncEntitySession {
		identity = strings.TrimSpace(identity)
	}
	if identity != "" && identity != entry.EntityKey {
		return fmt.Errorf("payload.%s %q does not match entity_key %q", field, identity, entry.EntityKey)
	}
	return nil
}

func insertMaterializedMutations(ctx context.Context, tx *sql.Tx, entries []MutationEntry) error {
	for _, entry := range entries {
		payload := entry.Payload
		if len(payload) == 0 {
			payload = json.RawMessage("{}")
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO cloud_mutations (project, entity, entity_key, op, payload)
			VALUES ($1, $2, $3, $4, $5)`,
			strings.TrimSpace(entry.Project), strings.TrimSpace(entry.Entity), mutationEntityKey(entry.Entity, entry.EntityKey), strings.TrimSpace(entry.Op), payload,
		)
		if err != nil {
			return fmt.Errorf("cloudstore: insert materialized chunk mutation %s/%s/%s: %w", entry.Project, entry.Entity, entry.EntityKey, err)
		}
	}
	return nil
}

func (cs *CloudStore) backfillProjectSessionsFromChunks(ctx context.Context) error {
	rows, err := cs.db.QueryContext(ctx, `SELECT project_name, payload FROM cloud_chunks`)
	if err != nil {
		return fmt.Errorf("cloudstore: backfill session index: %w", err)
	}
	defer rows.Close()
	knownByProject := make(map[string]map[string]struct{})

	for rows.Next() {
		var project string
		var payload []byte
		if err := rows.Scan(&project, &payload); err != nil {
			return fmt.Errorf("cloudstore: backfill session index scan: %w", err)
		}
		// A correctly ingested opaque ID already has its exact index entry.
		// Missing padded entries are historical state, not permission to repair it.
		known, loaded := knownByProject[project]
		if !loaded {
			known, err = cs.KnownSessionIDs(ctx, project)
			if err != nil {
				return err
			}
			knownByProject[project] = known
		}
		// Unreadable historical chunks supply no session IDs.
		chunk, _ := engramsync.DecodeHistoricalChunk(payload)
		sessionIDs := collectSessionIDs(chunk)
		// KnownSessionIDs trims its project argument. Only an exact project
		// match proves the row already exists under the stored project name.
		exactProject := project == strings.TrimSpace(project)
		for sessionID := range sessionIDs {
			_, indexed := known[sessionID]
			if !indexed && sessionID != strings.TrimSpace(sessionID) {
				return fmt.Errorf("%w: project %q session_id %q has no exact index entry", ErrSessionIndexHistoricalResolutionRequired, project, sessionID)
			}
			if indexed && exactProject {
				delete(sessionIDs, sessionID)
			}
		}
		if err := indexSessionIDs(ctx, cs.db, project, sessionIDs); err != nil {
			return fmt.Errorf("cloudstore: backfill session index row: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("cloudstore: backfill session index iterate: %w", err)
	}
	return nil
}

func collectSessionIDsFromPayload(payload []byte) map[string]struct{} {
	chunk, err := parseChunkData(payload)
	if err != nil {
		return map[string]struct{}{}
	}
	return collectSessionIDs(chunk)
}

func parseChunkData(payload []byte) (engramsync.ChunkData, error) {
	var chunk engramsync.ChunkData
	if err := json.Unmarshal(payload, &chunk); err != nil {
		return engramsync.ChunkData{}, err
	}
	return chunk, nil
}

func collectSessionIDs(chunk engramsync.ChunkData) map[string]struct{} {
	sessionIDs := make(map[string]struct{})
	for _, session := range chunk.Sessions {
		sessionID := session.ID
		if strings.TrimSpace(sessionID) != "" {
			sessionIDs[sessionID] = struct{}{}
		}
	}
	for _, mutation := range chunk.Mutations {
		if strings.TrimSpace(mutation.Entity) != store.SyncEntitySession {
			continue
		}
		op := strings.TrimSpace(mutation.Op)
		if op != "" && op != store.SyncOpUpsert {
			continue
		}
		materialized, err := materializeChunkMutation("", mutation)
		if err != nil || materialized == nil {
			continue
		}
		session, err := sessionFromMaterializedMutation(*materialized)
		if err != nil {
			continue
		}
		if sessionID := session.ID; strings.TrimSpace(sessionID) != "" {
			sessionIDs[sessionID] = struct{}{}
		}
	}
	return sessionIDs
}

// sessionFromMaterializedMutation projects a normalized session mutation using its
// entity key when the payload omits the session ID. Both session indexing and
// mutation-push typed chunks use this projection.
func sessionFromMaterializedMutation(mutation MutationEntry) (store.Session, error) {
	var session store.Session
	if err := chunkcodec.DecodeSyncMutationPayload(string(mutation.Payload), &session); err != nil {
		return store.Session{}, err
	}
	if strings.TrimSpace(session.ID) == "" {
		session.ID = mutation.EntityKey
	}
	return session, nil
}

func (cs *CloudStore) resolveChunkConflict(ctx context.Context, project, chunkID string, payload []byte) error {
	var existingPayload []byte
	err := cs.db.QueryRowContext(ctx, `SELECT payload::text FROM cloud_chunks WHERE project_name = $1 AND chunk_id = $2`, project, chunkID).Scan(&existingPayload)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: existing chunk %q was concurrently inserted", ErrChunkConflict, chunkID)
	}
	if err != nil {
		return fmt.Errorf("cloudstore: resolve chunk conflict: %w", err)
	}
	normalizedIncoming := normalizeJSON(payload)
	normalizedExisting := normalizeJSON(existingPayload)
	if string(normalizedIncoming) == string(normalizedExisting) {
		return nil
	}
	return fmt.Errorf("%w: existing chunk %q has different payload", ErrChunkConflict, chunkID)
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "23505"
}

func (cs *CloudStore) ReadChunk(ctx context.Context, project, chunkID string) ([]byte, error) {
	if cs == nil || cs.db == nil {
		return nil, fmt.Errorf("cloudstore: not initialized")
	}
	project = strings.TrimSpace(project)
	if project == "" {
		return nil, fmt.Errorf("cloudstore: project is required")
	}
	var payload []byte
	err := cs.db.QueryRowContext(ctx, `SELECT payload FROM cloud_chunks WHERE project_name = $1 AND chunk_id = $2`, project, strings.TrimSpace(chunkID)).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %q", ErrChunkNotFound, chunkID)
	}
	if err != nil {
		return nil, fmt.Errorf("cloudstore: read chunk: %w", err)
	}
	return payload, nil
}

func (cs *CloudStore) migrate(ctx context.Context) error {
	if err := cs.migrateSchema(ctx); err != nil {
		return err
	}
	return cs.backfillProjectSessionsFromChunks(ctx)
}

func (cs *CloudStore) migrateSchema(ctx context.Context) error {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS cloud_users (
			id BIGSERIAL PRIMARY KEY,
			username TEXT UNIQUE NOT NULL,
			email TEXT UNIQUE NOT NULL,
			password_hash TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS cloud_principals (
			id BIGSERIAL PRIMARY KEY,
			kind TEXT NOT NULL CHECK (kind IN ('human', 'service_account')),
			display_name TEXT NOT NULL,
			role TEXT NOT NULL DEFAULT 'member' CHECK (role IN ('admin', 'member')),
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_cloud_principals_kind ON cloud_principals(kind)`,
		`CREATE INDEX IF NOT EXISTS idx_cloud_principals_role ON cloud_principals(role)`,
		`CREATE INDEX IF NOT EXISTS idx_cloud_principals_enabled ON cloud_principals(enabled)`,
		`CREATE TABLE IF NOT EXISTS cloud_human_users (
			principal_id BIGINT PRIMARY KEY REFERENCES cloud_principals(id) ON DELETE CASCADE,
			username TEXT UNIQUE NOT NULL,
			email TEXT UNIQUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS cloud_principal_tokens (
			id BIGSERIAL PRIMARY KEY,
			principal_id BIGINT NOT NULL REFERENCES cloud_principals(id) ON DELETE CASCADE,
			token_prefix TEXT NOT NULL,
			token_hash TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL DEFAULT '',
			created_by_principal_id BIGINT REFERENCES cloud_principals(id),
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			last_used_at TIMESTAMPTZ,
			revoked_at TIMESTAMPTZ,
			revoked_by_principal_id BIGINT REFERENCES cloud_principals(id),
			revocation_reason TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_cloud_principal_tokens_prefix ON cloud_principal_tokens(token_prefix)`,
		`CREATE INDEX IF NOT EXISTS idx_cloud_principal_tokens_principal_revoked ON cloud_principal_tokens(principal_id, revoked_at)`,
		`CREATE TABLE IF NOT EXISTS cloud_project_grants (
			principal_id BIGINT NOT NULL REFERENCES cloud_principals(id) ON DELETE CASCADE,
			project TEXT NOT NULL,
			granted_by_principal_id BIGINT REFERENCES cloud_principals(id),
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (principal_id, project)
		)`,
		`CREATE TABLE IF NOT EXISTS cloud_auth_audit_log (
			id BIGSERIAL PRIMARY KEY,
			occurred_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			actor_principal_id BIGINT REFERENCES cloud_principals(id),
			actor_source TEXT NOT NULL,
			target_principal_id BIGINT REFERENCES cloud_principals(id),
			project TEXT,
			action TEXT NOT NULL,
			outcome TEXT NOT NULL,
			reason_code TEXT,
			metadata JSONB
		)`,
		`CREATE INDEX IF NOT EXISTS idx_cloud_auth_audit_log_occurred_at ON cloud_auth_audit_log(occurred_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_cloud_auth_audit_log_actor ON cloud_auth_audit_log(actor_principal_id)`,
		`CREATE INDEX IF NOT EXISTS idx_cloud_auth_audit_log_action ON cloud_auth_audit_log(action)`,
		`CREATE TABLE IF NOT EXISTS cloud_chunks (
			project_name TEXT NOT NULL DEFAULT 'default',
			chunk_id TEXT NOT NULL,
			created_by TEXT NOT NULL,
			submitted_by_principal_id BIGINT REFERENCES cloud_principals(id),
			client_created_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			payload JSONB NOT NULL,
			sessions_count INTEGER NOT NULL DEFAULT 0,
			observations_count INTEGER NOT NULL DEFAULT 0,
			prompts_count INTEGER NOT NULL DEFAULT 0
		)`,
		`ALTER TABLE cloud_chunks ADD COLUMN IF NOT EXISTS project_name TEXT`,
		`ALTER TABLE cloud_chunks ADD COLUMN IF NOT EXISTS submitted_by_principal_id BIGINT REFERENCES cloud_principals(id)`,
		`ALTER TABLE cloud_chunks ADD COLUMN IF NOT EXISTS client_created_at TIMESTAMPTZ`,
		`ALTER TABLE cloud_chunks ADD COLUMN IF NOT EXISTS created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`,
		`ALTER TABLE cloud_chunks ADD COLUMN IF NOT EXISTS payload JSONB NOT NULL DEFAULT '{}'::jsonb`,
		`ALTER TABLE cloud_chunks ADD COLUMN IF NOT EXISTS sessions_count INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cloud_chunks ADD COLUMN IF NOT EXISTS observations_count INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cloud_chunks ADD COLUMN IF NOT EXISTS prompts_count INTEGER NOT NULL DEFAULT 0`,
		`DO $$ BEGIN
			IF EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = 'cloud_chunks' AND column_name = 'imported_at'
			) THEN
				EXECUTE 'UPDATE cloud_chunks SET created_at = imported_at WHERE imported_at IS NOT NULL AND created_at IS NULL';
			END IF;
		END $$`,
		`DO $$ BEGIN
			IF EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = 'cloud_chunks' AND column_name = 'sessions'
			) THEN
				EXECUTE 'UPDATE cloud_chunks SET sessions_count = sessions WHERE sessions_count = 0 AND sessions IS NOT NULL';
			END IF;
		END $$`,
		`DO $$ BEGIN
			IF EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = 'cloud_chunks' AND column_name = 'memories'
			) THEN
				EXECUTE 'UPDATE cloud_chunks SET observations_count = memories WHERE observations_count = 0 AND memories IS NOT NULL';
			END IF;
		END $$`,
		`DO $$ BEGIN
			IF EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = 'cloud_chunks' AND column_name = 'prompts'
			) THEN
				EXECUTE 'UPDATE cloud_chunks SET prompts_count = prompts WHERE prompts_count = 0 AND prompts IS NOT NULL';
			END IF;
		END $$`,
		`DO $$ BEGIN
			IF EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = 'cloud_chunks' AND column_name = 'user_id'
			) THEN
				ALTER TABLE cloud_chunks ALTER COLUMN user_id DROP NOT NULL;
			END IF;
		END $$`,
		`UPDATE cloud_chunks SET project_name = 'default' WHERE project_name IS NULL OR btrim(project_name) = ''`,
		`ALTER TABLE cloud_chunks ALTER COLUMN project_name SET NOT NULL`,
		`DO $$ BEGIN
			IF EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'cloud_chunks_pkey' AND conrelid = 'cloud_chunks'::regclass
			) THEN
				ALTER TABLE cloud_chunks DROP CONSTRAINT cloud_chunks_pkey;
			END IF;
		END $$`,
		`CREATE UNIQUE INDEX IF NOT EXISTS cloud_chunks_project_chunk_uidx ON cloud_chunks (project_name, chunk_id)`,
		`CREATE INDEX IF NOT EXISTS idx_cloud_chunks_project_created_at ON cloud_chunks (project_name, created_at)`,
		`CREATE TABLE IF NOT EXISTS cloud_session_authority (
			session_id TEXT PRIMARY KEY,
			owner_project TEXT NOT NULL,
			registered_by TEXT NOT NULL,
			registered_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS cloud_prompt_pair_claims (
			session_id TEXT NOT NULL REFERENCES cloud_session_authority(session_id),
			source_inbox_id TEXT NOT NULL,
			sync_id TEXT NOT NULL UNIQUE,
			prompt_project TEXT NOT NULL,
			claimed_by TEXT NOT NULL,
			claimed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (session_id, source_inbox_id)
		)`,
		`CREATE TABLE IF NOT EXISTS cloud_prompt_source_attestations (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			session_id TEXT NOT NULL,
			source_inbox_id TEXT NOT NULL,
			sync_id TEXT NOT NULL,
			owner_project TEXT NOT NULL,
			prompt_project TEXT NOT NULL,
			actor_id TEXT NOT NULL,
			attested_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS cloud_project_sessions (
			project_name TEXT NOT NULL,
			session_id TEXT NOT NULL,
			indexed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (project_name, session_id)
		)`,
		`CREATE TABLE IF NOT EXISTS cloud_project_controls (
		    project       TEXT PRIMARY KEY,
		    sync_enabled  BOOLEAN NOT NULL DEFAULT TRUE,
		    paused_reason TEXT,
		    updated_by    TEXT,
		    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`DO $$ BEGIN
			IF EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = current_schema()
				  AND table_name = 'cloud_project_controls'
				  AND column_name = 'updated_by'
				  AND udt_name = 'uuid'
			) THEN
				ALTER TABLE cloud_project_controls DROP CONSTRAINT IF EXISTS cloud_project_controls_updated_by_fkey;
				ALTER TABLE cloud_project_controls ALTER COLUMN updated_by TYPE TEXT USING updated_by::text;
			END IF;
		END $$`,
		`CREATE INDEX IF NOT EXISTS idx_cloud_project_controls_enabled ON cloud_project_controls(sync_enabled)`,
		// cloud_mutations: journal for fine-grained mutation sync (REQ-200, REQ-201).
		`CREATE TABLE IF NOT EXISTS cloud_mutations (
			seq        BIGSERIAL PRIMARY KEY,
			project    TEXT NOT NULL,
			entity     TEXT NOT NULL,
			entity_key TEXT NOT NULL,
			op         TEXT NOT NULL,
			payload    JSONB NOT NULL DEFAULT '{}',
			occurred_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE cloud_mutations ADD COLUMN IF NOT EXISTS project TEXT`,
		`UPDATE cloud_mutations SET project = 'default' WHERE project IS NULL OR btrim(project) = ''`,
		`ALTER TABLE cloud_mutations ALTER COLUMN project SET NOT NULL`,
		`DO $$ BEGIN
			IF EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = 'cloud_mutations' AND column_name = 'user_id'
			) THEN
				ALTER TABLE cloud_mutations ALTER COLUMN user_id DROP NOT NULL;
			END IF;
		END $$`,
		`CREATE INDEX IF NOT EXISTS idx_cloud_mutations_project ON cloud_mutations(project)`,
		`CREATE INDEX IF NOT EXISTS idx_cloud_mutations_seq ON cloud_mutations(seq)`,
		// cloud_sync_audit_log: persistent audit trail for push-rejection events (REQ-400).
		`CREATE TABLE IF NOT EXISTS cloud_sync_audit_log (
			id           SERIAL PRIMARY KEY,
			occurred_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			contributor  TEXT NOT NULL,
			project      TEXT NOT NULL,
			action       TEXT NOT NULL,
			outcome      TEXT NOT NULL,
			entry_count  INT NOT NULL DEFAULT 0,
			reason_code  TEXT,
			metadata     JSONB
		)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_log_occurred_at ON cloud_sync_audit_log (occurred_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_log_contributor_project ON cloud_sync_audit_log (contributor, project)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_log_outcome ON cloud_sync_audit_log (outcome)`,
	}
	for _, q := range queries {
		if _, err := cs.db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("cloudstore: migrate: %w", err)
		}
	}
	return nil
}

// ─── Mutation Journal Queries ─────────────────────────────────────────────────

// MutationEntry mirrors cloudserver.MutationEntry to avoid a circular import.
type MutationEntry struct {
	Project   string          `json:"project"`
	Entity    string          `json:"entity"`
	EntityKey string          `json:"entity_key"`
	Op        string          `json:"op"`
	Payload   json.RawMessage `json:"payload"`
	CreatedBy string          `json:"-"`
}

// MutationBatchEntryError identifies the entry that caused an atomic mutation
// batch insert to fail. Its identity fields are bounded and escaped because they
// may originate from a client request.
type MutationBatchEntryError struct {
	BatchIndex int
	Entity     string
	EntityKey  string
	Err        error
}

func (e *MutationBatchEntryError) Error() string {
	return fmt.Sprintf("cloudstore: mutation batch entry rejected: reason=mutation_insert_rejected batch_index=%d entity=%.64q entity_key=%.64q", e.BatchIndex, e.Entity, e.EntityKey)
}

func (e *MutationBatchEntryError) Unwrap() error { return e.Err }

// StoredMutation mirrors cloudserver.StoredMutation to avoid a circular import.
type StoredMutation struct {
	Seq        int64           `json:"seq"`
	Project    string          `json:"project"`
	Entity     string          `json:"entity"`
	EntityKey  string          `json:"entity_key"`
	Op         string          `json:"op"`
	Payload    json.RawMessage `json:"payload"`
	OccurredAt string          `json:"occurred_at"`
}

type MutationChunkBackfillReport struct {
	Project             string `json:"project"`
	Applied             bool   `json:"applied"`
	CandidateMutations  int    `json:"candidate_mutations"`
	AlreadyMaterialized int    `json:"already_materialized"`
	InvalidMutations    int    `json:"invalid_mutations"`
	ChunksPlanned       int    `json:"chunks_planned"`
	ChunksInserted      int    `json:"chunks_inserted"`
}

// InsertMutationBatch inserts a batch of mutations into the cloud_mutations journal.
// Returns the sequence numbers assigned to each entry.
// BW3: The entire batch is wrapped in a transaction — partial failures roll back
// all prior entries so the client can retry the full batch without creating duplicates.
func (cs *CloudStore) InsertMutationBatch(ctx context.Context, batch []MutationEntry) ([]int64, error) {
	if cs == nil || cs.db == nil {
		return nil, fmt.Errorf("cloudstore: not initialized")
	}
	if len(batch) == 0 {
		return []int64{}, nil
	}
	chunks, err := materializedMutationBatchChunks(batch)
	if err != nil {
		return nil, err
	}

	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("cloudstore: begin mutation batch tx: %w", err)
	}
	// Ensure rollback on any error path.
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	if len(chunks) > 0 {
		projects := make([]string, 0, len(chunks))
		for _, chunk := range chunks {
			projects = append(projects, chunk.project)
		}
		if err := lockMutationChunkOrder(ctx, tx, projects); err != nil {
			return nil, err
		}
	}

	seqs := make([]int64, 0, len(batch))
	for batchIndex, entry := range batch {
		project := strings.TrimSpace(entry.Project)
		entity := strings.TrimSpace(entry.Entity)
		entityKey := mutationEntityKey(entry.Entity, entry.EntityKey)
		op := strings.TrimSpace(entry.Op)
		payload := entry.Payload
		if len(payload) == 0 {
			payload = json.RawMessage("{}")
		}
		var seq int64
		err := tx.QueryRowContext(ctx, `
			INSERT INTO cloud_mutations (project, entity, entity_key, op, payload)
			VALUES ($1, $2, $3, $4, $5)
			RETURNING seq`,
			project, entity, entityKey, op, payload,
		).Scan(&seq)
		if err != nil {
			return nil, &MutationBatchEntryError{
				BatchIndex: batchIndex,
				Entity:     entity,
				EntityKey:  entityKey,
				Err:        err,
			}
		}
		seqs = append(seqs, seq)
	}
	if len(chunks) > 0 {
		var batchNow time.Time
		if err := tx.QueryRowContext(ctx, `SELECT NOW()`).Scan(&batchNow); err != nil {
			return nil, fmt.Errorf("cloudstore: read mutation batch database clock: %w", err)
		}
		for _, chunk := range chunks {
			createdBy := strings.TrimSpace(chunk.createdBy)
			if createdBy == "" {
				createdBy = "unknown"
			}
			base, err := mutationChunkCreatedAtBase(ctx, tx, chunk.project, batchNow)
			if err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO cloud_chunks (project_name, chunk_id, created_by, created_at, payload, sessions_count, observations_count, prompts_count, submitted_by_principal_id)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
				ON CONFLICT (project_name, chunk_id) DO NOTHING`,
				chunk.project, chunk.id, createdBy, mutationBackfillChunkCreatedAt(base, 0), chunk.payload, chunk.counts.sessions, chunk.counts.observations, chunk.counts.prompts, managedChunkSubmitter(ctx),
			); err != nil {
				return nil, fmt.Errorf("cloudstore: materialize mutation batch chunk: %w", err)
			}
			if err := cs.indexChunkSessionsWith(ctx, tx, chunk.project, chunk.payload); err != nil {
				return nil, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("cloudstore: commit mutation batch: %w", err)
	}
	tx = nil // mark committed so deferred Rollback is a no-op
	if len(chunks) > 0 {
		projects := make([]string, 0, len(chunks))
		for _, chunk := range chunks {
			projects = append(projects, chunk.project)
		}
		cs.invalidateDashboardProjects(projects...)
	}
	return seqs, nil
}

const mutationBackfillChunkSize = 100

// mutationBackfillCreatedAtStep spaces consecutive backfill chunks in
// created_at. One microsecond is the resolution of timestamptz, so the
// spacing keeps every chunk's stamp distinct with negligible (sub-ms for
// any realistic repair) wall-clock distortion.
const mutationBackfillCreatedAtStep = time.Microsecond

// mutationBackfillChunkCreatedAt returns the explicit created_at for the
// backfill chunk at position index. Chunks are planned in ascending
// mutation seq order (candidates are read ORDER BY seq and batched
// sequentially), so index order is seq order; stamping base+index*step
// preserves that order in every created_at-ordered consumer.
func mutationBackfillChunkCreatedAt(base time.Time, index int) time.Time {
	return base.UTC().Truncate(mutationBackfillCreatedAtStep).Add(time.Duration(index) * mutationBackfillCreatedAtStep)
}

// lockMutationChunkOrder serializes the chunk writers for each project so
// timestamp allocation cannot race between repair and live writes. Projects are
// locked in sorted order to avoid deadlocks between multi-project batches.
func lockMutationChunkOrder(ctx context.Context, tx *sql.Tx, projects []string) error {
	unique := make([]string, 0, len(projects))
	seen := make(map[string]struct{}, len(projects))
	for _, project := range projects {
		project = strings.TrimSpace(project)
		if _, ok := seen[project]; ok {
			continue
		}
		seen[project] = struct{}{}
		unique = append(unique, project)
	}
	sort.Strings(unique)
	for _, project := range unique {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('engram_cloud_mutation_chunk_order'), hashtext($1))`, project); err != nil {
			return fmt.Errorf("cloudstore: lock mutation chunk order for project %q: %w", project, err)
		}
	}
	return nil
}

// mutationChunkCreatedAtBase returns the first created_at this transaction may
// assign to a chunk for project after the project's order lock is held. It
// starts at the database clock and advances past the latest stored chunk so a
// repair or live write never sorts behind an already existing chunk for the
// project.
func mutationChunkCreatedAtBase(ctx context.Context, tx *sql.Tx, project string, dbNow time.Time) (time.Time, error) {
	base := dbNow.UTC().Truncate(mutationBackfillCreatedAtStep)
	var maxExisting sql.NullTime
	if err := tx.QueryRowContext(ctx, `SELECT MAX(created_at) FROM cloud_chunks WHERE project_name = $1`, project).Scan(&maxExisting); err != nil {
		return time.Time{}, fmt.Errorf("cloudstore: read latest mutation chunk created_at for project %q: %w", project, err)
	}
	if maxExisting.Valid {
		floor := maxExisting.Time.UTC().Truncate(mutationBackfillCreatedAtStep)
		if !base.After(floor) {
			base = floor.Add(mutationBackfillCreatedAtStep)
		}
	}
	return base, nil
}

func (cs *CloudStore) BackfillMutationChunks(ctx context.Context, project string, apply bool) (MutationChunkBackfillReport, error) {
	return cs.BackfillMutationChunksWithProgress(ctx, project, apply, nil)
}

const mutationChunkBackfillStalePlanAttempts = 5

func retryMutationChunkBackfillStalePlan(ctx context.Context, attempts int, run func() (MutationChunkBackfillReport, error)) (MutationChunkBackfillReport, error) {
	if attempts < 1 {
		attempts = 1
	}
	var report MutationChunkBackfillReport
	var err error
	for attempt := 0; attempt < attempts; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return MutationChunkBackfillReport{}, ctxErr
		}
		report, err = run()
		if err == nil {
			return report, nil
		}
		if !errors.Is(err, ErrMutationChunkBackfillStalePlan) {
			return report, err
		}
	}
	return report, err
}

// BackfillMutationChunksRetry retries a stale repair plan with a bounded number
// of replans under ctx. Other errors are returned unchanged.
func (cs *CloudStore) BackfillMutationChunksRetry(ctx context.Context, project string, apply bool) (MutationChunkBackfillReport, error) {
	return cs.BackfillMutationChunksWithProgressRetry(ctx, project, apply, nil)
}

// BackfillMutationChunksWithProgressRetry retries a stale repair plan with a
// bounded number of replans under ctx. Other errors are returned unchanged.
func (cs *CloudStore) BackfillMutationChunksWithProgressRetry(ctx context.Context, project string, apply bool, progress func(phase string, rows int)) (MutationChunkBackfillReport, error) {
	return retryMutationChunkBackfillStalePlan(ctx, mutationChunkBackfillStalePlanAttempts, func() (MutationChunkBackfillReport, error) {
		return cs.BackfillMutationChunksWithProgress(ctx, project, apply, progress)
	})
}

// BackfillMutationChunksWithProgress reports completed reads per phase while
// retaining the same repair plan and transaction as BackfillMutationChunks.
func (cs *CloudStore) BackfillMutationChunksWithProgress(ctx context.Context, project string, apply bool, progress func(phase string, rows int)) (MutationChunkBackfillReport, error) {
	if cs == nil || cs.db == nil {
		return MutationChunkBackfillReport{}, fmt.Errorf("cloudstore: not initialized")
	}
	project = strings.TrimSpace(project)
	if project == "" {
		return MutationChunkBackfillReport{}, fmt.Errorf("cloudstore: project is required")
	}

	report := MutationChunkBackfillReport{Project: project, Applied: apply}
	var planState mutationChunkProjectState
	if apply {
		var err error
		planState, err = mutationChunkProjectStateOf(ctx, cs.db, project)
		if err != nil {
			return MutationChunkBackfillReport{}, err
		}
	}
	materialized, err := existingChunkMutationSignaturesWith(ctx, cs.db, project, progress)
	if err != nil {
		return MutationChunkBackfillReport{}, err
	}

	missing, err := readMutationChunkBackfillCandidatesForRepair(ctx, cs.db, project, materialized, &report, progress)
	if err != nil {
		return MutationChunkBackfillReport{}, err
	}

	chunks := make([]materializedMutationChunk, 0)
	for start := 0; start < len(missing); start += mutationBackfillChunkSize {
		if err := ctx.Err(); err != nil {
			return MutationChunkBackfillReport{}, fmt.Errorf("cloudstore: plan mutation chunk backfill: %w", err)
		}
		end := start + mutationBackfillChunkSize
		if end > len(missing) {
			end = len(missing)
		}
		batchChunks, err := materializedMutationBatchChunks(missing[start:end])
		if err != nil {
			return MutationChunkBackfillReport{}, err
		}
		chunks = append(chunks, batchChunks...)
	}
	report.ChunksPlanned = len(chunks)
	if !apply || len(chunks) == 0 {
		return report, nil
	}

	// Repair waits for the project order lock before reading the project state
	// and timestamp floor. READ COMMITTED guarantees those post-lock statements
	// observe commits that landed while the lock was queued, avoiding the stale
	// snapshot a server-default REPEATABLE READ transaction would hold from the
	// lock statement onward.
	tx, err := cs.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return MutationChunkBackfillReport{}, fmt.Errorf("cloudstore: begin mutation chunk backfill tx: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	// Issue #2506: without an explicit created_at every chunk inserted here
	// shares the transaction's NOW() stamp, so the manifest (ORDER BY
	// created_at, chunk_id) and the dashboard fold list backfill chunks in
	// chunk-hash order and a fresh import applies observations/prompts
	// before their sessions. Stamp each chunk monotonically in seq order
	// using the database clock so a lagging application clock cannot place
	// repaired updates before older chunks and apply stale mutations last.
	// Hold the project's manifest-order lock across the clock read and all
	// chunk inserts, and advance past the latest stored timestamp, so a live
	// mutation batch can never land inside the repair stamp window and sort
	// before a repaired chunk.
	if err := lockMutationChunkOrder(ctx, tx, []string{project}); err != nil {
		return MutationChunkBackfillReport{}, err
	}
	currentState, err := mutationChunkProjectStateOf(ctx, tx, project)
	if err != nil {
		return MutationChunkBackfillReport{}, err
	}
	if !currentState.equal(planState) {
		return MutationChunkBackfillReport{}, fmt.Errorf("%w: project %q changed while planning", ErrMutationChunkBackfillStalePlan, project)
	}
	var backfillBase time.Time
	if err := tx.QueryRowContext(ctx, `SELECT NOW()`).Scan(&backfillBase); err != nil {
		return MutationChunkBackfillReport{}, fmt.Errorf("cloudstore: read mutation chunk backfill database clock: %w", err)
	}
	createdBase, err := mutationChunkCreatedAtBase(ctx, tx, project, backfillBase)
	if err != nil {
		return MutationChunkBackfillReport{}, err
	}
	for i, chunk := range chunks {
		result, err := tx.ExecContext(ctx, `
			INSERT INTO cloud_chunks (project_name, chunk_id, created_by, created_at, payload, sessions_count, observations_count, prompts_count)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (project_name, chunk_id) DO NOTHING`,
			chunk.project, chunk.id, "mutation-backfill", mutationBackfillChunkCreatedAt(createdBase, i), chunk.payload, chunk.counts.sessions, chunk.counts.observations, chunk.counts.prompts,
		)
		if err != nil {
			return MutationChunkBackfillReport{}, fmt.Errorf("cloudstore: insert mutation chunk backfill: %w", err)
		}
		if affected, err := result.RowsAffected(); err == nil && affected > 0 {
			report.ChunksInserted++
		}
		if err := cs.indexChunkSessionsWith(ctx, tx, chunk.project, chunk.payload); err != nil {
			return MutationChunkBackfillReport{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return MutationChunkBackfillReport{}, fmt.Errorf("cloudstore: commit mutation chunk backfill: %w", err)
	}
	tx = nil
	if report.ChunksInserted > 0 {
		cs.invalidateDashboardReadModel()
	}
	return report, nil
}

type mutationChunkQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type mutationChunkProjectState struct {
	chunks int64
	latest time.Time
}

func (s mutationChunkProjectState) equal(other mutationChunkProjectState) bool {
	return s.chunks == other.chunks && s.latest.Equal(other.latest)
}

// mutationChunkProjectStateOf fingerprints the project's stored chunks so a
// repair plan built before the project lock can detect an intervening write.
func mutationChunkProjectStateOf(ctx context.Context, query mutationChunkQueryer, project string) (mutationChunkProjectState, error) {
	rows, err := query.QueryContext(ctx, `SELECT COUNT(*), MAX(created_at) FROM cloud_chunks WHERE project_name = $1`, project)
	if err != nil {
		return mutationChunkProjectState{}, fmt.Errorf("cloudstore: read mutation chunk project state for %q: %w", project, err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return mutationChunkProjectState{}, fmt.Errorf("cloudstore: read mutation chunk project state for %q: %w", project, err)
		}
		return mutationChunkProjectState{}, fmt.Errorf("cloudstore: read mutation chunk project state for %q: empty result", project)
	}
	var state mutationChunkProjectState
	var latest sql.NullTime
	if err := rows.Scan(&state.chunks, &latest); err != nil {
		return mutationChunkProjectState{}, fmt.Errorf("cloudstore: scan mutation chunk project state for %q: %w", project, err)
	}
	if latest.Valid {
		state.latest = latest.Time.UTC()
	}
	if err := rows.Err(); err != nil {
		return mutationChunkProjectState{}, fmt.Errorf("cloudstore: iterate mutation chunk project state for %q: %w", project, err)
	}
	return state, nil
}

type mutationChunkJournalCandidate struct {
	seq        int64
	entry      MutationEntry
	signature  string
	versionKey string
}

func readMutationChunkBackfillJournal(ctx context.Context, query mutationChunkQueryer, project string, report *MutationChunkBackfillReport, progress func(phase string, rows int)) ([]mutationChunkJournalCandidate, error) {
	rows, err := query.QueryContext(ctx, `
		SELECT seq, project, entity, entity_key, op, payload::text
		FROM cloud_mutations
		WHERE project = $1
		ORDER BY seq ASC`, project)
	if err != nil {
		return nil, fmt.Errorf("cloudstore: query mutation chunk backfill candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()

	candidates := make([]mutationChunkJournalCandidate, 0)
	var scanned int
	for rows.Next() {
		var seq int64
		var entry MutationEntry
		var payload string
		if err := rows.Scan(&seq, &entry.Project, &entry.Entity, &entry.EntityKey, &entry.Op, &payload); err != nil {
			return nil, fmt.Errorf("cloudstore: scan mutation chunk backfill candidate: %w", err)
		}
		if progress != nil {
			scanned++
			progress("journal", scanned)
		}
		if !isChunkMaterializableMutationEntity(entry.Entity) {
			continue
		}
		entry.Payload = json.RawMessage(payload)
		report.CandidateMutations++
		sig, err := mutationEntrySignature(entry)
		if err != nil {
			report.InvalidMutations++
			continue
		}
		entity := strings.TrimSpace(entry.Entity)
		candidates = append(candidates, mutationChunkJournalCandidate{
			seq:        seq,
			entry:      entry,
			signature:  sig,
			versionKey: entity + "\x00" + mutationEntityKey(entity, entry.EntityKey),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cloudstore: iterate mutation chunk backfill candidates: %w", err)
	}
	return candidates, nil
}

func readMutationChunkBackfillCandidates(ctx context.Context, query mutationChunkQueryer, project string, materialized map[string]struct{}, report *MutationChunkBackfillReport, progress func(phase string, rows int)) ([]MutationEntry, error) {
	candidates, err := readMutationChunkBackfillJournal(ctx, query, project, report, progress)
	if err != nil {
		return nil, err
	}
	missing := make([]MutationEntry, 0, len(candidates))
	for _, candidate := range candidates {
		if _, ok := materialized[candidate.signature]; ok {
			report.AlreadyMaterialized++
			continue
		}
		missing = append(missing, candidate.entry)
	}
	return missing, nil
}

// readMutationChunkBackfillCandidatesForRepair excludes journal mutations that
// a newer materialized mutation for the same entity already superseded; replaying
// an older version after that newer chunk would regress the entity. When a newer
// mutation is still unmaterialized it stays in the plan in seq order.
//
// A superseded row is skipped only when the superseding mutation provably
// preserves its replay effects (supersededSkipPreservesReplay). Otherwise the
// repair fails with ErrMutationChunkBackfillIncompleteCoverage instead of
// counting the row as materialized: a session delete superseded by a session
// recreation would lose its prompt cascade on a fresh import, and an upsert
// whose review_after the superseding upsert omits would lose the dated value
// to the importer's derived default (thread 4951731160). Failing explicitly
// also keeps a successful repair from leaving receipt coverage that
// preparation can never verify for the skipped signature.
func readMutationChunkBackfillCandidatesForRepair(ctx context.Context, query mutationChunkQueryer, project string, materialized map[string]struct{}, report *MutationChunkBackfillReport, progress func(phase string, rows int)) ([]MutationEntry, error) {
	candidates, err := readMutationChunkBackfillJournal(ctx, query, project, report, progress)
	if err != nil {
		return nil, err
	}
	latestMaterialized := make(map[string]mutationChunkJournalCandidate)
	for _, candidate := range candidates {
		if _, ok := materialized[candidate.signature]; !ok {
			continue
		}
		if latest, ok := latestMaterialized[candidate.versionKey]; !ok || candidate.seq > latest.seq {
			latestMaterialized[candidate.versionKey] = candidate
		}
	}
	missing := make([]MutationEntry, 0, len(candidates))
	for _, candidate := range candidates {
		if _, ok := materialized[candidate.signature]; ok {
			report.AlreadyMaterialized++
			continue
		}
		if latest, ok := latestMaterialized[candidate.versionKey]; ok && candidate.seq < latest.seq {
			if !supersededSkipPreservesReplay(candidate, latest) {
				return nil, fmt.Errorf("%w: seq %d %s/%s op %s superseded by materialized seq %d op %s", ErrMutationChunkBackfillIncompleteCoverage, candidate.seq, strings.TrimSpace(candidate.entry.Entity), mutationEntityKey(candidate.entry.Entity, candidate.entry.EntityKey), strings.TrimSpace(candidate.entry.Op), latest.seq, strings.TrimSpace(latest.entry.Op))
			}
			report.AlreadyMaterialized++
			continue
		}
		missing = append(missing, candidate.entry)
	}
	return missing, nil
}

// mutationIsDelete reports whether a journal candidate deletes its entity,
// including session upserts that carry a delete payload (the importer treats
// both representations as a session delete, prompts included).
func mutationIsDelete(candidate mutationChunkJournalCandidate) bool {
	if strings.TrimSpace(candidate.entry.Op) == store.SyncOpDelete {
		return true
	}
	if strings.TrimSpace(candidate.entry.Entity) != store.SyncEntitySession {
		return false
	}
	var payload struct {
		Deleted    bool    `json:"deleted"`
		HardDelete bool    `json:"hard_delete"`
		DeletedAt  *string `json:"deleted_at"`
	}
	if err := json.Unmarshal(candidate.entry.Payload, &payload); err != nil {
		return false
	}
	return payload.Deleted || payload.HardDelete || (payload.DeletedAt != nil && strings.TrimSpace(*payload.DeletedAt) != "")
}

// supersededSkipPreservesReplay reports whether dropping older in favor of the
// newer materialized mutation leaves a fresh manifest import with the same
// final state as replaying both in seq order:
//   - a superseding delete wins outright (the entity ends deleted either way);
//   - an older delete superseded by a recreation keeps its effect except for
//     sessions, whose delete also removes prompts the recreation does not
//     restore — that cascade cannot be preserved by skipping, so it fails;
//   - two upserts preserve only when every payload field the older upsert
//     sets is also set by the newer one; an omitted field (review_after)
//     would fall back to the importer's insert-time default instead of the
//     older value, so omission is not preservation. An explicit null in the
//     newer payload is not preservation either when the older value is
//     non-null: null decodes to nil for the importer's pointer fields (org,
//     last_seen_at, session ended_at/summary, ...), and its update path
//     keeps the existing value, so replaying both rows keeps the older
//     value while skipping imports NULL instead.
func supersededSkipPreservesReplay(older, newer mutationChunkJournalCandidate) bool {
	if mutationIsDelete(newer) {
		return true
	}
	if mutationIsDelete(older) {
		return strings.TrimSpace(older.entry.Entity) != store.SyncEntitySession
	}
	olderFields, err := mutationPayloadFields(older.entry.Payload)
	if err != nil {
		return false
	}
	newerFields, err := mutationPayloadFields(newer.entry.Payload)
	if err != nil {
		return false
	}
	for key, olderValue := range olderFields {
		newerValue, ok := newerFields[key]
		if !ok {
			return false
		}
		if strings.TrimSpace(string(newerValue)) == "null" && strings.TrimSpace(string(olderValue)) != "null" {
			return false
		}
	}
	return true
}

func mutationPayloadFields(payload json.RawMessage) (map[string]json.RawMessage, error) {
	trimmed := strings.TrimSpace(string(payload))
	if trimmed == "" || trimmed == "null" {
		return map[string]json.RawMessage{}, nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(payload, &object); err != nil {
		return nil, err
	}
	return object, nil
}

func existingChunkMutationSignaturesWith(ctx context.Context, query mutationChunkQueryer, project string, progress func(phase string, rows int)) (map[string]struct{}, error) {
	rows, err := query.QueryContext(ctx, `SELECT payload FROM cloud_chunks WHERE project_name = $1`, project)
	if err != nil {
		return nil, fmt.Errorf("cloudstore: query existing chunk mutations: %w", err)
	}
	defer rows.Close()

	signatures := make(map[string]struct{})
	var scanned int
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return nil, fmt.Errorf("cloudstore: scan existing chunk mutations: %w", err)
		}
		chunk, err := engramsync.DecodeHistoricalChunk(payload)
		if err != nil {
			return nil, fmt.Errorf("cloudstore: parse existing chunk mutations: %w", err)
		}
		for _, mutation := range chunk.Mutations {
			if !isChunkMaterializableMutationEntity(mutation.Entity) {
				continue
			}
			sig, err := syncMutationSignature(mutation)
			if err != nil {
				return nil, fmt.Errorf("cloudstore: sign existing chunk mutation %s/%s/%s: %w", mutation.Project, mutation.Entity, mutation.EntityKey, err)
			}
			signatures[sig] = struct{}{}
		}
		if progress != nil {
			scanned++
			progress("chunks", scanned)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cloudstore: iterate existing chunk mutations: %w", err)
	}
	return signatures, nil
}

type materializedMutationChunk struct {
	project   string
	id        string
	createdBy string
	payload   []byte
	counts    chunkSummary
}

func materializedMutationBatchChunks(batch []MutationEntry) ([]materializedMutationChunk, error) {
	if len(batch) == 0 {
		return nil, nil
	}
	groups := make(map[string][]MutationEntry)
	order := make([]string, 0)
	for i, entry := range batch {
		project := strings.TrimSpace(entry.Project)
		if project == "" {
			return nil, fmt.Errorf("cloudstore: materialize mutation batch: entries[%d].project is required", i)
		}
		if _, ok := groups[project]; !ok {
			order = append(order, project)
		}
		groups[project] = append(groups[project], entry)
	}

	chunks := make([]materializedMutationChunk, 0, len(order))
	for _, project := range order {
		payload, counts, err := materializedMutationBatchChunk(groups[project])
		if err != nil {
			return nil, err
		}
		if len(payload) == 0 {
			continue
		}
		chunks = append(chunks, materializedMutationChunk{
			project:   project,
			id:        chunkIDFromPayload(payload),
			createdBy: strings.TrimSpace(groups[project][0].CreatedBy),
			payload:   payload,
			counts:    counts,
		})
	}
	return chunks, nil
}

func materializedMutationBatchChunk(batch []MutationEntry) ([]byte, chunkSummary, error) {
	if len(batch) == 0 {
		return nil, chunkSummary{}, nil
	}
	project := strings.TrimSpace(batch[0].Project)
	chunk := engramsync.ChunkData{Mutations: make([]store.SyncMutation, 0, len(batch))}
	for i, entry := range batch {
		entryProject := strings.TrimSpace(entry.Project)
		if entryProject == "" {
			return nil, chunkSummary{}, fmt.Errorf("cloudstore: materialize mutation batch: entries[%d].project is required", i)
		}
		if project == "" {
			project = entryProject
		}
		if entryProject != project {
			return nil, chunkSummary{}, fmt.Errorf("cloudstore: materialize mutation batch: mixed projects %q and %q", project, entryProject)
		}
		materialized, err := materializeChunkMutation(entryProject, store.SyncMutation{
			Project:   entryProject,
			Entity:    entry.Entity,
			EntityKey: entry.EntityKey,
			Op:        entry.Op,
			Payload:   string(entry.Payload),
		})
		if err != nil {
			return nil, chunkSummary{}, fmt.Errorf("cloudstore: materialize mutation batch entry %d: %w", i, err)
		}
		if materialized == nil {
			continue
		}
		chunk.Mutations = append(chunk.Mutations, store.SyncMutation{
			Project:   materialized.Project,
			Entity:    materialized.Entity,
			EntityKey: materialized.EntityKey,
			Op:        materialized.Op,
			Payload:   string(materialized.Payload),
		})

		if materialized.Op != store.SyncOpUpsert {
			continue
		}
		switch materialized.Entity {
		case store.SyncEntitySession:
			session, err := sessionFromMaterializedMutation(*materialized)
			if err != nil {
				return nil, chunkSummary{}, fmt.Errorf("cloudstore: materialize mutation batch session %q: %w", materialized.EntityKey, err)
			}
			chunk.Sessions = append(chunk.Sessions, session)
		case store.SyncEntityObservation:
			var observation store.Observation
			if err := json.Unmarshal(materialized.Payload, &observation); err != nil {
				return nil, chunkSummary{}, fmt.Errorf("cloudstore: materialize mutation batch observation %q: %w", materialized.EntityKey, err)
			}
			if strings.TrimSpace(observation.SyncID) == "" {
				observation.SyncID = materialized.EntityKey
			}
			chunk.Observations = append(chunk.Observations, observation)
		case store.SyncEntityPrompt:
			var prompt store.Prompt
			if err := json.Unmarshal(materialized.Payload, &prompt); err != nil {
				return nil, chunkSummary{}, fmt.Errorf("cloudstore: materialize mutation batch prompt %q: %w", materialized.EntityKey, err)
			}
			if strings.TrimSpace(prompt.SyncID) == "" {
				prompt.SyncID = materialized.EntityKey
			}
			chunk.Prompts = append(chunk.Prompts, prompt)
		}
	}
	if len(chunk.Mutations) == 0 {
		return nil, chunkSummary{}, nil
	}

	payload, err := json.Marshal(chunk)
	if err != nil {
		return nil, chunkSummary{}, fmt.Errorf("cloudstore: marshal materialized mutation batch chunk: %w", err)
	}
	payload, err = chunkcodec.CanonicalizeForProject(payload, project)
	if err != nil {
		return nil, chunkSummary{}, fmt.Errorf("cloudstore: canonicalize materialized mutation batch chunk: %w", err)
	}
	return payload, chunkSummary{sessions: len(chunk.Sessions), observations: len(chunk.Observations), prompts: len(chunk.Prompts)}, nil
}

func isChunkMaterializableMutationEntity(entity string) bool {
	switch strings.TrimSpace(entity) {
	case store.SyncEntitySession, store.SyncEntityObservation, store.SyncEntityPrompt, store.SyncEntityRelation:
		return true
	default:
		return false
	}
}

func mutationEntrySignature(entry MutationEntry) (string, error) {
	project := strings.TrimSpace(entry.Project)
	if project == "" {
		return "", fmt.Errorf("project is required")
	}
	payload := entry.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}
	mutation, err := chunkcodec.CanonicalizeMutationForProject(store.SyncMutation{
		Entity:    mutationSignatureText(entry.Entity),
		EntityKey: mutationSignatureText(entry.EntityKey),
		Op:        mutationSignatureText(entry.Op),
		Payload:   mutationSignatureText(string(payload)),
	}, mutationSignatureText(project))
	if err != nil {
		return "", err
	}
	return syncMutationSignature(mutation)
}

// mutationSignatureText preserves encoding/json's per-byte replacement for
// malformed legacy strings previously serialized through a chunk.
func mutationSignatureText(value string) string {
	if utf8.ValidString(value) {
		return value
	}
	return string([]rune(value))
}

func syncMutationSignature(mutation store.SyncMutation) (string, error) {
	normalized, err := canonicalMutationPayload([]byte(strings.TrimSpace(mutation.Payload)))
	if err != nil {
		return "", err
	}
	fields := [...]string{
		strings.TrimSpace(mutation.Project),
		strings.TrimSpace(mutation.Entity),
		mutationEntityKey(mutation.Entity, mutation.EntityKey),
		strings.TrimSpace(mutation.Op),
	}
	size := len(fields) + len(normalized)
	for _, field := range fields {
		size += len(field)
	}
	var signature strings.Builder
	signature.Grow(size)
	for _, field := range fields {
		signature.WriteString(field)
		signature.WriteByte(0)
	}
	signature.Write(normalized)
	return signature.String(), nil
}

func canonicalMutationPayload(payload []byte) ([]byte, error) {
	if normalized, ok := marshalNormalizedJSON(payload); ok {
		return normalized, nil
	}
	// Valid JSON numbers outside float64 range retain the original bytes.
	if !json.Valid(payload) {
		return nil, fmt.Errorf("payload is not valid JSON")
	}
	return payload, nil
}

// ListMutationsSince returns mutations with seq > sinceSeq, filtered to allowedProjects.
// If allowedProjects is nil, no project filter is applied (returns all).
// If allowedProjects is non-nil (even empty), only those projects are returned.
// Returns (mutations, hasMore, latestSeq, error).
func (cs *CloudStore) ListMutationsSince(ctx context.Context, sinceSeq int64, limit int, allowedProjects []string) ([]StoredMutation, bool, int64, error) {
	if cs == nil || cs.db == nil {
		return nil, false, 0, fmt.Errorf("cloudstore: not initialized")
	}
	if limit <= 0 || limit > 100 {
		limit = 100
	}

	// If allowedProjects is non-nil but empty, return empty result immediately.
	if allowedProjects != nil && len(allowedProjects) == 0 {
		return []StoredMutation{}, false, 0, nil
	}

	// Fetch limit+1 to detect hasMore.
	fetchLimit := limit + 1

	var rows *sql.Rows
	var err error

	if allowedProjects == nil {
		// No enrollment filter.
		rows, err = cs.db.QueryContext(ctx, `
			SELECT seq, project, entity, entity_key, op, payload::text, occurred_at
			FROM cloud_mutations
			WHERE seq > $1
			ORDER BY seq ASC
			LIMIT $2`,
			sinceSeq, fetchLimit,
		)
	} else {
		// Filter by allowed projects.
		rows, err = cs.db.QueryContext(ctx, `
			SELECT seq, project, entity, entity_key, op, payload::text, occurred_at
			FROM cloud_mutations
			WHERE seq > $1 AND project = ANY($2)
			ORDER BY seq ASC
			LIMIT $3`,
			sinceSeq, allowedProjects, fetchLimit,
		)
	}
	if err != nil {
		return nil, false, 0, fmt.Errorf("cloudstore: list mutations since %d: %w", sinceSeq, err)
	}
	defer rows.Close()

	var all []StoredMutation
	for rows.Next() {
		var m StoredMutation
		var payloadStr string
		var occurredAt time.Time
		if err := rows.Scan(&m.Seq, &m.Project, &m.Entity, &m.EntityKey, &m.Op, &payloadStr, &occurredAt); err != nil {
			return nil, false, 0, fmt.Errorf("cloudstore: scan mutation: %w", err)
		}
		m.Payload = json.RawMessage(payloadStr)
		m.OccurredAt = occurredAt.UTC().Format(time.RFC3339)
		all = append(all, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, 0, fmt.Errorf("cloudstore: iterate mutations: %w", err)
	}

	hasMore := len(all) > limit
	if hasMore {
		all = all[:limit]
	}

	latestSeq := int64(0)
	if len(all) > 0 {
		latestSeq = all[len(all)-1].Seq
	}

	return all, hasMore, latestSeq, nil
}

func parseClientCreatedAt(value string) (*time.Time, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		return nil, fmt.Errorf("cloudstore: invalid client_created_at: %w", err)
	}
	parsed = parsed.UTC()
	return &parsed, nil
}

func chunkIDFromPayload(payload []byte) string {
	return chunkcodec.ChunkID(payload)
}

func normalizeJSON(payload []byte) []byte {
	if normalized, ok := marshalNormalizedJSON(payload); ok {
		return normalized
	}
	return payload
}

func marshalNormalizedJSON(payload []byte) ([]byte, bool) {
	var body any
	if err := json.Unmarshal(payload, &body); err != nil {
		return nil, false
	}
	normalized, err := json.Marshal(body)
	return normalized, err == nil
}

type chunkSummary struct {
	sessions     int
	observations int
	prompts      int
}

func summarizeChunk(payload []byte) chunkSummary {
	var body struct {
		Sessions     []json.RawMessage `json:"sessions"`
		Observations []json.RawMessage `json:"observations"`
		Prompts      []json.RawMessage `json:"prompts"`
	}
	if err := json.Unmarshal(payload, &body); err != nil {
		return chunkSummary{}
	}
	return chunkSummary{
		sessions:     len(body.Sessions),
		observations: len(body.Observations),
		prompts:      len(body.Prompts),
	}
}
