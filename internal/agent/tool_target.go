package agent

import (
	"encoding/json"
	"regexp"
	"strings"
)

var toolTargetField = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)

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
