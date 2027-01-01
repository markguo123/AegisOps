package requestset

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrMalformedRequest 表示实际 HTTP 请求无法被解析成受控的请求事实。
var ErrMalformedRequest = errors.New("malformed target request")

// Facts 将实际 HTTP 请求解析成受授权复核的请求事实。Gateway 与 Worker
// 共用同一解析，避免两侧对同一请求得出不同结论。
//
// 只接受 GET；拒绝绝对 URI、路径穿越/重复分隔符、watch、Upgrade 与未知查询
// 参数。发现路径只允许 timeout 传输提示；资源读取只允许冻结的选择器、
// 分页与日志参数。
func Facts(method, requestURI string) (Request, error) {
	if method != "GET" {
		return Request{}, fmt.Errorf("%w: 只允许 GET", ErrMalformedRequest)
	}
	if !strings.HasPrefix(requestURI, "/") || strings.HasPrefix(requestURI, "//") {
		return Request{}, fmt.Errorf("%w: 路径必须是绝对路径", ErrMalformedRequest)
	}
	parsed, err := url.ParseRequestURI(requestURI)
	if err != nil || parsed.IsAbs() || parsed.RawPath != "" || parsed.Fragment != "" || parsed.ForceQuery {
		return Request{}, fmt.Errorf("%w: 请求地址非法", ErrMalformedRequest)
	}
	path := parsed.Path
	if path == "" || strings.Contains(path, "//") || strings.Contains(path, "..") || strings.HasSuffix(path, "/") {
		return Request{}, fmt.Errorf("%w: 请求路径非法", ErrMalformedRequest)
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return Request{}, fmt.Errorf("%w: 查询参数非法", ErrMalformedRequest)
	}
	if isDiscoveryPath(path) {
		if err := allowOnly(query, map[string]bool{"timeout": true}); err != nil {
			return Request{}, err
		}
		if timeout := query.Get("timeout"); timeout != "" {
			if _, err := parseRequestTimeout(timeout); err != nil {
				return Request{}, err
			}
		}
		return Request{Method: "GET", Path: path}, nil
	}
	group, version, namespace, resource, name, subresource, ok := splitResourcePath(path)
	if !ok {
		return Request{}, fmt.Errorf("%w: 不是可识别的资源路径", ErrMalformedRequest)
	}
	facts := Request{Method: "GET", Group: group, Version: version, Namespace: namespace, Resource: resource, Name: name, Subresource: subresource}
	if name == "" {
		facts.Verb = "list"
	} else {
		facts.Verb = "get"
	}
	if subresource == "log" {
		if err := parseLogQuery(query, &facts); err != nil {
			return Request{}, err
		}
		return facts, nil
	}
	if err := allowOnly(query, map[string]bool{"limit": true, "continue": true, "labelSelector": true, "fieldSelector": true, "timeout": true}); err != nil {
		return Request{}, err
	}
	if timeout := query.Get("timeout"); timeout != "" {
		if _, err := parseRequestTimeout(timeout); err != nil {
			return Request{}, err
		}
	}
	facts.LabelSelector = query.Get("labelSelector")
	facts.FieldSelector = query.Get("fieldSelector")
	facts.Continue = query.Get("continue")
	if limit := query.Get("limit"); limit != "" {
		value, err := strconv.Atoi(limit)
		if err != nil || value <= 0 || value > MaxPageSize {
			return Request{}, fmt.Errorf("%w: limit 超出允许范围", ErrMalformedRequest)
		}
		facts.Limit = value
	}
	if facts.Verb == "get" && (facts.LabelSelector != "" || facts.FieldSelector != "" || facts.Limit != 0 || facts.Continue != "") {
		return Request{}, fmt.Errorf("%w: 具名读取不得携带列表参数", ErrMalformedRequest)
	}
	if facts.Continue != "" && !validContinueToken(facts.Continue) {
		return Request{}, fmt.Errorf("%w: continue 令牌非法", ErrMalformedRequest)
	}
	return facts, nil
}

func isDiscoveryPath(path string) bool {
	switch path {
	case "/api", "/apis", "/version", "/api/v1":
		return true
	}
	rest, ok := strings.CutPrefix(path, "/apis/")
	if !ok {
		return false
	}
	parts := strings.Split(rest, "/")
	if len(parts) == 1 {
		return validAPIGroup(parts[0])
	}
	return len(parts) == 2 && validAPIGroup(parts[0]) && validAPIVersion(parts[1])
}

func splitResourcePath(path string) (group, version, namespace, resource, name, subresource string, ok bool) {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	switch {
	case len(parts) >= 2 && parts[0] == "api" && parts[1] == "v1":
		group, version, parts = "", "v1", parts[2:]
	case len(parts) >= 3 && parts[0] == "apis":
		if !validAPIGroup(parts[1]) || !validAPIVersion(parts[2]) {
			return "", "", "", "", "", "", false
		}
		group, version, parts = parts[1], parts[2], parts[3:]
	default:
		return "", "", "", "", "", "", false
	}
	if len(parts) >= 3 && parts[0] == "namespaces" && validNamespaceName(parts[1]) {
		namespace = parts[1]
		parts = parts[2:]
	}
	if len(parts) == 0 || len(parts) > 3 || !validResourceName(parts[0]) {
		return "", "", "", "", "", "", false
	}
	resource = parts[0]
	if len(parts) >= 2 {
		name = parts[1]
		if !validObjectName(name) {
			return "", "", "", "", "", "", false
		}
	}
	if len(parts) == 3 {
		subresource = parts[2]
		if !validResourceName(subresource) {
			return "", "", "", "", "", "", false
		}
	}
	return group, version, namespace, resource, name, subresource, true
}

func parseLogQuery(query url.Values, facts *Request) error {
	if err := allowOnly(query, map[string]bool{"container": true, "tailLines": true, "sinceSeconds": true, "sinceTime": true, "timestamps": true, "previous": true, "limitBytes": true, "timeout": true}); err != nil {
		return err
	}
	if follow := query.Get("follow"); follow != "" {
		return fmt.Errorf("%w: 禁止流式日志", ErrMalformedRequest)
	}
	if container := query.Get("container"); container != "" && !validObjectName(container) {
		return fmt.Errorf("%w: container 名称非法", ErrMalformedRequest)
	}
	if tail := query.Get("tailLines"); tail != "" {
		if _, err := parseBoundedSeconds(tail, 10000); err != nil {
			return fmt.Errorf("%w: tailLines 非法", ErrMalformedRequest)
		}
	}
	if since := query.Get("sinceSeconds"); since != "" {
		if _, err := parseBoundedSeconds(since, 7*24*3600); err != nil {
			return fmt.Errorf("%w: sinceSeconds 非法", ErrMalformedRequest)
		}
	}
	if sinceTime := query.Get("sinceTime"); sinceTime != "" {
		if len(sinceTime) > 64 || strings.ContainsAny(sinceTime, "\x00\r\n\t ") {
			return fmt.Errorf("%w: sinceTime 非法", ErrMalformedRequest)
		}
	}
	for _, key := range []string{"timestamps", "previous"} {
		if value := query.Get(key); value != "" && value != "true" && value != "false" {
			return fmt.Errorf("%w: %s 只能是布尔值", ErrMalformedRequest, key)
		}
	}
	if limit := query.Get("limitBytes"); limit != "" {
		if _, err := parseBoundedSeconds(limit, 32*1024*1024); err != nil {
			return fmt.Errorf("%w: limitBytes 非法", ErrMalformedRequest)
		}
	}
	if timeout := query.Get("timeout"); timeout != "" {
		if _, err := parseRequestTimeout(timeout); err != nil {
			return err
		}
	}
	return nil
}

func allowOnly(query url.Values, allowed map[string]bool) error {
	for key := range query {
		if !allowed[key] {
			return fmt.Errorf("%w: 查询参数 %q 不在允许范围", ErrMalformedRequest, key)
		}
	}
	return nil
}

func parseBoundedSeconds(raw string, max int) (int, error) {
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 || value > max {
		return 0, fmt.Errorf("%w: 数值参数超出允许范围", ErrMalformedRequest)
	}
	return value, nil
}

func validAPIGroup(group string) bool {
	if group == "" || len(group) > 253 {
		return false
	}
	for _, part := range strings.Split(group, ".") {
		if part == "" || len(part) > 63 {
			return false
		}
		for _, r := range part {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return !strings.HasPrefix(group, "-") && !strings.HasSuffix(group, "-")
}

func validAPIVersion(version string) bool {
	if version == "" || len(version) > 63 {
		return false
	}
	for _, r := range version {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

func validNamespaceName(namespace string) bool {
	return len(namespace) > 0 && len(namespace) <= 63 && validObjectName(namespace)
}

func validResourceName(resource string) bool {
	if resource == "" || len(resource) > 253 {
		return false
	}
	for _, r := range resource {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

func validObjectName(name string) bool {
	if name == "" || len(name) > 253 {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}
func parseRequestTimeout(raw string) (time.Duration, error) {
	duration, err := time.ParseDuration(raw)
	if err != nil {
		seconds, parseErr := parseBoundedSeconds(raw, 60)
		if parseErr != nil {
			return 0, parseErr
		}
		duration = time.Duration(seconds) * time.Second
	}
	if duration < 0 || duration > 60*time.Second {
		return 0, fmt.Errorf("%w: timeout out of range", ErrMalformedRequest)
	}
	return duration, nil
}
