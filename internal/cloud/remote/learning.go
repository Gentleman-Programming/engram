package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/Gentleman-Programming/engram/v3/internal/project"
)

const (
	LearningPublished       = "published"
	LearningPendingApproval = "pending_approval"
)

type LearningReceipt struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
}

type LearningClient struct {
	baseURL string
	token   string
	client  *http.Client
}

// NewLearningClient requires HTTPS outside the numeric loopback interface used
// by the local lab. Redirects cannot move the write or its bearer credential.
func NewLearningClient(baseURL, token string) (*LearningClient, error) {
	normalized, err := validateBaseURL(baseURL)
	if err != nil {
		return nil, errors.New("configurá una URL de Engram Cloud válida")
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("configurá el token individual de Engram Cloud")
	}
	parsed, err := url.Parse(normalized)
	if err != nil || parsed.User != nil {
		return nil, errors.New("configurá una URL de Engram Cloud sin credenciales")
	}
	if parsed.Scheme != "https" && !net.ParseIP(parsed.Hostname()).IsLoopback() {
		return nil, errors.New("Engram Cloud requiere HTTPS para compartir fuera del equipo local")
	}
	client := newRemoteHTTPClient(ordinaryOperationTimeout, token)
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &LearningClient{baseURL: normalized, token: token, client: client}, nil
}

func (c *LearningClient) ShareLearning(ctx context.Context, projectName, title, body string) (LearningReceipt, error) {
	endpoint, err := c.projectEndpoint(projectName, "learning")
	if err != nil {
		return LearningReceipt{}, err
	}
	payload, err := json.Marshal(map[string]string{"title": title, "body": body})
	if err != nil {
		return LearningReceipt{}, errors.New("no se pudo preparar el aprendizaje")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return LearningReceipt{}, errors.New("no se pudo preparar el envío a Engram Cloud")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return LearningReceipt{}, errors.New("Engram Cloud no confirmó el envío")
	}
	defer resp.Body.Close()

	var expected string
	switch resp.StatusCode {
	case http.StatusCreated:
		expected = LearningPublished
	case http.StatusAccepted:
		expected = LearningPendingApproval
	case http.StatusForbidden:
		return LearningReceipt{}, errors.New("tu cuenta no tiene permiso para compartir en este proyecto")
	case http.StatusUnauthorized:
		return LearningReceipt{}, errors.New("el token de Engram Cloud fue rechazado")
	case http.StatusNotFound:
		return LearningReceipt{}, errors.New("el proyecto no tiene habilitado el envío de aprendizajes")
	case http.StatusConflict:
		return LearningReceipt{}, errors.New("la sincronización del proyecto está pausada")
	default:
		return LearningReceipt{}, fmt.Errorf("Engram Cloud no confirmó el envío (HTTP %d)", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	var receipt LearningReceipt
	if err != nil || len(raw) > 4096 || json.Unmarshal(raw, &receipt) != nil ||
		receipt.ID <= 0 || receipt.Status != expected {
		return LearningReceipt{}, errors.New("Engram Cloud devolvió una confirmación inválida")
	}
	return receipt, nil
}

func (c *LearningClient) projectEndpoint(projectName string, suffix ...string) (string, error) {
	result, err := project.Resolve(project.ResolutionOptions{Mode: project.ResolutionExplicit, Explicit: projectName})
	if err != nil || result.Project == "." || result.Project == ".." {
		return "", errors.New("indicá un proyecto válido")
	}
	path := append([]string{"api/projects", url.PathEscape(result.Project)}, suffix...)
	endpoint, err := url.JoinPath(c.baseURL, path...)
	if err != nil {
		return "", errors.New("no se pudo construir la ruta de Engram Cloud")
	}
	return endpoint, nil
}
