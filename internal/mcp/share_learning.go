package mcp

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud/remote"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

type ShareLearningFunc func(ctx context.Context, project, title, content string) (remote.LearningReceipt, error)

func registerShareLearning(srv *server.MCPServer, share ShareLearningFunc, allowlist map[string]bool) {
	if share == nil || !shouldRegister("mem_share_learning", allowlist) {
		return
	}
	srv.AddTool(mcp.NewTool("mem_share_learning",
		mcp.WithDescription("Explicitly share a reusable learning with a Cloud project when the user wants to share it. Engram Cloud applies project permissions and publication policy. Report the returned status: published or pending_approval. This action is separate from local mem_save."),
		mcp.WithTitleAnnotation("Share Learning With Project"),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithString("project", mcp.Required(), mcp.Description("Explicit destination project name")),
		mcp.WithString("title", mcp.Required(), mcp.Description("Title of the learning, up to 160 characters")),
		mcp.WithString("content", mcp.Required(), mcp.Description("Learning to share with the project, up to 4000 characters")),
	), func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		project := strings.TrimSpace(request.GetString("project", ""))
		title := strings.TrimSpace(request.GetString("title", ""))
		content := strings.TrimSpace(request.GetString("content", ""))
		if project == "" || !validLearningText(title, 160) || !validLearningText(content, 4000) {
			return mcp.NewToolResultError("Indicá un proyecto, un título de hasta 160 caracteres y un aprendizaje de hasta 4000."), nil
		}
		receipt, err := share(ctx, project, title, content)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		var message string
		switch {
		case receipt.ID > 0 && receipt.Status == remote.LearningPublished:
			message = "Publicado en el proyecto."
		case receipt.ID > 0 && receipt.Status == remote.LearningPendingApproval:
			message = "Enviado a revisión. Queda pendiente de aprobación."
		default:
			return mcp.NewToolResultError("Engram Cloud devolvió una confirmación inválida."), nil
		}
		return mcp.NewToolResultStructured(receipt, message), nil
	})
}

func validLearningText(value string, limit int) bool {
	return value != "" && utf8.ValidString(value) && utf8.RuneCountInString(value) <= limit && !strings.ContainsRune(value, 0)
}
