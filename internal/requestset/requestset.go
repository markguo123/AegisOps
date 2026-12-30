// Package requestset 定义 V5 受控只读请求集（07 §04B）。
//
// 一条可证明只读的 kubectl 计划在 API 侧被展开成有限条 Kubernetes 请求规则：
// primary（业务读取）、discovery（同租约附属元数据）与 related（describe 依赖）。
// 规则随租约冻结，Gateway 对每个实际请求按规则复核，API 再按当前业务状态授权。
// 本包只做纯函数推导、校验、规范化与匹配，不访问集群、数据库或日志。
package requestset

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Version 是当前请求集编码版本。未知版本一律拒绝，不做降级。
const Version = 1

// 用途取值。
const (
	PurposePrimary   = "primary"
	PurposeDiscovery = "discovery"
	PurposeRelated   = "related"
)

// 作用域取值。
const (
	ScopeCluster       = "cluster"
	ScopeNamespace     = "namespace"
	ScopeAllNamespaces = "allNamespaces"
)

// 每页上限与分页参数上限（07 §04B「动态值与分页」）。
const (
	MaxPageSize   = 500
	MaxPageBudget = 50
)

var (
	// ErrInvalid 表示请求集结构或取值不满足契约。
	ErrInvalid = errors.New("invalid request set")
	// ErrUnsupported 表示命令包含无法用有限请求集约束的构造。
	ErrUnsupported = errors.New("command is not bounded by a request set")
)

// Rule 是一条冻结的请求规则。字段互斥由 Validate 强制：
// primary/related 使用资源字段，discovery 只使用 Path。
type Rule struct {
	ID            string `json:"id"`
	Purpose       string `json:"purpose"`
	Group         string `json:"group"`
	Version       string `json:"version"`
	Resource      string `json:"resource"`
	Subresource   string `json:"subresource,omitempty"`
	Scope         string `json:"scope"`
	Namespace     string `json:"namespace,omitempty"`
	Name          string `json:"name,omitempty"`
	Verb          string `json:"verb"`
	LabelSelector string `json:"labelSelector,omitempty"`
	FieldSelector string `json:"fieldSelector,omitempty"`
	Limit         int    `json:"limit,omitempty"`
	ChunkSize     int    `json:"chunkSize,omitempty"`
	ParentRuleID  string `json:"parentRuleId,omitempty"`
	Path          string `json:"path,omitempty"`
}

// Set 是冻结在 target_access_leases.constraints 中的请求集。
type Set struct {
	RequestSetVersion int    `json:"requestSetVersion"`
	Requests          []Rule `json:"requests"`
}

// Request 是 Gateway 从实际 HTTP 请求提取并提交复核的事实。
type Request struct {
	Method        string
	Path          string
	Group         string
	Version       string
	Resource      string
	Subresource   string
	Namespace     string
	Name          string
	Verb          string
	LabelSelector string
	FieldSelector string
	Limit         int
	Continue      string
	// ParentFacts 是 Gateway 在同一执行内从已授权成功响应提取的最小事实，
	// 仅 related 规则使用。API 不接受 Worker 自报的父对象事实。
	ParentFacts *ParentFacts
}

// ParentFacts 是 related 模板允许引用的最小父对象事实。
type ParentFacts struct {
	RuleID    string            `json:"ruleId"`
	UID       string            `json:"uid"`
	Name      string            `json:"name"`
	Namespace string            `json:"namespace"`
	Kind      string            `json:"kind"`
	Selector  string            `json:"selector"`
	Labels    map[string]string `json:"labels,omitempty"`
}

// Key 返回规则的稳定内容键（不含 ID），用于去重。
func (r Rule) Key() string {
	raw, _ := json.Marshal(r)
	return string(raw)
}

// Canonical 返回稳定字节编码：规则按 ID 排序，重复项已合并。
func (s Set) Canonical() (string, error) {
	normalized := s.normalized()
	raw, err := json.Marshal(normalized)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// Digest 是请求集的摘要，用于冻结 target 与比对 Worker 复核结果。
func (s Set) Digest() (string, error) {
	canonical, err := s.Canonical()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:]), nil
}

func (s Set) normalized() Set {
	out := Set{RequestSetVersion: s.RequestSetVersion}
	seen := map[string]bool{}
	out.Requests = make([]Rule, 0, len(s.Requests))
	for _, rule := range s.Requests {
		key := rule.Key()
		if seen[key] {
			continue
		}
		seen[key] = true
		out.Requests = append(out.Requests, rule)
	}
	sort.Slice(out.Requests, func(i, j int) bool { return out.Requests[i].ID < out.Requests[j].ID })
	return out
}

// Validate 校验请求集是否满足 07 §04B 的互斥字段、作用域与主读取要求。
func (s Set) Validate() error {
	if s.RequestSetVersion != Version || len(s.Requests) == 0 {
		return fmt.Errorf("%w: 版本必须为 %d 且请求集不能为空", ErrInvalid, Version)
	}
	ids := map[string]Rule{}
	primaries := map[string]bool{}
	hasPrimary := false
	for _, rule := range s.Requests {
		if err := rule.validate(); err != nil {
			return err
		}
		if _, exists := ids[rule.ID]; exists {
			return fmt.Errorf("%w: 规则 id %q 重复", ErrInvalid, rule.ID)
		}
		ids[rule.ID] = rule
		if rule.Purpose == PurposePrimary {
			hasPrimary = true
			primaries[rule.ID] = true
		}
	}
	for _, rule := range s.Requests {
		if rule.Purpose != PurposeRelated {
			continue
		}
		parent, ok := ids[rule.ParentRuleID]
		if !ok || !primaries[rule.ParentRuleID] || parent.Purpose != PurposePrimary {
			return fmt.Errorf("%w: related 规则 %q 的 parentRuleId 必须指向同一请求集内的 primary 规则", ErrInvalid, rule.ID)
		}
	}
	if !hasPrimary {
		return fmt.Errorf("%w: 业务租约必须包含 primary 读取，禁止纯发现租约", ErrInvalid)
	}
	return nil
}

func (r Rule) validate() error {
	if !validRuleID(r.ID) {
		return fmt.Errorf("%w: 规则 id %q 必须是稳定且安全的标识", ErrInvalid, r.ID)
	}
	if r.Verb != "get" && r.Verb != "list" {
		return fmt.Errorf("%w: 规则 %q 的 verb 只能是 get 或 list", ErrInvalid, r.ID)
	}
	switch r.Purpose {
	case PurposePrimary, PurposeRelated:
		return r.validateResource()
	case PurposeDiscovery:
		return r.validateDiscovery()
	default:
		return fmt.Errorf("%w: 规则 %q 的用途未知", ErrInvalid, r.ID)
	}
}

func (r Rule) validateResource() error {
	if r.Resource == "" || r.Version == "" || r.Path != "" {
		return fmt.Errorf("%w: 规则 %q 必须声明 resource/version 且不得带 path", ErrInvalid, r.ID)
	}
	if len(validation.IsDNS1123Subdomain(r.Resource)) != 0 || (r.Group != "" && len(validation.IsDNS1123Subdomain(r.Group)) != 0) || len(validation.IsDNS1123Label(r.Version)) != 0 {
		return fmt.Errorf("%w: 规则 %q 的 group/version/resource 非法", ErrInvalid, r.ID)
	}
	if r.Subresource != "" && (r.Subresource != "log" || r.Resource != "pods" || r.Group != "" || r.Verb != "get") {
		return fmt.Errorf("%w: 规则 %q 的子资源不受支持", ErrInvalid, r.ID)
	}
	if r.Verb == "get" && r.Name == "" {
		return fmt.Errorf("%w: 规则 %q 的 get 必须指定名称", ErrInvalid, r.ID)
	}
	if r.Verb == "list" && r.Name != "" {
		return fmt.Errorf("%w: 规则 %q 的 list 不得指定名称", ErrInvalid, r.ID)
	}
	if r.Verb == "get" && (r.LabelSelector != "" || r.Limit != 0 || r.ChunkSize != 0) {
		return fmt.Errorf("%w: 规则 %q 的 get 不得带选择器或分页", ErrInvalid, r.ID)
	}
	switch r.Scope {
	case ScopeNamespace:
		if len(validation.IsDNS1123Label(r.Namespace)) != 0 {
			return fmt.Errorf("%w: 规则 %q 的 namespace 非法", ErrInvalid, r.ID)
		}
	case ScopeCluster:
		if r.Namespace != "" || r.Verb != "get" && r.Verb != "list" {
			return fmt.Errorf("%w: 规则 %q 的集群范围非法", ErrInvalid, r.ID)
		}
	case ScopeAllNamespaces:
		if r.Namespace != "" || r.Verb != "list" {
			return fmt.Errorf("%w: 规则 %q 的全命名空间范围非法", ErrInvalid, r.ID)
		}
	default:
		return fmt.Errorf("%w: 规则 %q 的 scope 未知", ErrInvalid, r.ID)
	}
	if r.Name != "" && len(validation.IsDNS1123Subdomain(r.Name)) != 0 {
		return fmt.Errorf("%w: 规则 %q 的名称非法", ErrInvalid, r.ID)
	}
	if r.LabelSelector != "" {
		if _, err := labels.Parse(r.LabelSelector); err != nil {
			return fmt.Errorf("%w: 规则 %q 的 labelSelector 非法", ErrInvalid, r.ID)
		}
	}
	if r.FieldSelector != "" {
		if _, err := parseFieldSelector(r.FieldSelector); err != nil {
			return fmt.Errorf("%w: 规则 %q 的 fieldSelector 非法", ErrInvalid, r.ID)
		}
	}
	if r.Limit < 0 || r.Limit > MaxPageSize || r.ChunkSize < 0 || r.ChunkSize > MaxPageSize {
		return fmt.Errorf("%w: 规则 %q 的分页上限超出 %d", ErrInvalid, r.ID, MaxPageSize)
	}
	if r.Limit == 0 && r.Verb == "list" {
		return fmt.Errorf("%w: 规则 %q 的 list 必须有分页上限", ErrInvalid, r.ID)
	}
	if r.ParentRuleID != "" && r.Purpose != PurposeRelated {
		return fmt.Errorf("%w: 规则 %q 只有 related 可以带 parentRuleId", ErrInvalid, r.ID)
	}
	return nil
}

func (r Rule) validateDiscovery() error {
	if r.Path == "" || r.Resource != "" || r.Group != "" || r.Version != "" || r.Name != "" || r.Namespace != "" || r.Scope != "" || r.Verb != "get" || r.LabelSelector != "" || r.FieldSelector != "" || r.Limit != 0 || r.ChunkSize != 0 || r.ParentRuleID != "" || r.Subresource != "" {
		return fmt.Errorf("%w: 规则 %q 的发现请求只能是无查询的精确元数据路径", ErrInvalid, r.ID)
	}
	if !IsDiscoveryPath(r.Path) {
		return fmt.Errorf("%w: 规则 %q 的发现路径不受支持", ErrInvalid, r.ID)
	}
	return nil
}

// IsDiscoveryPath 只接受精确的原生发现路径，拒绝前缀放行。
func IsDiscoveryPath(path string) bool {
	switch path {
	case "/api", "/apis", "/version", "/api/v1":
		return true
	}
	if !strings.HasPrefix(path, "/apis/") || strings.HasSuffix(path, "/") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(path, "/apis/"), "/")
	switch len(parts) {
	case 1:
		return len(validation.IsDNS1123Subdomain(parts[0])) == 0
	case 2:
		return len(validation.IsDNS1123Subdomain(parts[0])) == 0 && len(validation.IsDNS1123Label(parts[1])) == 0
	default:
		return false
	}
}

// Find 按实际请求事实精确匹配规则。返回 nil 表示没有可用规则（拒绝）。
func (s Set) Find(req Request) *Rule {
	for i := range s.Requests {
		rule := s.Requests[i]
		if rule.Purpose == PurposeDiscovery {
			if req.Method == "GET" && req.Path == rule.Path && req.Resource == "" && req.Name == "" && req.Namespace == "" && req.LabelSelector == "" && req.FieldSelector == "" && req.Limit == 0 && req.Continue == "" {
				return &s.Requests[i]
			}
			continue
		}
		if !rule.matches(req) {
			continue
		}
		return &s.Requests[i]
	}
	return nil
}

func (r Rule) matches(req Request) bool {
	if req.Method != "GET" || req.Group != r.Group || req.Version != r.Version || req.Resource != r.Resource || req.Subresource != r.Subresource || req.Name != r.Name || req.Verb != r.Verb {
		return false
	}
	switch r.Scope {
	case ScopeCluster:
		if req.Namespace != "" {
			return false
		}
	case ScopeNamespace:
		if req.Namespace != r.Namespace {
			return false
		}
	case ScopeAllNamespaces:
		if req.Namespace != "" {
			return false
		}
	default:
		return false
	}
	if !selectorEqual(r.LabelSelector, req.LabelSelector, true) || !selectorEqual(r.FieldSelector, req.FieldSelector, false) {
		return false
	}
	if r.Verb == "list" {
		if r.Limit == 0 || req.Limit != r.Limit {
			return false
		}
		if req.Continue != "" && !validContinueToken(req.Continue) {
			return false
		}
	} else if req.Limit != 0 || req.Continue != "" {
		return false
	}
	if r.Purpose == PurposeRelated && !r.matchParent(req.ParentFacts) {
		return false
	}
	return true
}

// matchParent 校验 related 规则引用的父对象事实。事件必须精确绑定 UID，
// 附带 name/namespace/kind 与主对象一致；ReplicaSet 依赖要求同 namespace 且
// 非空、语义相等的 selector。归属关系仍由 ownerReference UID 另行核对。
func (r Rule) matchParent(facts *ParentFacts) bool {
	if facts == nil || facts.RuleID != r.ParentRuleID || facts.UID == "" || facts.Name == "" || facts.Namespace == "" {
		return false
	}
	if r.Resource == "events" && r.Group == "" {
		uid, ok := cutFieldSelector(r.FieldSelector, "involvedObject.uid")
		if !ok || uid != facts.UID {
			return false
		}
		name, ok := cutFieldSelector(r.FieldSelector, "involvedObject.name")
		if ok && name != facts.Name {
			return false
		}
		namespace, ok := cutFieldSelector(r.FieldSelector, "involvedObject.namespace")
		if ok && namespace != facts.Namespace {
			return false
		}
		kind, ok := cutFieldSelector(r.FieldSelector, "involvedObject.kind")
		if ok && !strings.EqualFold(kind, facts.Kind) {
			return false
		}
		return true
	}
	if r.Resource == "replicasets" && r.Group == "apps" {
		if r.Scope != ScopeNamespace || r.Namespace != facts.Namespace || r.LabelSelector == "" {
			return false
		}
		return selectorEqual(r.LabelSelector, facts.Selector, true)
	}
	return false
}

// Derive 把一条已证明只读的 kubectl 计划展开成请求集与规范命令文本。
// 任何无法用有限请求集约束的构造都返回 ErrUnsupported；绝不猜测或放宽。
func Derive(analysis cmdplan.Analysis, defaultNamespace string) (Set, string, error) {
	if !analysis.ProvablyReadOnly || len(analysis.Program.Commands) == 0 {
		return Set{}, "", fmt.Errorf("%w: 命令未被证明只读", ErrUnsupported)
	}
	for _, call := range analysis.Calls {
		if call.Verb == "describe" && (len(analysis.Calls) != 1 || len(analysis.Program.Commands) != 1 || len(analysis.Program.Commands[0].Stages) != 1) {
			return Set{}, "", ErrUnsupported
		}
	}
	callIndex := 0
	var rules []Rule
	program := cmdplan.Program{Commands: make([]cmdplan.Command, 0, len(analysis.Program.Commands))}
	for _, command := range analysis.Program.Commands {
		stages := make([]cmdplan.Stage, 0, len(command.Stages))
		for _, stage := range command.Stages {
			if stage.Kind != cmdplan.StageKubectl {
				stages = append(stages, stage)
				continue
			}
			if callIndex >= len(analysis.Calls) {
				return Set{}, "", fmt.Errorf("%w: 调用目标数量不一致", ErrUnsupported)
			}
			call := analysis.Calls[callIndex]
			callIndex++
			callRules, canonicalArgv, err := deriveCall(call, defaultNamespace)
			if err != nil {
				return Set{}, "", err
			}
			rules = append(rules, callRules...)
			stages = append(stages, cmdplan.Stage{Kind: stage.Kind, Argv: canonicalArgv})
		}
		program.Commands = append(program.Commands, cmdplan.Command{Op: command.Op, Stages: stages})
	}
	if callIndex != len(analysis.Calls) {
		return Set{}, "", fmt.Errorf("%w: 调用目标数量不一致", ErrUnsupported)
	}
	rules = append(rules, discoveryRules(rules)...)
	set := Set{RequestSetVersion: Version, Requests: dedupe(rules)}
	// 规则 ID 依赖最终规则集合顺序，重算一次保证稳定。
	set = assignIDs(set)
	if err := set.Validate(); err != nil {
		return Set{}, "", err
	}
	return set, cmdplan.RenderProgram(program), nil
}

func deriveCall(call cmdplan.Call, defaultNamespace string) ([]Rule, []string, error) {
	if call.Subresource != "" {
		return nil, nil, fmt.Errorf("%w: --subresource 不在只读请求集内", ErrUnsupported)
	}
	switch call.Verb {
	case "describe":
		// Native describe has implicit, version-dependent dependencies. Freeze only
		// its exact primary; Worker returns a labelled bounded projection instead.
		if call.Name == "" || strings.Contains(call.Kind, ",") || call.AllNamespaces || call.Selector != "" || call.FieldSelector != "" || call.ChunkSize != 0 {
			return nil, nil, ErrUnsupported
		}
		return deriveGet(call, defaultNamespace)
	case "get":
		return deriveGet(call, defaultNamespace)
	case "logs":
		return deriveLogs(call, defaultNamespace)
	case "version":
		if call.Kind != "" || call.Name != "" || call.Namespace != "" || call.AllNamespaces || call.Selector != "" || call.FieldSelector != "" {
			return nil, nil, fmt.Errorf("%w: version 不接受目标参数", ErrUnsupported)
		}
		return nil, call.Argv, nil
	default:
		return nil, nil, fmt.Errorf("%w: 动词 %q 会触发无法约束的隐式请求，改用受控精确读取", ErrUnsupported, call.Verb)
	}
}

func deriveGet(call cmdplan.Call, defaultNamespace string) ([]Rule, []string, error) {
	kinds := strings.Split(call.Kind, ",")
	argv := append([]string(nil), call.Argv...)
	chunk := call.ChunkSize
	if chunk == 0 && call.Name == "" {
		chunk = MaxPageSize
		argv = append(argv, "--chunk-size="+strconv.Itoa(chunk))
	}
	var rules []Rule
	namespaced, clusterScoped := false, false
	injectedNamespace := ""
	for _, kind := range kinds {
		entry, ok := Lookup(kind)
		if !ok {
			return nil, nil, fmt.Errorf("%w: 资源 %q 不在受信目录内", ErrUnsupported, kind)
		}
		if entry.Group == "" && entry.Resource == "secrets" {
			return nil, nil, fmt.Errorf("%w: 禁止经 kubectl 读取 Secret", ErrUnsupported)
		}
		if entry.Namespaced {
			namespaced = true
		} else {
			clusterScoped = true
		}
		namespace, scope, err := resolveScope(entry, call, defaultNamespace)
		if err != nil {
			return nil, nil, err
		}
		if entry.Namespaced && !call.AllNamespaces && call.Namespace == "" {
			injectedNamespace = namespace
		}
		rule := Rule{Purpose: PurposePrimary, Group: entry.Group, Version: entry.Version, Resource: entry.Resource, Scope: scope, Namespace: namespace, Verb: "get", Name: call.Name}
		if call.Name == "" {
			rule.Verb = "list"
			rule.LabelSelector = canonicalSelector(call.Selector)
			rule.FieldSelector = canonicalFieldSelector(call.FieldSelector)
			rule.Limit = chunk
			rule.ChunkSize = chunk
		} else if call.Selector != "" || call.FieldSelector != "" || call.ChunkSize != 0 {
			return nil, nil, fmt.Errorf("%w: 具名读取不接受选择器或分页参数", ErrUnsupported)
		}
		rules = append(rules, rule)
	}
	if namespaced && clusterScoped {
		return nil, nil, fmt.Errorf("%w: 不得混合读取命名空间级与集群级资源", ErrUnsupported)
	}
	if injectedNamespace != "" {
		// 规范命令始终显式携带 namespace，确保 Worker 侧重新推导得到同一请求集。
		argv = append(argv, "-n", injectedNamespace)
	}
	return rules, argv, nil
}

func deriveLogs(call cmdplan.Call, defaultNamespace string) ([]Rule, []string, error) {
	entry, ok := Lookup("pods")
	if !ok {
		return nil, nil, fmt.Errorf("%w: 资源目录缺少 pods", ErrUnsupported)
	}
	if call.Name == "" {
		return nil, nil, fmt.Errorf("%w: logs 必须指定 Pod", ErrUnsupported)
	}
	namespace, scope, err := resolveScope(entry, call, defaultNamespace)
	if err != nil {
		return nil, nil, err
	}
	argv := append([]string(nil), call.Argv...)
	if !call.AllNamespaces && call.Namespace == "" {
		argv = append(argv, "-n", namespace)
	}
	return []Rule{{Purpose: PurposePrimary, Group: entry.Group, Version: entry.Version, Resource: entry.Resource, Subresource: "log", Scope: scope, Namespace: namespace, Verb: "get", Name: call.Name}}, argv, nil
}

func resolveScope(entry Entry, call cmdplan.Call, defaultNamespace string) (string, string, error) {
	if call.AllNamespaces {
		if !entry.Namespaced {
			return "", "", fmt.Errorf("%w: 集群级资源 %q 不接受全命名空间范围", ErrUnsupported, entry.Resource)
		}
		return "", ScopeAllNamespaces, nil
	}
	if entry.Namespaced {
		namespace := call.Namespace
		if namespace == "" {
			namespace = defaultNamespace
		}
		if namespace == "" {
			return "", "", fmt.Errorf("%w: 缺少可冻结的 namespace", ErrUnsupported)
		}
		if len(validation.IsDNS1123Label(namespace)) != 0 {
			return "", "", fmt.Errorf("%w: namespace 非法", ErrUnsupported)
		}
		return namespace, ScopeNamespace, nil
	}
	if call.Namespace != "" {
		return "", "", fmt.Errorf("%w: 集群级资源 %q 不接受 namespace", ErrUnsupported, entry.Resource)
	}
	return "", ScopeCluster, nil
}

// discoveryRules 只为计划涉及的组/版本添加精确发现规则。发现结果不授予资源访问。
func discoveryRules(business []Rule) []Rule {
	paths := []string{"/api", "/apis", "/version", "/api/v1"}
	groups := map[string]bool{}
	versions := map[string]bool{}
	for _, rule := range business {
		if rule.Purpose == PurposeDiscovery || rule.Group == "" {
			continue
		}
		groups[rule.Group] = true
		versions[rule.Group+"/"+rule.Version] = true
	}
	for group := range groups {
		paths = append(paths, "/apis/"+group)
	}
	for key := range versions {
		paths = append(paths, "/apis/"+key)
	}
	sort.Strings(paths)
	rules := make([]Rule, 0, len(paths))
	for _, path := range paths {
		rules = append(rules, Rule{Purpose: PurposeDiscovery, Verb: "get", Path: path})
	}
	return rules
}

// validRuleID 限制规则 id 的字符集：小写字母、数字、点与连字符，
// 不能以分隔符开头或结尾，长度不超过 64。ID 会进入审计与日志，不做自由文本。
func validRuleID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for i, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case r == '.' || r == '-':
			if i == 0 || i == len(id)-1 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func validContinueToken(token string) bool {
	if token == "" || len(token) > 1024 {
		return false
	}
	for _, r := range token {
		if r < 0x21 || r > 0x7e {
			return false
		}
	}
	return true
}

func dedupe(rules []Rule) []Rule {
	seen := map[string]bool{}
	out := make([]Rule, 0, len(rules))
	for _, rule := range rules {
		key := rule.Purpose + "/" + rule.Path + "/" + rule.Group + "/" + rule.Version + "/" + rule.Resource + "/" + rule.Subresource + "/" + rule.Scope + "/" + rule.Namespace + "/" + rule.Name + "/" + rule.Verb + "/" + rule.LabelSelector + "/" + rule.FieldSelector + "/" + strconv.Itoa(rule.Limit) + "/" + rule.ParentRuleID
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, rule)
	}
	return out
}

func assignIDs(set Set) Set {
	used := map[string]bool{}
	for i := range set.Requests {
		rule := &set.Requests[i]
		sum := sha256.Sum256([]byte(rule.Key()))
		base := rule.Purpose + "." + hex.EncodeToString(sum[:4])
		id := base
		for n := 1; used[id]; n++ {
			id = base + "-" + strconv.Itoa(n)
		}
		used[id] = true
		rule.ID = id
	}
	return set
}

func canonicalSelector(value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	parsed, err := labels.Parse(value)
	if err != nil {
		return value
	}
	return parsed.String()
}

func canonicalFieldSelector(value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	parsed, err := parseFieldSelector(value)
	if err != nil {
		return value
	}
	return parsed.String()
}

func selectorEqual(frozen, actual string, isLabels bool) bool {
	if frozen == "" {
		return strings.TrimSpace(actual) == ""
	}
	if isLabels {
		canonical := canonicalSelector(actual)
		if canonical == "" {
			return false
		}
		return canonical == canonicalSelector(frozen)
	}
	canonical := canonicalFieldSelector(actual)
	if canonical == "" {
		return false
	}
	return canonical == canonicalFieldSelector(frozen)
}

// cutFieldSelector 从字段选择器中取出某个键的唯一取值。
func cutFieldSelector(selector, key string) (string, bool) {
	parsed, err := parseFieldSelector(selector)
	if err != nil {
		return "", false
	}
	var value string
	found := false
	for _, requirement := range parsed.Requirements() {
		if requirement.Field != key {
			continue
		}
		if requirement.Operator != selection.Equals || found {
			return "", false
		}
		value, found = requirement.Value, true
	}
	return value, found
}
