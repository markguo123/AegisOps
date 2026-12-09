package agent

import (
	"encoding/json"
	"strconv"
	"strings"
)

// coerceToolArguments 把 LLM 参数先收敛到 schema 声明的类型再校验
// （V4 P1 §3.5(3)，借鉴 HolmesGPT tools.py 的 coerce-then-validate）。
// 只做无损转换：字符串 ↔ 数字/布尔按 schema 目标类型解析；解析失败保留原值，
// 交给既有校验给出 INVALID_ARGUMENT。不改动 schema 未声明的字段。
func coerceToolArguments(schema any, raw json.RawMessage) json.RawMessage {
	root, ok := schema.(map[string]any)
	if !ok || len(raw) == 0 {
		return raw
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return raw
	}
	coerced, changed := coerceValue(root, value)
	if !changed {
		return raw
	}
	out, err := json.Marshal(coerced)
	if err != nil {
		return raw
	}
	return out
}

// coerceValue 返回收敛后的值与是否发生改动；对象/数组递归处理子项。
func coerceValue(spec map[string]any, value any) (any, bool) {
	switch spec["type"] {
	case "object":
		obj, ok := value.(map[string]any)
		if !ok {
			return value, false
		}
		props, _ := spec["properties"].(map[string]any)
		changed := false
		for key, item := range obj {
			prop, ok := props[key].(map[string]any)
			if !ok {
				continue
			}
			if next, did := coerceValue(prop, item); did {
				obj[key] = next
				changed = true
			}
		}
		return obj, changed
	case "array":
		arr, ok := value.([]any)
		if !ok {
			return value, false
		}
		items, _ := spec["items"].(map[string]any)
		if items == nil {
			return value, false
		}
		changed := false
		for i, item := range arr {
			if next, did := coerceValue(items, item); did {
				arr[i] = next
				changed = true
			}
		}
		return arr, changed
	case "integer":
		s, ok := value.(string)
		if !ok {
			return value, false
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
			return n, true
		}
		return value, false
	case "number":
		s, ok := value.(string)
		if !ok {
			return value, false
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			return f, true
		}
		return value, false
	case "boolean":
		s, ok := value.(string)
		if !ok {
			return value, false
		}
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "true":
			return true, true
		case "false":
			return false, true
		}
		return value, false
	case "string":
		switch v := value.(type) {
		case float64:
			return strconv.FormatFloat(v, 'f', -1, 64), true
		case bool:
			return strconv.FormatBool(v), true
		}
		return value, false
	}
	return value, false
}