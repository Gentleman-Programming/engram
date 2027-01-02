package cloudserver

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	cloudauth "github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/dashboard"
)

type approvalPilotStore interface {
	pilotPublicationModeReader
	SetPilotPublicationMode(ctx context.Context, mode cloudstore.PublicationMode, actor cloudstore.AuthAuditEvent) error
	SubmitPilotProposal(ctx context.Context, authorID int64, author, title, body string) (cloudstore.PilotSubmission, error)
	PilotSubmissionByAuthor(ctx context.Context, id, authorID int64) (cloudstore.PilotSubmission, error)
	ListPilotProposals(ctx context.Context, actorID int64, reviewer bool) ([]cloudstore.PilotProposal, error)
	ApprovePilotProposal(ctx context.Context, id, reviewer int64) error
	IsProjectSyncEnabled(project string) (bool, error)
}

type pilotPublicationModeReader interface {
	PilotPublicationMode(context.Context) (cloudstore.PublicationMode, error)
}

func WithApprovalPilot(enabled bool) Option {
	return func(s *CloudServer) { s.approvalPilot = enabled }
}

func (s *CloudServer) allowDirectPilotWrite(w http.ResponseWriter, ctx context.Context, project string) bool {
	if !s.approvalPilot || cloudstore.NormalizeProjectGrant(project) != cloudstore.ApprovalPilotProject {
		return true
	}
	reader, ok := s.store.(pilotPublicationModeReader)
	if !ok {
		http.Error(w, "publication mode unavailable", http.StatusServiceUnavailable)
		return false
	}
	mode, err := reader.PilotPublicationMode(ctx)
	if err != nil {
		pilotApprovalError(w, err)
		return false
	}
	if mode == cloudstore.PublicationDirect {
		return true
	}
	writeActionableError(w, http.StatusForbidden, "policy", "approval_required",
		"piloto-producto accepts new shared memories through dashboard approval")
	return false
}

func (s *CloudServer) mountApprovalPilot() {
	protection := http.NewCrossOriginProtection()
	s.mux.HandleFunc("GET "+dashboard.ApprovalPilotPath, s.requireDashboardSession(s.handlePilotProposals))
	s.mux.Handle("POST "+dashboard.ApprovalPilotPath, protection.Handler(s.requireDashboardSession(s.handlePilotSubmit)))
	s.mux.Handle("POST "+dashboard.ApprovalPilotPath+"/{id}/approve", protection.Handler(s.requireDashboardSession(s.handlePilotApprove)))
	s.mux.HandleFunc("GET "+dashboard.PublicationSettingsPath, s.requireDashboardSession(s.handlePilotPublicationSettings))
	s.mux.Handle("POST "+dashboard.PublicationSettingsPath, protection.Handler(s.requireDashboardSession(s.handlePilotPublicationMode)))
	s.mux.HandleFunc("POST /api/projects/"+cloudstore.ApprovalPilotProject+"/learning", s.withAuth(s.handlePilotLearningAPI))
	s.mux.HandleFunc("GET /api/projects/"+cloudstore.ApprovalPilotProject+"/proposals", s.withAuth(s.handlePilotListProposalsAPI))
	s.mux.HandleFunc("POST /api/projects/"+cloudstore.ApprovalPilotProject+"/proposals/{id}/approve", s.withAuth(s.handlePilotApproveAPI))
}

func (s *CloudServer) approvalPilotActor(r *http.Request) (cloudauth.Principal, int64, bool) {
	if !s.approvalPilot || s.principalProject == nil {
		return cloudauth.Principal{}, 0, false
	}
	p, ok := s.dashboardPrincipalFromRequest(r)
	if !ok {
		return cloudauth.Principal{}, 0, false
	}
	id, authorized := s.pilotPrincipalAccess(r.Context(), p)
	return p, id, authorized
}

func (s *CloudServer) pilotPrincipalAccess(ctx context.Context, p cloudauth.Principal) (int64, bool) {
	if s.principalProject == nil || !p.Enabled || p.Kind != cloudauth.PrincipalKindHuman || p.Source != cloudauth.PrincipalSourceManagedToken {
		return 0, false
	}
	id, err := strconv.ParseInt(p.ID, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	err = s.principalProject.AuthorizeProjectForPrincipal(ctx, p, cloudstore.ApprovalPilotProject)
	return id, err == nil
}

func (s *CloudServer) canOpenApprovalPilot(r *http.Request) bool {
	_, _, ok := s.approvalPilotActor(r)
	return ok
}

func (s *CloudServer) pilotRequest(w http.ResponseWriter, r *http.Request) (approvalPilotStore, cloudauth.Principal, int64, bool) {
	w.Header().Set("Cache-Control", "no-store")
	p, id, ok := s.approvalPilotActor(r)
	if !ok {
		http.Error(w, "Acceso al piloto requerido.", http.StatusForbidden)
		return nil, p, 0, false
	}
	store, ok := s.store.(approvalPilotStore)
	if !ok {
		http.Error(w, "Bandeja no disponible.", http.StatusServiceUnavailable)
	}
	return store, p, id, ok
}

func (s *CloudServer) handlePilotProposals(w http.ResponseWriter, r *http.Request) {
	store, p, id, ok := s.pilotRequest(w, r)
	if !ok {
		return
	}
	reviewer := p.Role == cloudauth.RoleAdmin
	mode, err := store.PilotPublicationMode(r.Context())
	if err != nil {
		pilotApprovalError(w, err)
		return
	}
	proposals, err := store.ListPilotProposals(r.Context(), id, reviewer)
	if err != nil {
		pilotApprovalError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	var receipt string
	if submissionID, err := strconv.ParseInt(r.URL.Query().Get("envio"), 10, 64); err == nil && submissionID > 0 && !reviewer {
		submission, err := store.PilotSubmissionByAuthor(r.Context(), submissionID, id)
		if err != nil && !errors.Is(err, cloudstore.ErrPilotProposalNotFound) {
			pilotApprovalError(w, err)
			return
		}
		if err == nil {
			receipt = pilotSubmissionMessage(submission.Published)
		}
	}
	title := "Compartir aprendizaje"
	if reviewer {
		title = "Bandeja de aprobación"
	}
	page := dashboard.ApprovalPilotPage(proposals, reviewer, mode, receipt)
	if err := dashboard.Layout(title, p.DisplayName, "projects", reviewer, s.version, page).Render(r.Context(), w); err != nil {
		log.Printf("approval pilot render: %v", err)
	}
}

func (s *CloudServer) handlePilotPublicationSettings(w http.ResponseWriter, r *http.Request) {
	store, p, _, ok := s.pilotRequest(w, r)
	if !ok {
		return
	}
	if p.Role != cloudauth.RoleAdmin {
		http.Error(w, "Solo un administrador del piloto puede configurar la política.", http.StatusForbidden)
		return
	}
	mode, err := store.PilotPublicationMode(r.Context())
	if err != nil {
		pilotApprovalError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	page := dashboard.PublicationSettingsPage(mode)
	if err := dashboard.Layout("Política de publicación", p.DisplayName, "admin", true, s.version, page).Render(r.Context(), w); err != nil {
		log.Printf("publication settings render: %v", err)
	}
}

func (s *CloudServer) handlePilotPublicationMode(w http.ResponseWriter, r *http.Request) {
	store, p, _, ok := s.pilotRequest(w, r)
	if !ok {
		return
	}
	if p.Role != cloudauth.RoleAdmin {
		http.Error(w, "Solo un administrador del piloto puede cambiar el modo.", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Formulario inválido.", http.StatusBadRequest)
		return
	}
	mode := cloudstore.PublicationMode(r.PostForm.Get("mode"))
	if !mode.Valid() {
		http.Error(w, "Elegí un modo de publicación válido.", http.StatusBadRequest)
		return
	}
	audit := adminAuditEvent(p, "project.publication_mode", "", cloudstore.ApprovalPilotProject, map[string]any{
		"mode": string(mode),
	})
	if err := store.SetPilotPublicationMode(r.Context(), mode, audit); err != nil {
		pilotApprovalError(w, err)
		return
	}
	http.Redirect(w, r, dashboard.PublicationSettingsPath, http.StatusSeeOther)
}

func (s *CloudServer) handlePilotSubmit(w http.ResponseWriter, r *http.Request) {
	store, p, id, ok := s.pilotRequest(w, r)
	if !ok {
		return
	}
	if p.Role != cloudauth.RoleMember {
		http.Error(w, "El envío de propuestas está habilitado para miembros del piloto.", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Formulario inválido.", http.StatusBadRequest)
		return
	}
	title, body, valid := pilotLearningText(r.PostForm.Get("title"), r.PostForm.Get("body"))
	if !valid {
		http.Error(w, "Ingresá un título de hasta 160 caracteres y una memoria de hasta 4000.", http.StatusBadRequest)
		return
	}
	submission, err := store.SubmitPilotProposal(r.Context(), id, p.DisplayName, title, body)
	if errors.Is(err, cloudstore.ErrPilotPublicationPaused) {
		http.Error(w, "La sincronización del piloto está pausada.", http.StatusConflict)
		return
	}
	if err != nil {
		pilotApprovalError(w, err)
		return
	}
	http.Redirect(w, r, dashboard.ApprovalPilotPath+"?envio="+strconv.FormatInt(submission.ID, 10), http.StatusSeeOther)
}

func (s *CloudServer) handlePilotLearningAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := PrincipalFromContext(r.Context())
	id, allowed := s.pilotPrincipalAccess(r.Context(), p)
	if !allowed || p.Role != cloudauth.RoleMember {
		jsonResponse(w, http.StatusForbidden, map[string]string{"error": "project_learning_forbidden"})
		return
	}
	store, ok := s.store.(approvalPilotStore)
	if !ok {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "project_learning_unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	var req struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	err := decodeJSONBody(r, &req)
	title, body, valid := pilotLearningText(req.Title, req.Body)
	if err != nil || !valid {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "invalid_learning"})
		return
	}
	submission, err := store.SubmitPilotProposal(r.Context(), id, p.DisplayName, title, body)
	if errors.Is(err, cloudstore.ErrPilotPublicationPaused) {
		jsonResponse(w, http.StatusConflict, map[string]string{"error": "sync_paused"})
		return
	}
	if err != nil {
		pilotApprovalError(w, err)
		return
	}
	status, publication := http.StatusAccepted, "pending_approval"
	if submission.Published {
		status, publication = http.StatusCreated, "published"
	}
	jsonResponse(w, status, map[string]any{
		"id": submission.ID, "status": publication, "message": pilotSubmissionMessage(submission.Published),
	})
}

func pilotSubmissionMessage(published bool) string {
	if published {
		return "Publicado en el proyecto."
	}
	return "Enviado a revisión. Queda pendiente de aprobación."
}

func pilotLearningText(title, body string) (string, string, bool) {
	title, body = strings.TrimSpace(title), strings.TrimSpace(body)
	return title, body, title != "" && body != "" && validPilotText(title, 160) && validPilotText(body, 4000)
}

func validPilotText(value string, limit int) bool {
	return utf8.ValidString(value) && utf8.RuneCountInString(value) <= limit && !strings.ContainsRune(value, 0)
}

func (s *CloudServer) handlePilotApprove(w http.ResponseWriter, r *http.Request) {
	store, p, reviewer, ok := s.pilotRequest(w, r)
	if !ok {
		return
	}
	if p.Role != cloudauth.RoleAdmin {
		http.Error(w, "Solo un administrador del piloto puede aprobar.", http.StatusForbidden)
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	switch err := approvePilotProposal(r.Context(), store, id, reviewer); {
	case errors.Is(err, cloudstore.ErrPilotPublicationPaused):
		http.Error(w, "La sincronización del piloto está pausada.", http.StatusConflict)
	case errors.Is(err, cloudstore.ErrPilotProposalNotFound):
		http.NotFound(w, r)
	case errors.Is(err, cloudstore.ErrPilotSelfApproval):
		http.Error(w, "El autor no puede aprobar su propia propuesta.", http.StatusForbidden)
	case err != nil:
		pilotApprovalError(w, err)
	default:
		http.Redirect(w, r, dashboard.ApprovalPilotPath, http.StatusSeeOther)
	}
}

func approvePilotProposal(ctx context.Context, store approvalPilotStore, id, reviewer int64) error {
	enabled, err := store.IsProjectSyncEnabled(cloudstore.ApprovalPilotProject)
	if err != nil {
		return err
	}
	if !enabled {
		return cloudstore.ErrPilotPublicationPaused
	}
	return store.ApprovePilotProposal(ctx, id, reviewer)
}

func pilotApprovalError(w http.ResponseWriter, err error) {
	log.Printf("approval pilot store: %v", err)
	http.Error(w, "La bandeja no pudo completar la operación.", http.StatusInternalServerError)
}
