// Package registry 负责解析集成注册表。
//
// 注册表是一份 Markdown 文档，其中的 ```yaml 围栏块声明服务清单：
//
//	services:
//	  - name: nexus
//	    base_url: http://127.0.0.1:8080
//	    health: /healthz
//	    metrics: /metrics
//	    trace: /traces
//
// 为保持标准库优先、零第三方依赖，这里实现一个只覆盖该结构的 YAML 子集解析器：
// 支持块式列表与 `services: [{...}]` 行内列表，忽略块内其它顶层键。
package registry

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Service 是注册表中的一个服务条目。
type Service struct {
	Name    string `json:"name"`
	BaseURL string `json:"base_url"`
	Health  string `json:"health"`
	Metrics string `json:"metrics,omitempty"`
	Trace   string `json:"trace,omitempty"`
}

// Registry 是解析后的注册表。
type Registry struct {
	Source   string    `json:"source"`
	Services []Service `json:"services"`
}

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Load 读取并解析注册表文件。
func Load(path string) (*Registry, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取注册表 %q: %w", path, err)
	}
	services, err := ParseMarkdown(raw)
	if err != nil {
		return nil, fmt.Errorf("解析注册表 %q: %w", path, err)
	}
	return &Registry{Source: path, Services: services}, nil
}

// ParseMarkdown 从 Markdown 中所有 ```yaml/```yml 围栏块里提取 services。
// 不含 services 的围栏块会被忽略；一个 services 条目都没有时返回错误。
func ParseMarkdown(raw []byte) ([]Service, error) {
	blocks := extractYAMLBlocks(string(raw))
	var services []Service
	found := false
	for i, block := range blocks {
		svcs, ok, err := parseBlock(block)
		if err != nil {
			return nil, fmt.Errorf("第 %d 个 yaml 块: %w", i+1, err)
		}
		if !ok {
			continue
		}
		found = true
		services = append(services, svcs...)
	}
	if !found {
		return nil, errors.New("未找到包含 services 的 ```yaml 围栏块")
	}
	if len(services) == 0 {
		return nil, errors.New("services 列表为空")
	}
	seen := make(map[string]struct{}, len(services))
	for _, svc := range services {
		if _, dup := seen[svc.Name]; dup {
			return nil, fmt.Errorf("服务名 %q 重复", svc.Name)
		}
		seen[svc.Name] = struct{}{}
	}
	return services, nil
}

// HealthURL 返回可直接探测的健康检查地址。
// health 为绝对 URL 时原样返回，否则相对 base_url 解析；缺省为 /healthz。
func (s Service) HealthURL() string {
	return s.Resolve(s.HealthURLValue())
}

// HealthURLValue 返回 health 字段本身（相对路径或绝对 URL）。
func (s Service) HealthURLValue() string {
	if strings.TrimSpace(s.Health) == "" {
		return "/healthz"
	}
	return s.Health
}

// Resolve 把相对路径解析为基于 base_url 的绝对 URL；绝对 URL 原样返回。
func (s Service) Resolve(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	if u, err := url.Parse(ref); err == nil && u.IsAbs() {
		return ref
	}
	return strings.TrimRight(s.BaseURL, "/") + "/" + strings.TrimLeft(ref, "/")
}

// MetricsURL 返回解析后的 metrics 地址；未配置时为空。
func (s Service) MetricsURL() string { return s.Resolve(s.Metrics) }

// TraceURL 返回解析后的 trace 地址；未配置时为空。
func (s Service) TraceURL() string { return s.Resolve(s.Trace) }

// extractYAMLBlocks 提取 Markdown 中所有 yaml/yml 围栏块的内容。
func extractYAMLBlocks(md string) []string {
	var blocks []string
	var cur []string
	inFence := false
	for _, line := range strings.Split(md, "\n") {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if strings.HasPrefix(trimmed, "```") {
				lang := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(trimmed, "```")))
				if lang == "yaml" || lang == "yml" {
					inFence = true
					cur = cur[:0]
				}
			}
			continue
		}
		if strings.HasPrefix(trimmed, "```") {
			blocks = append(blocks, strings.Join(cur, "\n"))
			inFence = false
			cur = nil
			continue
		}
		cur = append(cur, line)
	}
	// 未闭合的围栏块按内容照常解析，让错误信息更具体。
	if inFence && len(cur) > 0 {
		blocks = append(blocks, strings.Join(cur, "\n"))
	}
	return blocks
}

type yamlLine struct {
	indent int
	text   string
	num    int
}

// parseBlock 解析单个 YAML 块；ok=false 表示块内没有 services 键。
func parseBlock(block string) ([]Service, bool, error) {
	lines, err := lexBlock(block)
	if err != nil {
		return nil, false, err
	}
	var services []Service
	found := false
	for i := 0; i < len(lines); i++ {
		ln := lines[i]
		key, val, ok := splitKeyValue(ln.text)
		if !ok || key != "services" {
			continue
		}
		if found {
			return nil, true, fmt.Errorf("第 %d 行: services 重复定义", ln.num)
		}
		found = true
		val = strings.TrimSpace(val)
		if val != "" {
			if !strings.HasPrefix(val, "[") {
				return nil, true, fmt.Errorf("第 %d 行: services 必须是列表", ln.num)
			}
			svcs, err := parseFlowSequence(val)
			if err != nil {
				return nil, true, fmt.Errorf("第 %d 行: %w", ln.num, err)
			}
			services = append(services, svcs...)
			continue
		}

		var pending []yamlLine
		for j := i + 1; j < len(lines); j++ {
			if lines[j].indent <= ln.indent {
				break
			}
			pending = append(pending, lines[j])
			i = j
		}
		svcs, err := parseSequence(pending)
		if err != nil {
			return nil, true, err
		}
		services = append(services, svcs...)
	}
	return services, found, nil
}

func lexBlock(block string) ([]yamlLine, error) {
	rawLines := strings.Split(strings.ReplaceAll(block, "\r\n", "\n"), "\n")
	lines := make([]yamlLine, 0, len(rawLines))
	for n, raw := range rawLines {
		num := n + 1
		raw = stripComment(raw)
		if strings.TrimSpace(raw) == "" {
			continue
		}
		indent := 0
		for indent < len(raw) && raw[indent] == ' ' {
			indent++
		}
		if indent < len(raw) && raw[indent] == '\t' {
			return nil, fmt.Errorf("第 %d 行: 缩进不允许使用 tab", num)
		}
		text := raw[indent:]
		if text == "---" || text == "..." {
			continue
		}
		lines = append(lines, yamlLine{indent: indent, text: text, num: num})
	}
	return lines, nil
}

// stripComment 去掉引号外、前面是空白（或行首）的 # 注释。
func stripComment(line string) string {
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quote != 0:
			if c == '\\' && quote == '"' && i+1 < len(line) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '#':
			if i == 0 || line[i-1] == ' ' || line[i-1] == '\t' {
				return line[:i]
			}
		}
	}
	return line
}

func parseSequence(lines []yamlLine) ([]Service, error) {
	var services []Service
	var cur map[string]string
	var curIndent, curLine int

	flush := func() error {
		if cur == nil {
			return nil
		}
		svc, err := buildService(cur, curLine)
		if err != nil {
			return err
		}
		services = append(services, svc)
		cur = nil
		return nil
	}

	for _, ln := range lines {
		text := ln.text
		if text == "-" || strings.HasPrefix(text, "- ") || strings.HasPrefix(text, "-\t") {
			if err := flush(); err != nil {
				return nil, err
			}
			cur = map[string]string{}
			curIndent, curLine = ln.indent, ln.num
			rest := strings.TrimSpace(text[1:])
			if rest == "" {
				continue
			}
			if strings.HasPrefix(rest, "{") {
				m, err := parseFlowMap(rest)
				if err != nil {
					return nil, fmt.Errorf("第 %d 行: %w", ln.num, err)
				}
				cur = m
				if err := flush(); err != nil {
					return nil, err
				}
				continue
			}
			k, v, ok := splitKeyValue(rest)
			if !ok {
				return nil, fmt.Errorf("第 %d 行: 列表项应为 key: value", ln.num)
			}
			cur[k] = v
			continue
		}

		if cur == nil {
			return nil, fmt.Errorf("第 %d 行: 列表项之外的内容 %q", ln.num, strings.TrimSpace(text))
		}
		if ln.indent <= curIndent {
			return nil, fmt.Errorf("第 %d 行: 缩进不正确", ln.num)
		}
		k, v, ok := splitKeyValue(text)
		if !ok {
			return nil, fmt.Errorf("第 %d 行: 应为 key: value", ln.num)
		}
		if _, dup := cur[k]; dup {
			return nil, fmt.Errorf("第 %d 行: 字段 %q 重复", ln.num, k)
		}
		cur[k] = v
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return services, nil
}

func parseFlowSequence(val string) ([]Service, error) {
	v := strings.TrimSpace(val)
	if !strings.HasPrefix(v, "[") || !strings.HasSuffix(v, "]") {
		return nil, errors.New("行内 services 列表缺少方括号")
	}
	inner := strings.TrimSpace(v[1 : len(v)-1])
	if inner == "" {
		return nil, nil
	}
	parts, err := splitTopLevel(inner, ',')
	if err != nil {
		return nil, err
	}
	var services []Service
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.HasPrefix(part, "{") {
			return nil, fmt.Errorf("行内列表项必须是 {...} 映射: %q", part)
		}
		m, err := parseFlowMap(part)
		if err != nil {
			return nil, err
		}
		svc, err := buildService(m, 0)
		if err != nil {
			return nil, err
		}
		services = append(services, svc)
	}
	return services, nil
}

func parseFlowMap(val string) (map[string]string, error) {
	v := strings.TrimSpace(val)
	if !strings.HasPrefix(v, "{") || !strings.HasSuffix(v, "}") {
		return nil, errors.New("行内映射缺少花括号")
	}
	inner := strings.TrimSpace(v[1 : len(v)-1])
	m := map[string]string{}
	if inner == "" {
		return m, nil
	}
	parts, err := splitTopLevel(inner, ',')
	if err != nil {
		return nil, err
	}
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, val, ok := splitKeyValue(part)
		if !ok {
			return nil, fmt.Errorf("行内映射项应为 key: value: %q", part)
		}
		if _, dup := m[k]; dup {
			return nil, fmt.Errorf("字段 %q 重复", k)
		}
		m[k] = strings.TrimSpace(val)
	}
	return m, nil
}

// splitKeyValue 在引号/括号之外找到第一个 ':' 并拆分 key/value。
func splitKeyValue(s string) (string, string, bool) {
	idx, err := findTopLevel(s, ':')
	if err != nil || idx < 0 {
		return "", "", false
	}
	key := strings.TrimSpace(s[:idx])
	if key == "" {
		return "", "", false
	}
	return key, strings.TrimSpace(s[idx+1:]), true
}

// splitTopLevel 按分隔符拆分，忽略引号内与 []/{} 内的分隔符。
func splitTopLevel(s string, sep byte) ([]string, error) {
	var parts []string
	start := 0
	depth := 0
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '[' || c == '{':
			depth++
		case c == ']' || c == '}':
			depth--
			if depth < 0 {
				return nil, errors.New("括号不匹配")
			}
		case c == sep && depth == 0:
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	if quote != 0 {
		return nil, errors.New("引号未闭合")
	}
	if depth != 0 {
		return nil, errors.New("括号不匹配")
	}
	parts = append(parts, s[start:])
	return parts, nil
}

func findTopLevel(s string, target byte) (int, error) {
	depth := 0
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '[' || c == '{':
			depth++
		case c == ']' || c == '}':
			depth--
			if depth < 0 {
				return -1, errors.New("括号不匹配")
			}
		case c == target && depth == 0:
			return i, nil
		}
	}
	return -1, nil
}

func buildService(m map[string]string, line int) (Service, error) {
	where := func(field string) string {
		if line > 0 {
			return fmt.Sprintf("第 %d 行字段 %s", line, field)
		}
		return "字段 " + field
	}
	var svc Service
	for k, v := range m {
		val, err := unquoteScalar(v)
		if err != nil {
			return Service{}, fmt.Errorf("%s: %w", where(k), err)
		}
		switch strings.ToLower(k) {
		case "name":
			svc.Name = strings.TrimSpace(val)
		case "base_url", "baseurl", "base-url":
			svc.BaseURL = strings.TrimSpace(val)
		case "health":
			svc.Health = strings.TrimSpace(val)
		case "metrics":
			svc.Metrics = strings.TrimSpace(val)
		case "trace", "traces":
			svc.Trace = strings.TrimSpace(val)
		}
	}
	if svc.Name == "" {
		return Service{}, fmt.Errorf("%s: name 不能为空", where("name"))
	}
	if !namePattern.MatchString(svc.Name) {
		return Service{}, fmt.Errorf("name %q 不合法（允许字母数字开头，后接 [A-Za-z0-9._-]）", svc.Name)
	}
	if svc.BaseURL == "" {
		return Service{}, fmt.Errorf("服务 %q: base_url 不能为空", svc.Name)
	}
	u, err := url.Parse(svc.BaseURL)
	if err != nil {
		return Service{}, fmt.Errorf("服务 %q: base_url 非法: %w", svc.Name, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return Service{}, fmt.Errorf("服务 %q: base_url 仅支持 http/https，得到 %q", svc.Name, u.Scheme)
	}
	if u.Host == "" {
		return Service{}, fmt.Errorf("服务 %q: base_url 缺少主机名", svc.Name)
	}
	if svc.Health == "" {
		svc.Health = "/healthz"
	}
	return svc, nil
}

func unquoteScalar(s string) (string, error) {
	s = strings.TrimSpace(s)
	if len(s) < 2 {
		return s, nil
	}
	switch s[0] {
	case '"':
		if s[len(s)-1] != '"' {
			return "", errors.New("双引号未闭合")
		}
		v, err := strconv.Unquote(s)
		if err != nil {
			return "", fmt.Errorf("双引号字符串非法: %w", err)
		}
		return v, nil
	case '\'':
		if s[len(s)-1] != '\'' {
			return "", errors.New("单引号未闭合")
		}
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'"), nil
	default:
		return s, nil
	}
}
