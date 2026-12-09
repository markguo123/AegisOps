package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/session"
)

// 真实平台载荷量级：chatConfigSnapshot 约 350 字符，failure_counts 随稳定错误码增长。
// colText 在 MySQL 上只有 VARCHAR(191)，超限会 Error 1406；终态与模型历史同事务提交，
// 写失败会让整轮回滚并被记为 PROCESS_INTERRUPTED，历史一并丢失。
func TestTurnsJSONColumnsFitMySQLCapacity(t *testing.T) {
	samples := map[string]string{
		"config_snapshot": `{"approval_mode":"","context_window":128000,"disabled_tools":[],"exec_auto_approve_disabled":[],"exec_shell_enabled":false,"max_iterations":30,"max_tool_calls":40,"model":"deepseek-chat","output_tokens":64000,"require_approval":true,"result_max_bytes":32768,"secret_access":"always","timeout_seconds":600,"tool_calling":"auto","turn_max_bytes":262144}`,
		"failure_counts":  `{"APPROVAL_TIMEOUT":2,"CONTEXT_BUDGET":1,"INVALID_ARGUMENT":3,"MODEL_REQUEST_FAILED":1,"RBAC_DENIED":4,"SCOPE_DENIED":2,"TOOL_TIMEOUT":5,"UNKNOWN_TOOL":1}`,
	}
	final := map[string]column{}
	for _, c := range append(append([]column{}, turnColumnsV17...), turnColumnsV18...) {
		final[c.name] = c
	}
	for _, c := range turnWidenedColumnsV19 {
		final[c.name] = c
	}
	for name, payload := range samples {
		c, ok := final[name]
		if !ok {
			t.Fatalf("turns.%s 未在迁移中定义", name)
		}
		capacity, err := mysqlTextCapacity(mysqlDialect{}.modifyColumn("turns", c))
		if err != nil {
			t.Fatalf("turns.%s: %v", name, err)
		}
		if len(payload) > capacity {
			t.Fatalf("turns.%s 在 MySQL 上容量 %d 字符 < 真实载荷 %d 字符：Error 1406 会让整轮终态提交回滚",
				name, capacity, len(payload))
		}
	}
}

// 无库门禁：MySQL 严格模式下，NOT NULL 且没有 DEFAULT 的列只要不出现在 INSERT
// 列表里就 Error 1364。V19 把两个 JSON 列改成 MEDIUMTEXT（长文本不能带 DEFAULT）
// 之后，交付 INSERT 省略它们会让每一次 CommitChat 失败、平台聊天整体不可用。
// SQLite 不强制这条规则，所以这里直接按 MySQL 渲染结果核对，无需真机。
func TestTurnUpsertCoversMySQLRequiredColumns(t *testing.T) {
	var base []column
	for _, tb := range schemaV2 {
		if tb.name == "turns" {
			base = tb.cols
		}
	}
	if base == nil {
		t.Fatal("未找到 turns 建表定义")
	}
	final := map[string]column{}
	for _, c := range base {
		final[c.name] = c
	}
	for _, list := range [][]column{turnColumnsV17, turnColumnsV18, turnWidenedColumnsV19} {
		for _, c := range list {
			final[c.name] = c
		}
	}
	inInsert := map[string]bool{}
	for _, n := range turnUpsertColumns {
		inInsert[n] = true
	}
	for name, c := range final {
		ddl := renderMySQLColumn(c)
		if !strings.Contains(ddl, "NOT NULL") || strings.Contains(ddl, "DEFAULT") {
			continue
		}
		if !inInsert[name] {
			t.Errorf("turns.%s 在 MySQL 上 NOT NULL 且无 DEFAULT，却不在交付 INSERT 列里：%s", name, ddl)
		}
	}
}

func mysqlTextCapacity(ddl string) (int, error) {
	if strings.Contains(ddl, "MEDIUMTEXT") {
		return 16 << 20, nil
	}
	if i := strings.Index(ddl, "VARCHAR("); i >= 0 {
		var n int
		if _, err := fmt.Sscanf(ddl[i+len("VARCHAR("):], "%d", &n); err != nil {
			return 0, fmt.Errorf("解析列长度失败: %s", ddl)
		}
		return n, nil
	}
	return 0, fmt.Errorf("未识别的列类型: %s", ddl)
}

// 真机门禁：MySQL 上用真实量级的观测载荷落一次 Turn，V19 之前会 Error 1406。
func TestTurnsObservabilityPayloadMySQL(t *testing.T) {
	s := openMySQLIsolated(t)
	ctx := context.Background()
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate mysql: %v", err)
	}
	sess := &session.Session{ID: "s-v19-" + randID(), Name: "v19", CreatedAt: time.Now()}
	if err := s.Sessions().Create(ctx, sess); err != nil {
		t.Fatalf("create session: %v", err)
	}
	turn := &session.Turn{
		ID: "t-v19-" + randID(), SessionID: sess.ID, Status: session.TurnDone,
		Input: "排查", Output: "结论",
		ConfigSnapshot: `{"approval_mode":"","context_window":128000,"disabled_tools":[],"exec_auto_approve_disabled":[],"exec_shell_enabled":false,"max_iterations":30,"max_tool_calls":40,"model":"deepseek-chat","output_tokens":64000,"require_approval":true,"result_max_bytes":32768,"secret_access":"always","timeout_seconds":600,"tool_calling":"auto","turn_max_bytes":262144}`,
		FailureCounts: map[string]int{
			"APPROVAL_TIMEOUT": 2, "CONTEXT_BUDGET": 1, "INVALID_ARGUMENT": 3,
			"MODEL_REQUEST_FAILED": 1, "RBAC_DENIED": 4, "SCOPE_DENIED": 2,
			"TOOL_TIMEOUT": 5, "UNKNOWN_TOOL": 1,
		},
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	if err := s.Turns().Create(ctx, turn); err != nil {
		t.Fatalf("turn 观测载荷落库失败（列容量不足）: %v", err)
	}
}
