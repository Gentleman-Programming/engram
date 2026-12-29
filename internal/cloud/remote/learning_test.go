package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLearningClientRequiresAConsistentReceipt(t *testing.T) {
	tests := []struct {
		name, body, state string
		httpStatus        int
	}{
		{"approved policy", `{"id":7,"status":"pending_approval"}`, LearningPendingApproval, http.StatusAccepted},
		{"direct policy", `{"id":8,"status":"published"}`, LearningPublished, http.StatusCreated},
		{"contradictory receipt", `{"id":7,"status":"published"}`, "", http.StatusAccepted},
		{"invalid id", `{"id":0,"status":"published"}`, "", http.StatusCreated},
		{"access denied", `{"error":"project_learning_forbidden"}`, "", http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload map[string]string
				err := json.NewDecoder(r.Body).Decode(&payload)
				if r.Method != http.MethodPost || r.URL.Path != "/api/projects/piloto-producto/learning" ||
					r.Header.Get("Authorization") != "Bearer pilot-test-token" ||
					err != nil || payload["title"] != "Título" || payload["body"] != "Aprendizaje" {
					t.Errorf("invalid learning request: %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tt.httpStatus)
				fmt.Fprint(w, tt.body)
			}))
			defer cloud.Close()
			client, err := NewLearningClient(cloud.URL, "pilot-test-token")
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := client.ShareLearning(context.Background(), " Piloto-Producto ", "Título", "Aprendizaje")
			if tt.state == "" {
				if err == nil || receipt.ID != 0 {
					t.Fatalf("expected no confirmed receipt, got %+v %v", receipt, err)
				}
			} else if err != nil || receipt.ID <= 0 || receipt.Status != tt.state {
				t.Fatalf("unexpected receipt: %+v %v", receipt, err)
			}
		})
	}
}

func TestLearningClientRefusesRedirectsAndExternalPlainHTTP(t *testing.T) {
	if _, err := NewLearningClient("http://engram.example", "pilot-test-token"); err == nil {
		t.Fatal("external HTTP must not accept a bearer token")
	}
	requests := make(chan string, 2)
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Path
		http.Redirect(w, r, "/another-target", http.StatusTemporaryRedirect)
	}))
	defer cloud.Close()
	client, err := NewLearningClient(cloud.URL, "pilot-test-token")
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ShareLearning(context.Background(), "piloto-producto", "Title", "Learning")
	if err == nil || !strings.Contains(err.Error(), "307") || len(requests) != 1 {
		t.Fatalf("redirect unexpectedly followed: requests=%d err=%v", len(requests), err)
	}
	_, err = client.ShareLearning(context.Background(), "../another-target", "Title", "Learning")
	if err == nil || len(requests) != 1 {
		t.Fatalf("invalid project reached the server: requests=%d err=%v", len(requests), err)
	}
}
