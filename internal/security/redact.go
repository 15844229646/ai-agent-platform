// Package security 的日志脱敏。规则见 docs/security-design.md 第 6 节。
//
// 脱敏是尽力而为：正则永远有漏。真正的保护是不让密钥进入上下文。
package security

import (
	"regexp"
)

var redactPatterns = []struct {
	name        string
	pattern     *regexp.Regexp
	replacement string
}{
	{
		name:        "openai_style_key",
		pattern:     regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{16,}\b`),
		replacement: "sk-***",
	},
	{
		name:        "bearer_header",
		pattern:     regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9\-._~+/]+=*`),
		replacement: "Bearer ***",
	},
	{
		name:        "api_key_assignment",
		pattern:     regexp.MustCompile(`(?i)\b(api[_-]?key|apikey|access[_-]?token|secret[_-]?key)\b\s*[:=]\s*["']?[A-Za-z0-9\-._~+/]{8,}["']?`),
		replacement: "$1=***",
	},
	{
		name:        "agent_token",
		pattern:     regexp.MustCompile(`\bagent_[A-Za-z0-9_\-]{8,}\b`),
		replacement: "agent_***",
	},
	{
		name:        "claim_token",
		pattern:     regexp.MustCompile(`\bct_[A-Za-z0-9_\-]{8,}\b`),
		replacement: "ct_***",
	},
	{
		name:        "enrollment_token",
		pattern:     regexp.MustCompile(`\benr_[A-Za-z0-9_\-]{8,}\b`),
		replacement: "enr_***",
	},
	{
		name:        "mcp_token",
		pattern:     regexp.MustCompile(`\bmcp_[A-Za-z0-9_\-]{8,}\b`),
		replacement: "mcp_***",
	},
	{
		name:        "env_file_value",
		pattern:     regexp.MustCompile(`(?m)^\s*([A-Z][A-Z0-9_]{2,})\s*=\s*(\S{12,})\s*$`),
		replacement: "$1=***",
	},
}

// Redact 对单行文本套用全部脱敏规则。
func Redact(content string) string {
	if content == "" {
		return content
	}
	result := content
	for _, rule := range redactPatterns {
		result = rule.pattern.ReplaceAllString(result, rule.replacement)
	}
	return result
}

// RedactLines 批量脱敏，用于一次上报多行日志。
func RedactLines(lines []string) []string {
	redacted := make([]string, len(lines))
	for index, line := range lines {
		redacted[index] = Redact(line)
	}
	return redacted
}
