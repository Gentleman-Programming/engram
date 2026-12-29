package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func TestCoreRuntimeContract(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	defer func() {
		if err := srv.Close(); err != nil {
			t.Errorf("close server: %v", err)
		}
	}()
	writes := 0
	srv.SetOnWrite(func() { writes++ })
	send := func(method, path, body string, status int) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	const path = "/runtime-contract?profile=core"
	var c struct {
		RuntimeContract
		InstanceID string `json:"instance_id"`
	}
	if err := json.Unmarshal(send("GET", path, "", 200), &c); err != nil {
		t.Fatal(err)
	}
	if c.ContractID != "engram.core-http/v1" || c.InstanceID != st.InstanceID() || len(c.Operations) != 6 {
		t.Fatalf("unexpected contract %s, %d operations", c.ContractID, len(c.Operations))
	}
	digest := c.Digest
	c.Digest = ""
	data, err := json.Marshal(c.RuntimeContract)
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != digest {
		t.Fatalf("invalid digest: %v", err)
	}
	if !bytes.Equal(send("GET", "/runtime-contract", "", 200), send("GET", "/runtime-contract?profile=pi", "", 200)) {
		t.Fatal("explicit Pi profile differs from default")
	}
	for _, suffix := range []string{"", "unknown", "%zz", "core&profile=core", "core&profile=pi"} {
		send("GET", "/runtime-contract?profile="+suffix, "", 400)
	}
	send("POST", path, "", 405)
	if writes != 0 {
		t.Fatal("metadata changed store")
	}
	// Use the published methods and paths to perform the full workflow.
	call := func(route RuntimeRouteDescriptor, id any, query, body string, status int) map[string]any {
		t.Helper()
		url := strings.ReplaceAll(route.Path, "{id}", fmt.Sprint(id)) + query
		var result map[string]any
		if err := json.Unmarshal(send(route.Method, url, body, status), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	route := func(name string) RuntimeRouteDescriptor {
		t.Helper()
		op := c.Operations[name]
		if op.Kind != "http" || len(op.Bindings) == 0 {
			t.Fatalf("missing %s", name)
		}
		return op.Bindings[0]
	}
	call(c.SupportingRoutes["session-create"], 0, "", `{"id":"session","project":"alpha"}`, 201)
	const payload = `{"session_id":"session","project":"alpha","title":"Aurora","content":"initial","operation_id":"core-test"}`
	save := route("mem_save")
	result := call(save, 0, "", payload, 201)
	id := int64(result["id"].(float64))
	if id <= 0 || result["status"] != "saved" {
		t.Fatal(result)
	}
	if len(c.Operations["mem_save"].Bindings) != 2 {
		t.Fatal("missing receipt binding")
	}
	receipt := call(c.Operations["mem_save"].Bindings[1], 0, "?operation_id=core-test", "", 200)
	if receipt["id"] != result["id"] || receipt["status"] != "committed" {
		t.Fatal(receipt)
	}
	hits := call(route("mem_search"), 0, "?q=aurora&project=alpha&response_format=compact", "", 200)
	if len(hits["results"].([]any)) != 1 {
		t.Fatal(hits)
	}
	update := route("mem_update")
	call(update, id, "", `{"content":"invalid"}`, 400)
	call(update, id, "?expected_project=alpha", `{"content":"changed"}`, 200)
	record := call(route("mem_get_observation"), id, "?include_history=true", "", 200)
	if record["content"] != "changed" || record["version_count"] != float64(1) {
		t.Fatal(record)
	}
	timeline := call(route("mem_timeline"), 0, fmt.Sprintf("?observation_id=%d&project=alpha", id), "", 200)
	if timeline["focus"].(map[string]any)["id"] != result["id"] {
		t.Fatal(timeline)
	}
	context := call(route("mem_context"), 0, "?project=alpha", "", 200)
	if !strings.Contains(context["context"].(string), "changed") {
		t.Fatal(context)
	}
	call(c.SupportingRoutes["session-end"], "session", "", "{}", 200)
	session, err := st.GetSession("session")
	if err != nil || session == nil || session.EndedAt == nil {
		t.Fatalf("session was not closed: %+v, %v", session, err)
	}
	srv.SetSessionOwnedToken("test-core-token")
	send("GET", path, "", 401)
}

// Check declared body keys against the actual JSON decoder types, including
// fields promoted from the embedded observation parameters.
func TestCoreContractFields(t *testing.T) {
	c, err := CoreRuntimeContractProjection()
	if err != nil {
		t.Fatal(err)
	}
	for name, op := range c.Operations {
		for _, route := range op.Bindings {
			req := route.Request
			if req == nil {
				t.Fatalf("missing request for %s", name)
			}
			for _, key := range req.Required {
				if !slices.Contains(req.Query, key) && !slices.Contains(req.Body, key) {
					t.Fatalf("unbound %s field %s", name, key)
				}
			}
		}
	}
	for name, body := range map[string]any{"mem_save": addObservationRequest{}, "mem_update": store.UpdateObservationParams{}} {
		var want []string
		for _, field := range reflect.VisibleFields(reflect.TypeOf(body)) {
			key, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if field.IsExported() && key != "" && key != "-" {
				want = append(want, key)
			}
		}
		got := slices.Clone(c.Operations[name].Bindings[0].Request.Body)
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s fields: got %v want %v", name, got, want)
		}
	}
}
