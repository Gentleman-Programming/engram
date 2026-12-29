package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

type PendingProposal struct {
	ID         int64  `json:"id"`
	Author     string `json:"author"`
	Title      string `json:"title"`
	Content    string `json:"content"`
	CanApprove bool   `json:"can_approve"`
}

func (c *LearningClient) ListPendingProposals(ctx context.Context, project string) ([]PendingProposal, error) {
	var data struct {
		Proposals []PendingProposal `json:"proposals"`
	}
	err := c.reviewProposalRequest(ctx, http.MethodGet, project, []string{"proposals"}, 3<<20, &data)
	if err != nil {
		return nil, err
	}
	if data.Proposals == nil {
		return nil, errors.New("Engram Cloud devolvió una lista de propuestas inválida")
	}
	return data.Proposals, nil
}

func (c *LearningClient) ApproveProposal(ctx context.Context, project string, id int64) (LearningReceipt, error) {
	if id <= 0 {
		return LearningReceipt{}, errors.New("indicá un ID de propuesta válido")
	}
	var receipt LearningReceipt
	path := []string{"proposals", strconv.FormatInt(id, 10), "approve"}
	if err := c.reviewProposalRequest(ctx, http.MethodPost, project, path, 4096, &receipt); err != nil {
		return LearningReceipt{}, err
	}
	if receipt.ID != id || receipt.Status != LearningPublished {
		return LearningReceipt{}, errors.New("Engram Cloud devolvió una confirmación de aprobación inválida")
	}
	return receipt, nil
}

func (c *LearningClient) reviewProposalRequest(ctx context.Context, method, project string, path []string, maxBytes int64, dest any) error {
	endpoint, err := c.projectEndpoint(project, path...)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return errors.New("no se pudo preparar la solicitud de revisión")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.client.Do(req)
	if err != nil {
		return errors.New("Engram Cloud no confirmó la solicitud de revisión")
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		if err != nil || int64(len(raw)) > maxBytes || json.Unmarshal(raw, dest) != nil {
			return errors.New("Engram Cloud devolvió una respuesta de revisión inválida")
		}
		return nil
	case http.StatusUnauthorized:
		return errors.New("el token de Engram Cloud fue rechazado")
	case http.StatusForbidden:
		return errors.New("tu cuenta no tiene permiso para esta revisión")
	case http.StatusNotFound:
		return errors.New("no se encontró la propuesta o el proyecto no tiene habilitada la revisión")
	case http.StatusConflict:
		return errors.New("la sincronización del proyecto está pausada")
	default:
		return fmt.Errorf("Engram Cloud no confirmó la revisión (HTTP %d)", resp.StatusCode)
	}
}
