package agentruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

// errToolCallConflict 表示同一个逻辑调用（持久 toolCallId + 稳定子序号）
// 出现了不同的参数。按 07 的请求集契约，此时必须报冲突，禁止换一个
// 摘要再生成第二笔执行。
var errToolCallConflict = errors.New("tool call identity conflict")

// errMissingToolCallID 表示调用方没有提供模型下发的持久调用标识。
// 按 07，缺少模型 ID 时由 Runtime 分配并先持久化，因此工具层不做
// 摘要回退，直接拒绝，避免产生无法对齐的隐式第二身份。
var errMissingToolCallID = errors.New("missing persistent tool call id")

// toolCallIdentity 构造一次子操作的持久工具调用标识，对应 07 的
// 「同一运行内逻辑调用身份固定为持久 toolCallId 加稳定子序号」：
// 前缀是对原始标识的无损安全编码，后缀是冻结分支与目标顺序确定的
// 子序号。参数摘要不参与身份，只用于检测同一逻辑调用的参数变化。
func toolCallIdentity(ctx context.Context, branch string, ordinal int) (string, error) {
	base := tools.ToolCallID(ctx)
	if base == "" {
		return "", errMissingToolCallID
	}
	suffix := "." + branch + "." + strconv.Itoa(ordinal)
	encoded := encodeToolCallIdentity(base)
	const maxLength = 128
	if len(encoded)+len(suffix) > maxLength {
		// 截断会丢失原始标识的尾部差异，因此必须补上覆盖完整原始标识的
		// 摘要。字面量 '_' 在编码中始终写作 "_x5f"，"_h" 标记不会与
		// 编码结果混淆。
		digest := sha256.Sum256([]byte(base))
		hash := "_h" + hex.EncodeToString(digest[:])[:16]
		keep := maxLength - len(suffix) - len(hash)
		if keep < 1 {
			keep = 1
		}
		encoded = encoded[:keep] + hash
	}
	return encoded + suffix, nil
}

// toolCallRejection 把调用身份问题转换成中性的边界结果：既不重试，也不
// 另起一笔执行。权限/身份边界不是错误，因此不向上返回故障。
func toolCallRejection(err error) (tools.ToolResult, bool) {
	switch {
	case errors.Is(err, errToolCallConflict):
		return tools.ResultError("同一调用的参数已发生变化，已拒绝再次执行；如需新目标请重新发起调用。"), true
	case errors.Is(err, errMissingToolCallID):
		return tools.ResultError("本次调用缺少可追踪的调用标识，未执行。"), true
	}
	return tools.ToolResult{}, false
}

// encodeToolCallIdentity 把任意外部标识无损编码到工作负载标识允许的
// 字符集：允许字符原样保留（'_' 除外），其余字节写成 "_x" 加两位十六
// 进制。编码可逆，因此 "a/b" 与 "a?b" 不会像替换式清洗那样碰撞。
func encodeToolCallIdentity(value string) string {
	var builder strings.Builder
	builder.Grow(len(value))
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c == '_' || c == '.':
			builder.WriteByte('_')
			builder.WriteByte('x')
			builder.WriteString(hex.EncodeToString([]byte{c}))
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-':
			builder.WriteByte(c)
		default:
			builder.WriteByte('_')
			builder.WriteByte('x')
			builder.WriteString(hex.EncodeToString([]byte{c}))
		}
	}
	return builder.String()
}

// beginToolCall 派生标识并登记本次逻辑调用的参数摘要。同一标识第二次
// 出现时只允许参数完全一致的恢复/重试；参数变化一律报冲突，由调用方
// 转换成中性的拒绝结果，不再发起提议。
func (e *GeneralEngine) beginToolCall(ctx context.Context, branch string, ordinal int, params string) (string, error) {
	identity, err := toolCallIdentity(ctx, branch, ordinal)
	if err != nil {
		return "", err
	}
	digest := store.ExecutionFieldDigest(params)
	e.callMu.Lock()
	defer e.callMu.Unlock()
	if e.callParams == nil {
		e.callParams = map[string]string{}
	}
	if previous, ok := e.callParams[identity]; ok {
		if previous != digest {
			return "", errToolCallConflict
		}
		return identity, nil
	}
	e.callParams[identity] = digest
	return identity, nil
}