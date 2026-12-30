package cloudserver

import (
	"context"
	"encoding/csv"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	cloudauth "github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/dashboard"
)

const auditPath = "/dashboard/admin/audit"
const auditPageSize = 50

type dashboardAuditStore interface {
	QueryAuthAudit(context.Context, cloudstore.AuthAuditFilter, int, int) ([]cloudstore.AuthAuditEvent, int, error)
}

func auditFilters(q url.Values) (cloudstore.AuthAuditFilter, int, bool) {
	f := cloudstore.AuthAuditFilter{
		Actor: q.Get("actor"), Target: q.Get("target"), Resource: q.Get("resource"),
		Action: q.Get("action"), Outcome: q.Get("outcome"),
	}
	for key, dst := range map[string]*time.Time{"from": &f.From, "to": &f.To} {
		if raw := q.Get(key); raw != "" {
			date, err := time.Parse(time.DateOnly, raw)
			if err != nil || date.Year() < 1 {
				return f, 0, false
			}
			*dst = date
		}
	}
	if q.Get("to") != "" {
		if f.From.After(f.To) {
			return f, 0, false
		}
		f.To = f.To.AddDate(0, 0, 1)
	}
	if !q.Has("page") {
		return f, 1, true
	}
	page, err := strconv.Atoi(q.Get("page"))
	return f, page, err == nil && page > 0 && page <= math.MaxInt/auditPageSize && strconv.Itoa(page) == q.Get("page")
}

func (s *CloudServer) handleDashboardAudit(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireManagedAdmin(w, r)
	if !ok {
		return
	}
	if actor.Source != cloudauth.PrincipalSourceManagedWeb {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	for key, values := range q {
		switch key {
		case "from", "to", "actor", "target", "resource", "action", "outcome", "page":
			if len(values) != 1 {
				http.Error(w, "duplicate audit filter", http.StatusBadRequest)
				return
			}
		default:
			q.Del(key)
		}
	}
	f, page, valid := auditFilters(q)
	if err != nil || !valid {
		http.Error(w, "invalid audit dates or page", http.StatusBadRequest)
		return
	}
	store, ok := s.adminIdentity.(dashboardAuditStore)
	if !ok {
		http.Error(w, "audit log unavailable", http.StatusInternalServerError)
		return
	}
	events, total, err := store.QueryAuthAudit(r.Context(), f, auditPageSize, (page-1)*auditPageSize)
	if err != nil {
		http.Error(w, "could not load audit log", http.StatusInternalServerError)
		return
	}
	rows := make([]dashboard.ManagedAuditRow, len(events))
	for i, event := range events {
		rows[i] = auditRow(event)
	}
	w.Header().Set("Cache-Control", "no-store")
	switch r.URL.Path {
	case auditPath + "/export.json":
		w.Header().Set("Content-Disposition", `attachment; filename="audit-page.json"`)
		jsonResponse(w, http.StatusOK, rows)
	case auditPath + "/export.csv":
		w.Header().Set("Content-Disposition", `attachment; filename="audit-page.csv"`)
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		out := csv.NewWriter(w)
		if out.Write(dashboard.ManagedAuditColumns()) != nil {
			return
		}
		for _, row := range rows {
			cells := row.Cells()
			for i, cell := range cells {
				if trimmed := strings.TrimSpace(cell); trimmed != "" && strings.ContainsAny(trimmed[:1], "=+-@") {
					cells[i] = "'" + cell
				}
			}
			if out.Write(cells) != nil {
				return
			}
		}
		out.Flush()
	default:
		content := dashboard.ManagedAudit(rows, q, page, page*auditPageSize < total)
		renderDashboardAdminComponent(w, r, s.dashboardAdminLayout(r, "Audit Log", content))
	}
}

// Only typed, non-sensitive metadata belongs in the shared browser/export view.
func auditRow(e cloudstore.AuthAuditEvent) dashboard.ManagedAuditRow {
	row := dashboard.ManagedAuditRow{
		ID: e.ID, UTC: e.OccurredAt.UTC().Format(time.RFC3339Nano),
		Actor: e.ActorPrincipalID, Source: e.ActorSource, Action: e.Action,
		Target: e.TargetPrincipalID, Project: e.Project, Outcome: e.Outcome,
	}
	raw, _ := e.Metadata["ip"].(string)
	if ip, err := netip.ParseAddr(raw); err == nil && ip.Zone() == "" {
		row.IP = ip.String()
	}
	if id, _ := e.Metadata["group_id"].(string); validGroupEntityID(id) {
		row.GroupID = id
	}
	if e.Action == authAuditActionTokenCreate || e.Action == authAuditActionTokenRevoke {
		if id, _ := e.Metadata["id"].(string); validGroupEntityID(id) {
			row.TokenID = id
		}
	}
	if v, ok := e.Metadata["previous"].(bool); ok {
		row.Previous = &v
	}
	if v, ok := e.Metadata["new"].(bool); ok {
		row.New = &v
	}
	return row
}
