package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func TestPrepareV5ReusesCAAndTokensWithoutPrintingSecrets(t *testing.T) {
	t.Setenv("AEGISOPS_ENC_KEY", strings.Repeat("a", 64))
	cfg := defaultCfg(t)
	cfg.Platform.Store.Driver = "sqlite"
	cfg.Platform.Store.SQLitePath = filepath.Join(t.TempDir(), "platform.db")
	cfg.LLM.Stream = false
	cfg.LLM.Thinking = map[string]string{"type": "enabled"}
	cfg.LLM.ReasoningFields = []string{"reasoning_content"}
	cfg.Agent.MaxIterations = 7
	cfg.Agent.Secret.Access = "read_on_demand"
	dir := filepath.Join(t.TempDir(), "private")
	run := func(args ...string) (string, error) {
		root := NewRootCmd(testDeps(cfg, &fakeScan{}))
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs(args)
		err := root.Execute()
		return out.String(), err
	}
	if out, err := run("db", "prepare-v5", "--output-dir", dir); err == nil || !strings.Contains(err.Error(), "migrate") {
		t.Fatalf("unmigrated database accepted: %v %s", err, out)
	}
	if _, err := run("db", "migrate"); err != nil {
		t.Fatal(err)
	}
	out, err := run("db", "prepare-v5", "--output-dir", dir)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	token, err := os.ReadFile(filepath.Join(dir, "runtime-token"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, string(token)) || strings.Contains(out, "PRIVATE KEY") {
		t.Fatal("private deployment data printed")
	}
	var model map[string]any
	raw, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(raw, &model) != nil || model["llm"] == nil {
		t.Fatal("missing Runtime configuration")
	}
	exported, err := config.Load(config.LoadOptions{ConfigFile: filepath.Join(dir, "config.yaml"), NoEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	if exported.LLM.Stream || exported.LLM.Thinking["type"] != "enabled" || len(exported.LLM.ReasoningFields) != 1 || exported.Agent.MaxIterations != 7 || exported.Agent.Secret.Access != "read_on_demand" {
		t.Fatal("effective Runtime transport or policy configuration lost")
	}
	if _, err := run("db", "prepare-v5", "--output-dir", dir); err != nil {
		t.Fatal(err)
	}
	again, _ := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if !bytes.Equal(ca, again) {
		t.Fatal("retry replaced CA")
	}
	st, err := store.OpenSQLite(cfg.Platform.Store.SQLitePath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	registry := st.(store.WorkloadIdentityStore)
	e, err := registry.GetWorkloadEnrollment(t.Context(), "runtime-api")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(token)
	if e.BootstrapHash != hex.EncodeToString(digest[:]) || e.Principal != "spiffe://aegisops.internal/api/runtime/runtime1" {
		t.Fatal("wrong registered identity")
	}
	if err := registry.RevokeWorkloadEnrollment(t.Context(), "runtime-api"); err != nil {
		t.Fatal(err)
	}
	if _, err := run("db", "prepare-v5", "--output-dir", dir); err == nil {
		t.Fatal("retry revived a revoked identity")
	}
}
