package security

import (
	"strings"
	"testing"
)

func TestGenerateTokenHasPrefixAndEntropy(t *testing.T) {
	first, err := GenerateToken(AgentTokenPrefix)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	if !strings.HasPrefix(first, AgentTokenPrefix) {
		t.Fatalf("expected prefix %s, got %s", AgentTokenPrefix, first)
	}
	if len(first) < len(AgentTokenPrefix)+32 {
		t.Fatalf("token too short: %d chars", len(first))
	}

	second, err := GenerateToken(AgentTokenPrefix)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	if first == second {
		t.Fatal("two generated tokens must differ")
	}
}

func TestHashAndVerifyToken(t *testing.T) {
	token, err := GenerateToken(AgentTokenPrefix)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}

	tokenHash := HashToken(token)
	if tokenHash == token {
		t.Fatal("hash must not equal plain token")
	}
	if len(tokenHash) != 64 {
		t.Fatalf("sha256 hex should be 64 chars, got %d", len(tokenHash))
	}
	if !VerifyToken(token, tokenHash) {
		t.Fatal("expected verification to succeed")
	}
	if VerifyToken(token+"x", tokenHash) {
		t.Fatal("expected verification to fail for wrong token")
	}
	if VerifyToken(token, tokenHash[:32]) {
		t.Fatal("expected verification to fail for truncated hash")
	}
}

func TestExtractBearerToken(t *testing.T) {
	validCases := map[string]string{
		"Bearer agent_abc123": "agent_abc123",
		"bearer agent_abc123": "agent_abc123",
		"Bearer  agent_abc":   "agent_abc",
	}
	for header, expected := range validCases {
		actual, err := ExtractBearerToken(header)
		if err != nil {
			t.Errorf("ExtractBearerToken(%q) error: %v", header, err)
			continue
		}
		if actual != expected {
			t.Errorf("ExtractBearerToken(%q) = %q, want %q", header, actual, expected)
		}
	}

	invalidHeaders := []string{"", "Basic abc", "Bearer ", "Bearer"}
	for _, header := range invalidHeaders {
		if _, err := ExtractBearerToken(header); err == nil {
			t.Errorf("expected error for header %q", header)
		}
	}
}

func TestRedact(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		contains string
		excludes string
	}{
		{
			name:     "openai key",
			input:    "using sk-abcdefghijklmnopqrstuvwxyz123456 for auth",
			contains: "sk-***",
			excludes: "abcdefghijklmnop",
		},
		{
			name:     "bearer header",
			input:    "Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.abc.def",
			contains: "Bearer ***",
			excludes: "eyJhbGciOiJIUzI1NiJ9",
		},
		{
			name:     "api key assignment",
			input:    `api_key="abcdef12345678"`,
			contains: "***",
			excludes: "abcdef12345678",
		},
		{
			name:     "agent token",
			input:    "registered with agent_Xk9mN2pQ7rS4tU6v",
			contains: "agent_***",
			excludes: "Xk9mN2pQ7rS4tU6v",
		},
		{
			name:     "claim token",
			input:    "claim ct_9f8e7d6c5b4a3210",
			contains: "ct_***",
			excludes: "9f8e7d6c5b4a3210",
		},
		{
			name:     "enrollment token",
			input:    "enroll enr_AbCdEf1234567890",
			contains: "enr_***",
			excludes: "AbCdEf1234567890",
		},
		{
			name:     "mcp token",
			input:    "mcp mcp_ZyXwVu9876543210",
			contains: "mcp_***",
			excludes: "ZyXwVu9876543210",
		},
		{
			name:     "env line",
			input:    "DEEPSEEK_API_KEY=superhiddenvalue123",
			contains: "***",
			excludes: "superhiddenvalue123",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			result := Redact(testCase.input)
			if !strings.Contains(result, testCase.contains) {
				t.Errorf("expected result to contain %q, got %q", testCase.contains, result)
			}
			if strings.Contains(result, testCase.excludes) {
				t.Errorf("expected result to exclude %q, got %q", testCase.excludes, result)
			}
		})
	}
}

func TestRedactKeepsNormalContent(t *testing.T) {
	inputs := []string{
		"tool: read src/main.go",
		"ok  github.com/acmpjob/platform  0.021s",
		"diff --git a/README.md b/README.md",
		"",
	}
	for _, input := range inputs {
		if actual := Redact(input); actual != input {
			t.Errorf("Redact(%q) modified normal content to %q", input, actual)
		}
	}
}
