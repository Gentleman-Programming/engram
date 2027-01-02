package main

import (
	"crypto/hmac"
	"crypto/sha1"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

func TestManagedCloudAccessIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	managedCloudEnv(t)
	dsn := openIsolatedCloudRuntimeSchema(t)
	t.Setenv("ENGRAM_DATABASE_URL", dsn)
	t.Setenv("ENGRAM_CLOUD_STARTUP_RECEIPT_DIR", "")
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	rt, err := newCloudRuntime(ctx, cloud.ConfigFromEnv())
	check(err)
	cloudRuntime := rt.(*defaultCloudRuntime)
	store, handler := cloudRuntime.store, cloudRuntime.server.Handler()
	defer func() { _ = store.Close() }()

	var deviceTokens []string
	web := func(path, form string, session *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		method := http.MethodGet
		if form != "" || strings.HasSuffix(path, "/revoke") {
			method = http.MethodPost
		}
		r := httptest.NewRequest(method, "https://example.test/dashboard/"+path, strings.NewReader(form))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("X-Forwarded-For", "203.0.113.8")
		if session != nil {
			r.AddCookie(session)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: got %d cache=%q, want %d no-store", method, path, w.Code, w.Header().Get("Cache-Control"), want)
		}
		for _, token := range deviceTokens {
			if strings.Contains(w.Body.String(), token) || strings.Contains(fmt.Sprint(w.Header()), token) {
				t.Fatal("device token redisplayed")
			}
		}
		return w
	}
	const adminPassword, memberPassword = "admin-password", "member-password"
	secrets := []string{managedBootstrapToken, adminPassword, memberPassword}
	capture := func(w *httptest.ResponseRecorder, pattern string) []string {
		t.Helper()
		matches := regexp.MustCompile(pattern).FindAllStringSubmatch(w.Body.String(), -1)
		if len(matches) == 0 {
			t.Fatal("missing credential in dashboard response")
		}
		values := make([]string, len(matches))
		for i, m := range matches {
			values[i] = m[1]
		}
		secrets = append(secrets, values...)
		return values
	}
	cookie := func(w *httptest.ResponseRecorder) *http.Cookie {
		t.Helper()
		cookies := w.Result().Cookies()
		if len(cookies) != 1 || cookies[0].Value == "" || cookies[0].Path != "/dashboard" {
			t.Fatal("expected one dashboard-scoped session")
		}
		secrets = append(secrets, cookies[0].Value)
		return cookies[0]
	}
	setup := func(page *httptest.ResponseRecorder, password, temporary string) []string {
		t.Helper()
		session := cookie(page)
		seed, err := base32.StdEncoding.DecodeString(capture(page, `<code>([A-Z2-7]+)</code>`)[0])
		check(err)
		code := func() string {
			// The server accepts only the current 30-second step.
			if left := time.Until(time.Now().Truncate(30 * time.Second).Add(30 * time.Second)); left < time.Second {
				time.Sleep(left)
			}
			mac := hmac.New(sha1.New, seed)
			mac.Write(binary.BigEndian.AppendUint64(nil, uint64(time.Now().Unix()/30)))
			h := mac.Sum(nil)
			otp := fmt.Sprintf("%06d", (binary.BigEndian.Uint32(h[h[19]&15:])&0x7fffffff)%1000000)
			secrets = append(secrets, otp)
			return otp
		}
		if temporary != "" {
			web("activity", "", session, 303)
			web("setup", "password="+temporary+"&code="+code(), session, 401)
			web("setup", "password="+password, session, 401)
		}
		w := web("setup", "password="+password+"&code="+code(), session, 200)
		// Enrollment consumes this TOTP step. Sign in with a fresh backup code.
		return capture(w, `<li><code>([^<]+)</code>`)
	}

	bootstrap := web("bootstrap", "username=alice&token="+managedBootstrapToken, nil, 200)
	backup := setup(bootstrap, adminPassword, "")
	admin := cookie(web("login", "username=alice&password="+adminPassword+"&code="+backup[0], nil, 303))
	actor, err := store.DashboardCredentialsByUsername(ctx, "alice")
	check(err)
	web("admin/users", "username=bob&display_name=Bob&role=member", admin, 303)
	users, err := store.ListHumanUsers(ctx)
	check(err)
	var id string
	for _, user := range users {
		if user.Username == "bob" && user.Role == cloudstore.PrincipalRoleMember {
			id = user.PrincipalID
		}
	}
	if id == "" {
		t.Fatal("member not created")
	}
	detail := "admin/users/" + id
	issuePath := detail + "/provisional"
	csrf := httptest.NewRequest(http.MethodPost, "https://example.test/dashboard/"+issuePath, nil)
	csrf.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	csrf.Header.Set("Origin", "https://other.test")
	csrf.AddCookie(admin)
	denied := httptest.NewRecorder()
	handler.ServeHTTP(denied, csrf)
	if _, err := store.DashboardCredentialsByID(ctx, id); denied.Code != 403 || !errors.Is(err, cloudstore.ErrDashboardCredentials) {
		t.Fatalf("cross-origin issuance: status %d, credential lookup %v", denied.Code, err)
	}
	const reveal = `<pre class="token-reveal">([^<]+)</pre>`
	issue := func() string {
		t.Helper()
		w := web(issuePath, "principal_id="+actor.PrincipalID, admin, 200)
		password := capture(w, reveal)[0]
		if strings.Count(w.Body.String(), password) != 1 || strings.Contains(fmt.Sprint(w.Header()), password) || strings.Contains(web(detail, "", admin, 200).Body.String(), password) {
			t.Fatal("temporary password not confined to one reveal")
		}
		return password
	}
	temporary := issue()
	login := "username=bob&password="
	page := web("login", login+temporary, nil, 200)
	web("login", login+temporary, nil, 401)
	backup = setup(page, memberPassword, temporary)
	if len(backup) < 2 {
		t.Fatal("need a second unused backup code to check revocation")
	}
	web("login", login+memberPassword, nil, 401)
	member := cookie(web("login", login+memberPassword+"&code="+backup[0], nil, 303))
	web("admin/users/"+actor.PrincipalID+"/provisional", "issue=1", member, 403)
	web(detail+"/tokens", "name=device", admin, 403)
	device := func(name string) string {
		t.Helper()
		w := web("tokens", "name="+name, member, 200)
		token := capture(w, reveal)[0]
		if strings.Count(w.Body.String(), token) != 1 || strings.Contains(fmt.Sprint(w.Header()), token) {
			t.Fatal("device token not confined to one reveal")
		}
		deviceTokens = append(deviceTokens, token)
		if len(web("login", "token="+token, nil, 401).Result().Cookies()) != 0 {
			t.Fatal("device token issued a dashboard cookie")
		}
		return token
	}
	laptop, desktop := device("device"), device("desktop")
	tokens, err := store.ListPrincipalTokens(ctx, id)
	check(err)
	ids := map[string]string{}
	for _, token := range tokens {
		ids[token.Name] = token.ID
	}
	if len(tokens) != 2 || ids["device"] == "" || ids["desktop"] == "" {
		t.Fatal("expected two member devices")
	}
	web("tokens", "", member, 200)
	web(detail, "", admin, 200)

	_, err = store.CreateProjectGrant(ctx, cloudstore.CreateProjectGrantParams{PrincipalID: id, Project: "docs", GrantedByPrincipalID: actor.PrincipalID})
	check(err)
	grantGroup := func(name string) string {
		t.Helper()
		group, err := store.CreateGroup(ctx, actor.PrincipalID, name, "")
		check(err)
		check(store.AddGroupMember(ctx, actor.PrincipalID, group, id))
		check(store.GrantGroupProject(ctx, actor.PrincipalID, group, "docs"))
		return group
	}
	first, second := grantGroup("Editors"), grantGroup("Reviewers")
	push := func(token, key string, want int) {
		t.Helper()
		payload := fmt.Sprintf(`{"created_by":"bob","entries":[{"project":"docs","entity":"session","entity_key":"%[1]s","op":"upsert","payload":{"id":"%[1]s","directory":"/tmp/docs"}}]}`, key)
		r := httptest.NewRequest(http.MethodPost, "/sync/mutations/push", strings.NewReader(payload))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("push: got %d want %d", w.Code, want)
		}
	}
	pull := func(token string, want int) {
		t.Helper()
		if got, _ := doBearerRequest(t, handler, http.MethodGet, "/sync/pull?project=docs", token); got != want {
			t.Fatalf("pull: got %d want %d", got, want)
		}
	}
	access := func(want int) {
		t.Helper()
		web("projects/docs", "", member, want)
		pull(desktop, want)
	}
	pull(laptop, 200)
	pull(desktop, 200)
	ownerPath := "tokens/" + ids["device"] + "/revoke"
	adminPath := "admin/tokens/" + ids["desktop"] + "/revoke"
	web("tokens/0"+ids["device"]+"/revoke", "", member, 404)
	web("admin/tokens/0/revoke", "reason=missing", admin, 400)
	web(ownerPath, "", admin, 404)
	web(adminPath, "reason=denied", member, 403)

	db, err := sql.Open("pgx", dsn)
	check(err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(ctx, `ALTER TABLE cloud_auth_audit_log ADD CONSTRAINT reject_revoke CHECK (action <> 'token.revoke')`)
	check(err)
	web(ownerPath, "", member, 500)
	web(adminPath, "reason=retired", admin, 500)
	remaining, err := store.ListPrincipalTokens(ctx, id)
	check(err)
	if len(remaining) != 2 {
		t.Fatal("rejected revocations changed token count")
	}
	for _, token := range remaining {
		if token.RevokedAt != nil || token.RevokedByPrincipalID != "" || token.RevocationReason != "" {
			t.Errorf("rejected revocation changed device %s", token.ID)
		}
	}
	pull(laptop, 200)
	pull(desktop, 200)
	_, err = db.ExecContext(ctx, `ALTER TABLE cloud_auth_audit_log DROP CONSTRAINT reject_revoke`)
	check(err)
	var afterRevoke, afterGrantRemoval func()
	wantChunks := 1 // The authorized mutation push below.
	// Go's native Windows and macOS trust stores do not use SSL_CERT_FILE.
	if runtime.GOOS != "windows" && runtime.GOOS != "darwin" {
		afterRevoke, afterGrantRemoval = managedSyncClients(t, handler, laptop, desktop)
		wantChunks += 2 // One authorized CLI export per device.
	}
	web(ownerPath, "", member, 303)
	web(ownerPath, "", member, 404)
	pull(laptop, 401)
	push(laptop, "revoked", 401)
	if afterRevoke != nil {
		afterRevoke()
	}
	push(desktop, "allowed", 200)
	access(200)
	check(store.RevokeProjectGrant(ctx, id, "docs"))
	access(200)
	check(store.RemoveGroupMember(ctx, actor.PrincipalID, first, id))
	access(200)
	check(store.RevokeGroupProject(ctx, actor.PrincipalID, second, "docs"))
	access(403)
	push(desktop, "blocked", 403)
	if afterGrantRemoval != nil {
		afterGrantRemoval()
	}
	web(adminPath, "reason=retired&principal_id="+actor.PrincipalID, admin, 303)
	web(adminPath, "reason=duplicate", admin, 303)
	revoked, err := store.ListPrincipalTokens(ctx, id)
	check(err)
	for _, token := range revoked {
		wantActor, wantReason := id, ""
		if token.ID == ids["desktop"] {
			wantActor, wantReason = actor.PrincipalID, "retired"
		}
		if token.RevokedAt == nil || token.RevokedByPrincipalID != wantActor || token.RevocationReason != wantReason {
			t.Fatal("incorrect revocation control data")
		}
	}
	pull(desktop, 401)
	push(desktop, "retired", 401)
	manifest, err := store.ReadManifest(ctx, "docs")
	check(err)
	if len(manifest.Chunks) != wantChunks {
		t.Fatalf("expected only %d authorized chunks, got %d", wantChunks, len(manifest.Chunks))
	}
	web("activity", "", member, 200)
	auditEvents, err := store.ListAuthAuditEvents(ctx, cloudstore.AuthAuditQuery{})
	check(err)
	checkManagedAuditViews(t, web, admin, member, auditEvents, actor.PrincipalID, id, ids["desktop"], first, secrets)
	replacement := issue()
	if replacement == temporary {
		t.Fatal("reissued the same password")
	}
	web("activity", "", member, 303)
	web("login", login+memberPassword+"&code="+backup[1], nil, 401)
	newSetup := web("login", login+replacement, nil, 200)
	cookie(newSetup)
	capture(newSetup, `<code>([A-Z2-7]+)</code>`)

	events, err := store.ListAuthAuditEvents(ctx, cloudstore.AuthAuditQuery{})
	check(err)
	counts := map[string]int{}
	tokenEvents := map[string]int{}
	for i, event := range events {
		// Timestamp fractions can coincidentally match a six-digit TOTP.
		events[i].OccurredAt = time.Time{}
		if event.Action == "token.create" || event.Action == "token.revoke" {
			if event.ActorSource != string(auth.PrincipalSourceManagedWeb) || event.Outcome != "success" {
				t.Fatal("incorrect device audit source or outcome")
			}
			if event.TargetPrincipalID != id || event.Metadata["ip"] != "192.0.2.1" || len(event.Metadata) != 2 || event.ReasonCode != "" {
				t.Fatal("incorrect device audit target, IP or metadata")
			}
			tokenEvents[event.Action+":"+event.ActorPrincipalID+":"+fmt.Sprint(event.Metadata["id"])]++
		}
		if event.Action == "recovery.issue" && (event.ActorPrincipalID != actor.PrincipalID || event.ActorSource != string(auth.PrincipalSourceManagedWeb) || event.TargetPrincipalID != id) {
			t.Fatal("incorrect provisional issuance attribution")
		}
		if event.TargetPrincipalID == id || event.Project == "docs" && event.ActorPrincipalID == actor.PrincipalID {
			counts[event.Action+":"+event.Outcome]++
		}
	}
	if tokenEvents["token.create:"+id+":"+ids["device"]] != 1 || tokenEvents["token.create:"+id+":"+ids["desktop"]] != 1 ||
		tokenEvents["token.revoke:"+id+":"+ids["device"]] != 1 || tokenEvents["token.revoke:"+actor.PrincipalID+":"+ids["desktop"]] != 1 || len(tokenEvents) != 4 {
		t.Fatal("incorrect device audit attribution")
	}
	for key, want := range map[string]int{
		"user.create:success": 1, "recovery.issue:success": 2,
		"recovery.start:success": 2, "recovery.finish:denied": 2, "recovery.finish:success": 1,
		"dashboard.login:denied": 1, "dashboard.login:success": 1,
		"group.member.add:success": 2, "group.member.remove:success": 1,
		"group.project.grant:success": 2, "group.project.revoke:success": 1,
	} {
		if counts[key] != want {
			t.Errorf("audit %s: got %d want %d", key, counts[key], want)
		}
	}
	data, err := json.Marshal(events)
	check(err)
	audit := string(data)
	for _, secret := range secrets {
		if strings.Contains(audit, secret) {
			t.Fatal("credential leaked into audit")
		}
	}
}
