package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/server"
	sdk "github.com/mark3labs/mcp-go/mcp"
)

func TestContextCancellation(t *testing.T) {
	s := newMCPTestStore(t)
	if err := s.CreateSession("alpha", "alpha", ""); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := handleContext(s, MCPConfig{}, NewSessionActivity(time.Hour))(ctx, sdk.CallToolRequest{Params: sdk.CallToolParams{Arguments: map[string]any{"project": "alpha"}}})
	if err != nil || !result.IsError || !strings.Contains(callResultText(t, result), "context canceled") {
		t.Fatalf("expected cancellation, got %v %v", result, err)
	}
}

func TestWriteTransportParity(t *testing.T) {
	s := newMCPTestStore(t)
	for _, project := range []string{"alpha", "beta"} {
		if err := s.CreateSession(project, project, ""); err != nil {
			t.Fatal(err)
		}
	}
	srv := server.New(s, 0)
	defer func() {
		if err := srv.Close(); err != nil {
			t.Errorf("close server: %v", err)
		}
	}()
	request := func(t *testing.T, method, path string, args map[string]any, status int) map[string]any {
		t.Helper()
		body, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(body)))
		var result map[string]any
		if rec.Code != status || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		return result
	}
	activity := NewSessionActivity(time.Hour)
	for _, channel := range []string{"mcp", "http"} {
		t.Run(channel, func(t *testing.T) {
			args := map[string]any{
				"project": "alpha", "session_id": "alpha", "title": channel,
				"content": "durable " + channel + " <private>secret</private>", "type": "decision",
			}
			var saved map[string]any
			if channel == "http" {
				args["operation_id"] = "parity-http"
				saved = request(t, "POST", "/observations", args, 201)
			} else {
				res, err := handleSave(s, MCPConfig{}, activity)(t.Context(), sdk.CallToolRequest{Params: sdk.CallToolParams{Arguments: args}})
				if err != nil || res.IsError || json.Unmarshal([]byte(callResultText(t, res)), &saved) != nil {
					t.Fatalf("save: %v %v", res, err)
				}
			}
			id := int64(saved["id"].(float64))
			path := fmt.Sprintf("/observations/%d", id)
			if got := request(t, "GET", path, nil, 200)["content"].(string); got != "durable "+channel+" [REDACTED]" {
				t.Fatalf("unexpected stored content %q", got)
			}
			update := func(project, content string, fail bool) {
				t.Helper()
				patch := map[string]any{"content": content}
				if channel == "http" {
					status := 200
					if fail {
						status = 409
					}
					request(t, "PATCH", path+"?expected_project="+project, patch, status)
					return
				}
				patch["id"] = float64(id)
				patch["expected_project"] = project
				res, err := handleUpdate(s, MCPConfig{})(t.Context(), sdk.CallToolRequest{Params: sdk.CallToolParams{Arguments: patch}})
				if err != nil || res.IsError != fail {
					t.Fatalf("update: %v %v", res, err)
				}
			}
			update("alpha", "revised "+channel, false)
			update("beta", "wrong project", true)
			if got := request(t, "GET", path, nil, 200)["content"]; got != "revised "+channel {
				t.Fatalf("unexpected update: %v", got)
			}
			contextBody := request(t, "GET", "/context?project=alpha", nil, 200)["context"].(string)
			contextReq := sdk.CallToolRequest{Params: sdk.CallToolParams{Arguments: map[string]any{"project": "alpha"}}}
			res, err := handleContext(s, MCPConfig{}, activity)(t.Context(), contextReq)
			if err != nil || res.IsError || !strings.Contains(contextBody, "revised "+channel) || !strings.Contains(callResultText(t, res), "revised "+channel) {
				t.Fatalf("context: %s %v %v", contextBody, res, err)
			}
		})
	}
}
