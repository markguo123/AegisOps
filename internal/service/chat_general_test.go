package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/llm"
	"github.com/k8s-ai/k8s-ai/internal/scanner"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

func TestGeneralChatNeverConstructsClusterDependencies(t *testing.T) {
	fl := &scriptedLLM{responses: []*llm.ChatResponse{{ToolCalls: []llm.ToolCall{{ID: "forged", Name: "kubectl", Arguments: json.RawMessage(`{"command":"get pods"}`)}}}, {Content: "这是尚未部署的配置草稿"}}}
	api, _, _ := testChatService(t, fl)
	s := api.(*chatService)
	s.newReader = func() (scanner.Reader, error) { t.Error("general constructed cluster reader"); return nil, nil }
	s.newWriteRunner = func() (tools.WriteRunner, error) { t.Error("general constructed executor"); return nil, nil }
	s.scanFactory = func() tools.ScanRunner { t.Error("general constructed scanner"); return nil }
	sess, err := s.NewGeneralSession("general", "u", "")
	if err != nil {
		t.Fatal(err)
	}
	sess.Mode = session.ModeGeneral
	if err := s.sessions.Update(sess); err != nil {
		t.Fatal(err)
	}
	events, err := s.Chat(context.Background(), ChatRequest{SessionID: sess.ID, UserID: "u", Query: "编写配置"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for range events {
	}
	if fl.idx == 0 {
		t.Fatal("general did not call model")
	}
}
