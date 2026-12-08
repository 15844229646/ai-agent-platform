package security

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	// AgentTokenPrefix 便于在日志里一眼认出这是 Agent Token。
	AgentTokenPrefix = "agent_"
	// ClaimTokenPrefix 任务租约凭据前缀。
	ClaimTokenPrefix = "ct_"
)

// GenerateToken 生成带前缀的随机 Token（32 字节熵，base64url 无填充）。
func GenerateToken(prefix string) (string, error) {
	randomBytes := make([]byte, 32)
	if _, err := rand.Read(randomBytes); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(randomBytes), nil
}

// HashToken 计算 Token 的 SHA-256 十六进制摘要。
// Agent Token 只存哈希，数据库泄露不等于身份被盗用（见安全设计 4.1）。
func HashToken(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

// VerifyToken 比较明文 Token 与存储的哈希，使用常量时间比较避免时序侧信道。
func VerifyToken(plainToken, storedHash string) bool {
	computed := HashToken(plainToken)
	if len(computed) != len(storedHash) {
		return false
	}
	var difference byte
	for index := 0; index < len(computed); index++ {
		difference |= computed[index] ^ storedHash[index]
	}
	return difference == 0
}

// ExtractBearerToken 从 Authorization 头里取出 Bearer Token。
func ExtractBearerToken(authorizationHeader string) (string, error) {
	if authorizationHeader == "" {
		return "", errors.New("missing Authorization header")
	}
	const prefix = "Bearer "
	if len(authorizationHeader) <= len(prefix) || !strings.EqualFold(authorizationHeader[:len(prefix)], prefix) {
		return "", errors.New("Authorization header must use Bearer scheme")
	}
	token := strings.TrimSpace(authorizationHeader[len(prefix):])
	if token == "" {
		return "", errors.New("bearer token is empty")
	}
	return token, nil
}
