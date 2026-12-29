package controlclient

import (
	"context"
	"errors"
	"net/http"

	"github.com/k8s-ai/k8s-ai/internal/tools"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
)

func (c *Client) ReadRunSkill(ctx context.Context, key string, run RunClaim, tool, name string) (tools.ToolResult, error) {
	var result tools.ToolResult
	if !workloadidentity.Identifier(run.RunID) || run.ClaimGeneration <= 0 {
		return result, errors.New("invalid runtime Skill binding")
	}
	status, err := c.post(ctx, runPath(run.RunID, "skills"), key, struct {
		Generation int64  `json:"claimGeneration"`
		Tool       string `json:"tool"`
		Name       string `json:"name,omitempty"`
	}{run.ClaimGeneration, tool, name}, &result)
	if err != nil {
		return tools.ToolResult{}, err
	}
	if status != http.StatusOK {
		return tools.ToolResult{}, errors.New("invalid runtime Skill response")
	}
	return result, nil
}
