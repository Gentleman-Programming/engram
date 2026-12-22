package agentops

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

// SearchPreviews loads bounded hits and their annotations under one request context.
func SearchPreviews(ctx context.Context, s *store.Store, query string, opts store.SearchOptions) ([]store.SearchPreviewResult, map[string]store.ObservationRelations, error) {
	hits, err := s.SearchPreviewsContext(ctx, query, opts)
	if err != nil {
		return nil, nil, err
	}
	relations, err := s.SearchPreviewRelationsContext(ctx, hits)
	return hits, relations, err
}

// SearchSummary is the result count shared by MCP and compact HTTP. Unless every
// term was required, hits are no proof that the topic exists, and it says so.
func SearchSummary(count int, matchMode string) string {
	summary := fmt.Sprintf("Found %d memories", count)
	const mayBePartial = " (they may not contain every term; if they are off topic, try other keywords)"
	switch matchMode {
	case "all":
		return summary
	case "any":
		return summary + ", ordered by relevance" + mayBePartial
	default:
		return summary + ", best full matches first, then by relevance" + mayBePartial
	}
}

// HistoryCursor validates a supplied JSON number before conversion to int64.
func HistoryCursor(raw any) (int64, error) {
	f, ok := raw.(float64)
	if !ok || f < 0 || math.Trunc(f) != f || f >= 0x1p63 {
		return 0, errors.New("history_cursor must be a non-negative integer")
	}
	return int64(f), nil
}

// HistoryVersion omits the internal row and observation IDs.
type HistoryVersion struct {
	Version   int    `json:"version"`
	Title     string `json:"title"`
	Content   string `json:"content"`
	CreatedAt string `json:"created_at"`
}

type ObservationHistory struct {
	History            []HistoryVersion `json:"history"`
	VersionCount       int              `json:"version_count"`
	HistoryTruncated   bool             `json:"history_truncated,omitempty"`
	HistoryFromVersion int              `json:"history_from_version,omitempty"`
	HistoryCursor      int64            `json:"history_cursor,omitempty"`
}

// ReadHistory returns a chronological page after the caller loads the observation.
func ReadHistory(s *store.Store, id, cursor int64) (ObservationHistory, error) {
	page, err := s.GetObservationVersionPage(id, store.DefaultObservationVersionPageSize, cursor)
	if err != nil {
		return ObservationHistory{}, err
	}
	out := ObservationHistory{History: make([]HistoryVersion, 0, len(page.Versions)), VersionCount: page.Total}
	for _, v := range page.Versions {
		out.History = append(out.History, HistoryVersion{Version: v.Version, Title: v.Title, Content: v.Content, CreatedAt: v.CreatedAt})
	}
	if page.HasMore {
		out.HistoryTruncated = true
		out.HistoryFromVersion = page.Versions[0].Version
		out.HistoryCursor = page.NextCursor
	}
	return out, nil
}

// MaxContextBytes caps explicit context budgets across transports.
const MaxContextBytes = 64 * 1024

// FormatContext preserves the store's zero-budget default for callers without
// an explicit limit. Callers reserve space for any transport-specific suffix.
func FormatContext(ctx context.Context, s *store.Store, project, scope string, opts store.ContextOptions) (string, error) {
	opts.MaxBytes = min(opts.MaxBytes, MaxContextBytes)
	return s.FormatContextWithOptionsContext(ctx, project, scope, opts)
}
