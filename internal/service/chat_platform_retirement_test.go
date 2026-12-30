package service

import (
	"context"
	"testing"
)

func TestPlatformChatCannotConstructLocalExecutor(t *testing.T) {
	chat := NewChatWithStoreAndConfig(loadChatTestConfig(t), persistTestStore(t)).(*chatService)
	if chat.newReader != nil || chat.newWriteRunner != nil || chat.scanFactory != nil {
		t.Fatal("platform service retained local tool factories")
	}
	// Even an invalid session must fail at the platform execution boundary.
	if events, err := chat.Chat(context.Background(), ChatRequest{SessionID: "missing"}, nil); err == nil || events != nil {
		t.Fatal("platform application service accepted inline execution")
	}
}
