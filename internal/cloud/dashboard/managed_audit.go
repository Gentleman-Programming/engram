package dashboard

import (
	"net/url"
	"strconv"
)

type ManagedAuditRow struct {
	ID       string `json:"id"`
	UTC      string `json:"utc"`
	Actor    string `json:"actor"`
	Source   string `json:"source"`
	IP       string `json:"ip"`
	Action   string `json:"action"`
	Target   string `json:"target"`
	Project  string `json:"project"`
	GroupID  string `json:"group_id"`
	TokenID  string `json:"token_id"`
	Outcome  string `json:"outcome"`
	Previous *bool  `json:"previous"`
	New      *bool  `json:"new"`
}

func ManagedAuditColumns() []string {
	return []string{"ID", "UTC", "Actor", "Source", "IP", "Action", "Target", "Project", "Group ID", "Token ID", "Outcome", "Previous", "New"}
}

func (r ManagedAuditRow) Cells() []string {
	flag := func(v *bool) string {
		if v == nil {
			return ""
		}
		return strconv.FormatBool(*v)
	}
	return []string{r.ID, r.UTC, r.Actor, r.Source, r.IP, r.Action, r.Target, r.Project, r.GroupID, r.TokenID, r.Outcome, flag(r.Previous), flag(r.New)}
}

func managedAuditURL(q url.Values, page int, suffix string) string {
	params := make(url.Values, len(q)+1)
	for k, v := range q {
		params[k] = v
	}
	params.Set("page", strconv.Itoa(page))
	return "/dashboard/admin/audit" + suffix + "?" + params.Encode()
}
