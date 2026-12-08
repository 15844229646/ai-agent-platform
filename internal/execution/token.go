package execution

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
)

// ClaimTokenPrefix 让凭据在日志里一眼可辨，也便于脱敏规则匹配。
const ClaimTokenPrefix = "ct_"

// generateClaimToken 生成 claim token 明文（32 字节熵，base64url 无填充）。
//
// 明文只在 Claim 响应里返回一次，数据库只存 SHA-256。
func generateClaimToken() (string, error) {
	randomBytes := make([]byte, 32)
	if _, err := rand.Read(randomBytes); err != nil {
		return "", fmt.Errorf("read random bytes for claim token: %w", err)
	}
	return ClaimTokenPrefix + base64.RawURLEncoding.EncodeToString(randomBytes), nil
}

// hashClaimToken 计算 SHA-256 十六进制摘要。
//
// 这个值是「可比较的凭据」：知道它无法反推明文，
// 但持有明文的 Worker 可以用它参与 WHERE 条件做原子校验。
func hashClaimToken(plainToken string) string {
	digest := sha256.Sum256([]byte(plainToken))
	return hex.EncodeToString(digest[:])
}

// HashClaimToken 导出版本，供 HTTP 层在收到上报时计算哈希。
func HashClaimToken(plainToken string) string {
	return hashClaimToken(plainToken)
}
