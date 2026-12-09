package agent

import (
	"encoding/json"
	"regexp"
	"strings"
)

var toolTargetField = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)

// invocationFor 重建一次工具调用的完整调用式。工具未执行（被拒/被拦）时
// presentation.Command 为空，证据仍必须能看出模型请求了什么。
func invocationFor(tool string, args json.RawMessage) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(args, &fields) == nil {
		var command string
		if json.Unmarshal(fields["command"], &command) == nil && strings.TrimSpace(command) != "" {
			return command
		}
		var argv []string
		if json.Unmarshal(fields["argv"], &argv) == nil && len(argv) > 0 {
			return strings.Join(argv, " ")
		}
	}
	text := strings.TrimSpace(string(args))
	if text == "" || text == "null" {
		return tool
	}
	return tool + " " + text
}

func toolTargetSummary(tool string, args json.RawMessage) string {
	switch tool {
	case "get_resource", "list_resources", "diagnose_resource", "get_logs":
	default:
		return ""
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(args, &fields) != nil {
		return ""
	}
	var kind string
	if json.Unmarshal(fields["kind"], &kind) == nil && strings.EqualFold(strings.TrimSpace(kind), "secret") {
		return ""
	}
	var parts []string
	for _, key := range []string{"namespace", "kind", "name", "pod", "container", "instance"} {
		var value string
		if json.Unmarshal(fields[key], &value) == nil && toolTargetField.MatchString(value) {
			parts = append(parts, key+"="+value)
		}
	}
	return strings.Join(parts, ", ")
}
