package cloudserver

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	cloudauth "github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/dashboard"
	"github.com/a-h/templ"
)

type dashboardGroupStore interface {
	ListGroups(context.Context) ([]cloudstore.Group, error)
	CreateGroup(context.Context, string, string, string) (string, error)
	UpdateGroup(context.Context, string, string, string, string) error
	DeleteGroup(context.Context, string, string) error
	AddGroupMember(context.Context, string, string, string) error
	RemoveGroupMember(context.Context, string, string, string) error
	GrantGroupProject(context.Context, string, string, string) error
	RevokeGroupProject(context.Context, string, string, string) error
	ListEffectiveProjectGrants(context.Context, string) ([]cloudstore.EffectiveProjectGrant, error)
	ListEffectiveProjectUsers(context.Context, string) ([]cloudstore.EffectiveProjectGrant, error)
	GetProjectSyncControl(string) (*cloudstore.ProjectSyncControl, error)
}

const groupsPath = "/dashboard/admin/groups"

func (s *CloudServer) mountDashboardGroups() {
	for _, pattern := range []string{
		"GET " + groupsPath,
		"GET " + groupsPath + "/{groupID}",
		"GET /dashboard/admin/users/{principalID}/access",
		"GET /dashboard/admin/project-access",
		"POST " + groupsPath,
		"POST " + groupsPath + "/{groupID}/{action}",
		// Override the dashboard's GET catch-all on mutation URLs.
		"GET " + groupsPath + "/{groupID}/{action}",
	} {
		s.mux.HandleFunc(pattern, s.requireDashboardSession(s.handleDashboardGroups))
	}
}

func validGroupEntityID(id string) bool {
	n, err := strconv.ParseInt(id, 10, 64)
	return err == nil && n > 0 && strconv.FormatInt(n, 10) == id
}

// Reject paths before normalization can turn them into another project's ID.
func groupProjectID(values url.Values) string {
	raw := values.Get("project")
	if len(values["project"]) != 1 || strings.ContainsAny(raw, "/\\\x00\r\n") {
		return ""
	}
	project := cloudstore.NormalizeProjectGrant(raw)
	if project == "." || project == ".." {
		return ""
	}
	return project
}

func (s *CloudServer) handleDashboardGroups(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireManagedAdmin(w, r)
	if !ok {
		return
	}
	if actor.Source != cloudauth.PrincipalSourceManagedWeb {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	store, ok := s.adminIdentity.(dashboardGroupStore)
	if !ok {
		http.Error(w, "group administration unavailable", http.StatusInternalServerError)
		return
	}
	for _, id := range []string{r.PathValue("groupID"), r.PathValue("principalID")} {
		if id != "" && !validGroupEntityID(id) {
			http.Error(w, "invalid identifier", http.StatusBadRequest)
			return
		}
	}
	if r.Method == http.MethodPost {
		changeDashboardGroup(w, r, store, actor.ID)
		return
	}
	if r.PathValue("action") != "" {
		w.Header().Set("Allow", "POST")
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	page, err := s.dashboardGroupPage(r, store)
	if err != nil {
		groupError(w, err)
		return
	}
	renderDashboardAdminComponent(w, r, s.dashboardAdminLayout(r, "Groups and access", page))
}

var errGroupInput = errors.New("invalid group or project input")

func groupError(w http.ResponseWriter, err error) {
	var state interface{ SQLState() string }
	if errors.As(err, &state) {
		switch state.SQLState() {
		case "23505":
			http.Error(w, "group or assignment already exists", http.StatusConflict)
			return
		case "23503":
			err = sql.ErrNoRows
		}
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		http.Error(w, "group, user or assignment not found", http.StatusNotFound)
	case errors.Is(err, errGroupInput):
		http.Error(w, errGroupInput.Error(), http.StatusBadRequest)
	default:
		http.Error(w, "could not process group access", http.StatusInternalServerError)
	}
}

func changeDashboardGroup(w http.ResponseWriter, r *http.Request, store dashboardGroupStore, actor string) {
	if !parseDashboardMutationForm(w, r) {
		return
	}
	ctx := cloudstore.WithManagedGroupPeer(r.Context(), webIP(r))
	id, action := r.PathValue("groupID"), r.PathValue("action")
	var err error
	switch action {
	case "", "update":
		name := strings.TrimSpace(r.PostForm.Get("name"))
		desc := strings.TrimSpace(r.PostForm.Get("description"))
		if name == "" || len(r.PostForm["name"]) != 1 || len(r.PostForm["description"]) > 1 {
			err = errGroupInput
		} else if action == "" {
			id, err = store.CreateGroup(ctx, actor, name, desc)
		} else {
			err = store.UpdateGroup(ctx, actor, id, name, desc)
		}
	case "delete":
		err = store.DeleteGroup(ctx, actor, id)
		id = ""
	case "add", "remove":
		member := r.PostForm.Get("principal_id")
		if len(r.PostForm["principal_id"]) != 1 || !validGroupEntityID(member) {
			err = errGroupInput
		} else if action == "add" {
			err = store.AddGroupMember(ctx, actor, id, member)
		} else {
			err = store.RemoveGroupMember(ctx, actor, id, member)
		}
	case "grant", "revoke":
		project := groupProjectID(r.PostForm)
		if project == "" {
			err = errGroupInput
		} else if action == "grant" {
			err = store.GrantGroupProject(ctx, actor, id, project)
		} else {
			err = store.RevokeGroupProject(ctx, actor, id, project)
		}
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		groupError(w, err)
		return
	}
	target := groupsPath
	if id != "" {
		target += "/" + id
	}
	redirectDashboardAdmin(w, r, target)
}

func (s *CloudServer) dashboardGroupPage(r *http.Request, store dashboardGroupStore) (templ.Component, error) {
	ctx := r.Context()
	groups, err := store.ListGroups(ctx)
	if err != nil {
		return nil, err
	}
	if r.Pattern == "GET "+groupsPath {
		return dashboard.GroupsPage(groups), nil
	}
	users, err := s.adminIdentity.ListHumanUsers(ctx)
	if err != nil {
		return nil, err
	}
	if id := r.PathValue("groupID"); id != "" {
		for _, g := range groups {
			if g.ID == id {
				return dashboard.GroupDetailPage(g, users), nil
			}
		}
		return nil, sql.ErrNoRows
	}
	if id := r.PathValue("principalID"); id != "" {
		for _, user := range users {
			if user.PrincipalID == id {
				grants, err := store.ListEffectiveProjectGrants(ctx, id)
				if err != nil {
					return nil, err
				}
				return dashboard.UserAccessPage(user, groups, grants), nil
			}
		}
		return nil, sql.ErrNoRows
	}
	project := groupProjectID(r.URL.Query())
	if project == "" {
		return nil, errGroupInput
	}
	grants, err := store.ListEffectiveProjectUsers(ctx, project)
	if err != nil {
		return nil, err
	}
	control, err := store.GetProjectSyncControl(project)
	if err != nil {
		return nil, err
	}
	names := make(map[string]string, len(users))
	for _, user := range users {
		names[user.PrincipalID] = user.Username
	}
	return dashboard.ProjectAccessPage(project, control, groups, grants, names), nil
}
