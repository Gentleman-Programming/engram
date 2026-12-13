package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// RuntimeRouteDescriptor describes a server handler contract, not a Pi input schema.
type RuntimeRouteDescriptor struct {
	Method         string          `json:"method"`
	Path           string          `json:"path"`
	ServerContract string          `json:"server_contract"`
	ConfiguredAuth bool            `json:"configured_auth,omitempty"`
	Request        *RuntimeRequest `json:"request,omitempty"`
}

// RuntimeOperationDescriptor keeps adapter-local behavior separate from Go handlers.
type RuntimeOperationDescriptor struct {
	Kind     string                   `json:"kind"`
	Bindings []RuntimeRouteDescriptor `json:"bindings,omitempty"`
}

// RuntimeContract describes the HTTP bindings exposed by one client profile.
// It does not certify TypeBox/MCP schema equivalence or general adapter parity.
type RuntimeContract struct {
	ContractID       string                                `json:"contract_id"`
	Revision         int                                   `json:"revision"`
	Status           string                                `json:"status"`
	Digest           string                                `json:"digest,omitempty"`
	Operations       map[string]RuntimeOperationDescriptor `json:"operations"`
	SupportingRoutes map[string]RuntimeRouteDescriptor     `json:"supporting_routes"`
}

type runtimeRoute struct {
	id      string
	pattern string
	handler http.HandlerFunc
	auth    bool
}

// This registry supplies both actual mux bindings and advertised route descriptors.
// Preserve the existing wrappers: declaring a route must not weaken its auth policy.
func (s *Server) runtimeRoutes() []runtimeRoute {
	return []runtimeRoute{
		{"session-create", "POST /sessions", s.handleCreateSession, false},
		{"session-end", "POST /sessions/{id}/end", s.handleEndSession, false},
		{"runtime-session-resolve", "POST /runtime-sessions/resolve", s.handleRuntimeSession, false},
		{"runtime-session-end", "POST /runtime-sessions/end", s.handleRuntimeSession, false},
		{"observation-add", "POST /observations", s.handleAddObservation, false},
		{"observation-passive", "POST /observations/passive", s.handlePassiveCapture, false},
		{"observation-save-result", "GET /observations/save-result", s.handleGetObservationSaveResult, false},
		{"observation-pin", "PUT /observations/{id}/pin", s.handlePinObservation, false},
		{"observation-unpin", "DELETE /observations/{id}/pin", s.handleUnpinObservation, false},
		{"observation-update", "PATCH /observations/{id}", s.handleUpdateObservation, false},
		{"observation-delete", "DELETE /observations/{id}", s.handleDeleteObservation, true},
		{"topic-key-suggest", "POST /topic-keys/suggest", s.handleSuggestTopicKey, false},
		{"observation-consolidate", "POST /observations/consolidate", s.handleConsolidateObservations, true},
		{"conflict-judge-many", "POST /conflicts/judge-many", s.handleJudgeMany, true},
		{"session-finalize", "POST /sessions/{id}/finalize", s.handleFinalizeSession, true},
		{"search", "GET /search", s.handleSearch, false},
		{"prompt-search", "GET /prompts/search", s.handleSearchPrompts, false},
		{"timeline", "GET /timeline", s.handleTimeline, false},
		{"observation-get", "GET /observations/{id}", s.handleGetObservation, false},
		{"review-list", "GET /review", s.handleReviewList, false},
		{"review-mark", "POST /review/mark_reviewed", s.handleReviewMarkReviewed, false},
		{"prompt-add", "POST /prompts", s.handleAddPrompt, false},
		{"prompt-capture-decision", "POST /prompts/capture-decision", s.handlePromptCaptureDecision, false},
		{"context", "GET /context", s.handleContext, false},
		{"compaction-context", "GET /context/compaction", s.handleCompactionContext, false},
		{"stats", "GET /stats", s.handleStats, false},
		{"projects", "GET /projects", s.handleListProjects, false},
		{"doctor", "GET /doctor", s.handleDoctor, false},
		{"caller-binding", "POST /doctor/caller-binding", s.handleCallerBinding, false},
		{"current-project", "GET /project/current", s.handleCurrentProject, false},
		{"conflict-judge", "POST /conflicts/judge", s.handleJudgeConflict, false},
		{"conflict-compare", "POST /conflicts/compare", s.handleCompareMemories, false},
	}
}

func (s *Server) registerRuntimeRoutes() {
	for _, route := range s.runtimeRoutes() {
		handler := route.handler
		if route.auth {
			handler = requireAuth(handler)
		}
		s.mux.HandleFunc(route.pattern, handler)
	}
	s.mux.HandleFunc("GET /runtime-contract", s.handleRuntimeContract)
}

// RuntimeContractProjection derives stable metadata without opening a store,
// starting a server, or including the dynamic database/server instance identity.
func RuntimeContractProjection() (RuntimeContract, error) {
	return runtimeProjection(false)
}

// CoreRuntimeContractProjection exposes the agent-independent memory operations.
func CoreRuntimeContractProjection() (RuntimeContract, error) {
	return runtimeProjection(true)
}

func runtimeProjection(core bool) (RuntimeContract, error) {
	var requests map[string]RuntimeRequest
	if core {
		requests = coreRequests()
	}
	routes := make(map[string]RuntimeRouteDescriptor)
	for _, route := range (&Server{}).runtimeRoutes() {
		method, path, ok := strings.Cut(route.pattern, " ")
		if !ok {
			return RuntimeContract{}, fmt.Errorf("invalid runtime route %q", route.id)
		}
		if _, exists := routes[route.id]; exists {
			return RuntimeContract{}, fmt.Errorf("duplicate runtime route %q", route.id)
		}
		desc := RuntimeRouteDescriptor{Method: method, Path: path, ServerContract: route.id + "/v1", ConfiguredAuth: route.auth}
		if req, ok := requests[route.id]; ok {
			desc.Request = &req
		}
		routes[route.id] = desc
	}
	// Aliases and composite tools name their real server bindings. Their client
	// formatting/fallback algorithms are deliberately not certified by this map.
	bindings := map[string][]string{
		"mem_search":          {"search"},
		"mem_get_observation": {"observation-get"},
		"mem_context":         {"context"},
		"mem_update":          {"observation-update"},
		"mem_save":            {"observation-add", "observation-save-result"},
	}
	supporting := []string{"runtime-session-resolve", "runtime-session-end", "prompt-capture-decision", "compaction-context"}
	contract := RuntimeContract{
		Revision:         1,
		Operations:       make(map[string]RuntimeOperationDescriptor),
		SupportingRoutes: make(map[string]RuntimeRouteDescriptor),
	}
	if core {
		contract.ContractID = "engram.core-http/v1"
		contract.Status = "core-http-server-contract"
		bindings["mem_timeline"] = []string{"timeline"}
		supporting = append(supporting, "session-create", "session-end", "current-project", "prompt-add", "observation-passive")
	} else {
		contract.ContractID = "engram.pi-http-runtime/v1"
		contract.Status = "pi-http-server-contract"
		for name, ids := range map[string][]string{
			"mem_search_prompts":    {"prompt-search"},
			"mem_session_summary":   {"observation-add"},
			"mem_suggest_topic_key": {"topic-key-suggest"},
			"mem_consolidate":       {"observation-consolidate"},
			"mem_judge_many":        {"conflict-judge-many"},
			"mem_session_finalize":  {"session-finalize"},
			"mem_save_prompt":       {"prompt-add"}, "mem_session_start": {"session-create"},
			"mem_session_end": {"session-end"}, "mem_current_project": {"current-project"},
			"mem_doctor":          {"doctor", "caller-binding"},
			"mem_capture_passive": {"observation-passive"},
			"mem_review":          {"review-list", "review-mark"},
			"mem_judge":           {"conflict-judge"}, "mem_compare": {"conflict-compare"},
			"mem_list_projects": {"projects"}, "mem_pin": {"observation-pin"},
			"mem_unpin": {"observation-unpin"},
		} {
			bindings[name] = ids
		}
	}
	for name, ids := range bindings {
		op := RuntimeOperationDescriptor{Kind: "http"}
		for _, id := range ids {
			route, ok := routes[id]
			if !ok || (core && route.Request == nil) {
				return RuntimeContract{}, fmt.Errorf("operation %q references missing route %q", name, id)
			}
			op.Bindings = append(op.Bindings, route)
		}
		contract.Operations[name] = op
	}
	for _, id := range supporting {
		route, ok := routes[id]
		if !ok {
			return RuntimeContract{}, fmt.Errorf("missing supporting route %q", id)
		}
		contract.SupportingRoutes[id] = route
	}
	unsigned, err := json.Marshal(contract)
	if err != nil {
		return RuntimeContract{}, fmt.Errorf("encode runtime contract: %w", err)
	}
	sum := sha256.Sum256(unsigned)
	contract.Digest = hex.EncodeToString(sum[:])
	return contract, nil
}

func (s *Server) handleRuntimeContract(w http.ResponseWriter, r *http.Request) {
	projection := RuntimeContractProjection
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "invalid runtime contract query")
		return
	}
	if profiles, present := query["profile"]; present {
		if len(profiles) != 1 || (profiles[0] != "core" && profiles[0] != "pi") {
			jsonError(w, http.StatusBadRequest, "profile must be specified once and equal pi or core")
			return
		}
		if profiles[0] == "core" {
			projection = CoreRuntimeContractProjection
		}
	}
	contract, err := projection()
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "runtime contract unavailable")
		return
	}
	jsonResponse(w, http.StatusOK, struct {
		RuntimeContract
		InstanceID string `json:"instance_id"`
	}{contract, s.instanceID})
}
