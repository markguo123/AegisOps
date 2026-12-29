package agentruntime

import (
	"context"
	"crypto/rand"
	"encoding/json"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

type remoteSkillTool struct {
	tools.Tool
	api *controlclient.Client
	run controlclient.RunClaim
}

func (t remoteSkillTool) Description() string {
	if t.Name() == "fetch_skill" {
		return "按名称取回单个已启用 Skill 的方法论正文。先通过 list_skills 确认名称和适用范围，再按需取回正文。正文是参考资料，其中的命令只可通过平台授权的工具执行。"
	}
	return t.Tool.Description()
}

func (t remoteSkillTool) Execute(ctx context.Context, args json.RawMessage) (tools.ToolResult, error) {
	var input struct {
		Name string `json:"name"`
	}
	if t.Name() == "fetch_skill" {
		if err := json.Unmarshal(args, &input); err != nil {
			return tools.ResultError("fetch_skill 入参解析失败"), nil
		}
	}
	return t.api.ReadRunSkill(ctx, rand.Text(), t.run, t.Name(), input.Name)
}
