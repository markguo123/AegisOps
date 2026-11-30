package service

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/config"
)

func loadChatTestConfig(t *testing.T) *config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.LoadOptions{ConfigFile: path, NoEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	setChatTestModel(cfg)
	return cfg
}

func setChatTestModel(cfg *config.Config) {
	cfg.LLM.ModelProfiles = []config.ModelProfile{{
		ID: cfg.LLM.Model, Name: cfg.LLM.Model, Model: cfg.LLM.Model,
		Endpoint: cfg.LLM.Endpoint, APIFormat: cfg.LLM.APIFormat,
		ContextWindow: cfg.Agent.ContextWindow, MaxTokens: cfg.LLM.MaxTokens,
	}}
	cfg.LLM.DefaultChatModel = cfg.LLM.Model
}
