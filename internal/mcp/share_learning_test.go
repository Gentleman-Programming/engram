package mcp

import (
	"context"
	"errors"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud/remote"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func TestShareLearningCollectionAndFeedback(t *testing.T) {
	for _, test := range []struct {
		name, status, message string
		err                   error
	}{
		{"direct", remote.LearningPublished, "Publicado en el proyecto.", nil},
		{"review", remote.LearningPendingApproval, "Enviado a revisión. Queda pendiente de aprobación.", nil},
		{"no confirmation", "", "error en la conexión", errors.New("error en la conexión")},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv := server.NewMCPServer("test", "1")
			share := func(_ context.Context, project, title, content string) (remote.LearningReceipt, error) {
				if project != "piloto-producto" || title != "Título" || content != "Aprendizaje" {
					t.Fatal("incorrect sharing destination or content")
				}
				return remote.LearningReceipt{ID: 1, Status: test.status}, test.err
			}
			registerShareLearning(srv, share, ResolveTools("agent"))
			if srv.GetTool("mem_share_learning") != nil {
				t.Fatal("pilot sharing should be explicitly selected in a filtered profile")
			}
			registerShareLearning(srv, share, ResolveTools("mem_share_learning"))
			tool := srv.GetTool("mem_share_learning")
			if tool == nil {
				t.Fatal("explicitly selected tool was not registered")
			}
			result, err := tool.Handler(context.Background(), mcp.CallToolRequest{Params: mcp.CallToolParams{
				Name: "mem_share_learning", Arguments: map[string]any{
					"project": "piloto-producto", "title": "Título", "content": "Aprendizaje",
				},
			}})
			if err != nil || result == nil || result.IsError != (test.err != nil) || len(result.Content) != 1 {
				t.Fatalf("unexpected tool result %+v, err=%v", result, err)
			}
			if content, ok := result.Content[0].(mcp.TextContent); !ok || content.Text != test.message {
				t.Fatalf("incorrect user feedback: %+v", result.Content[0])
			}
		})
	}
}
