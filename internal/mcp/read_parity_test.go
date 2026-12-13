package mcp

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/server"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
	sdk "github.com/mark3labs/mcp-go/mcp"
)

func TestReadTransportParity(t *testing.T) {
	s := newMCPTestStore(t)
	var id int64
	for _, project := range []string{"alpha", "beta"} {
		if err := s.CreateSession(project, project, ""); err != nil {
			t.Fatal(err)
		}
		n, err := s.AddObservation(store.AddObservationParams{
			SessionID: project, Project: project, Type: "decision",
			Title: "aurora " + project, Content: "original " + project,
		})
		if err != nil {
			t.Fatal(err)
		}
		if project == "alpha" {
			id = n
		}
	}
	content := "revised alpha"
	if _, err := s.UpdateObservation(id, store.UpdateObservationParams{Content: &content}); err != nil {
		t.Fatal(err)
	}
	srv := server.New(s, 0)
	defer func() {
		if err := srv.Close(); err != nil {
			t.Errorf("close server: %v", err)
		}
	}()
	get := func(path string, status int) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		var body map[string]any
		if rec.Code != status || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		return body
	}
	request := func(args map[string]any) sdk.CallToolRequest {
		return sdk.CallToolRequest{Params: sdk.CallToolParams{Arguments: args}}
	}
	decode := func(res *sdk.CallToolResult, err error) map[string]any {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		text := callResultText(t, res)
		if res.IsError || json.Unmarshal([]byte(text), &body) != nil {
			t.Fatal(text)
		}
		return body
	}

	searchHandler := handleSearch(s, MCPConfig{}, NewSessionActivity(time.Hour))
	search := decode(searchHandler(t.Context(), request(map[string]any{
		"query": "aurora", "project": "alpha", "response_format": "compact",
	})))
	hits := get("/search?q=aurora&project=alpha&response_format=compact", 200)["results"].([]any)
	if len(hits) != 1 || hits[0].(map[string]any)["id"] != float64(id) || !reflect.DeepEqual(hits, search["results"]) {
		t.Fatalf("search mismatch: %v vs %v", hits, search)
	}

	// An ID anchors the record even when the caller's project differs.
	byID := handleGetObservation(s, MCPConfig{})
	obs := decode(byID(t.Context(), request(map[string]any{
		"id": float64(id), "include_history": true, "project": "beta",
	})))
	record := get(fmt.Sprintf("/observations/%d?include_history=true", id), 200)
	if record["version_count"] != float64(1) || obs["version_count"] != record["version_count"] || !reflect.DeepEqual(obs["history"], record["history"]) {
		t.Fatalf("history mismatch: %v vs %v", record, obs)
	}

	// Timeline, unlike the ID lookup, requires the focus to match the project.
	timeline := handleTimeline(s, MCPConfig{})
	path := fmt.Sprintf("/timeline?observation_id=%d", id)
	args := map[string]any{"observation_id": float64(id), "project": "alpha"}
	result := decode(timeline(t.Context(), request(args)))
	if !strings.Contains(result["result"].(string), content) || get(path+"&project=alpha", 200)["focus"].(map[string]any)["content"] != content {
		t.Fatal("missing focus")
	}
	args["project"] = "beta"
	rejected, err := timeline(t.Context(), request(args))
	if err != nil || !rejected.IsError || !strings.Contains(callResultText(t, rejected), "not found in resolved project") {
		t.Fatalf("wrong project: %v %v", rejected, err)
	}
	get(path+"&project=beta", 404)
	get(path+"&all_projects=true", 200)
	args["observation_id"] = float64(99999)
	missing, err := timeline(t.Context(), request(args))
	if err != nil || !missing.IsError || callResultText(t, missing) != "Timeline error: observation not found" {
		t.Fatalf("missing observation: %v %v", missing, err)
	}
	get("/timeline?observation_id=99999&project=alpha", 404)
}
