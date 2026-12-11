package results

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/acmpjob/ai-agent-platform/internal/security"
)

const (
	// MaxArtifactFileBytes 与 Hub 单文件上限一致。
	MaxArtifactFileBytes = 16 << 20
	// MaxArtifactMetadataBytes 与 Hub metadata 上限一致。
	MaxArtifactMetadataBytes = 16 << 10
)

var (
	// ErrArtifactRejected 表示路径或文件不满足安全策略。
	ErrArtifactRejected = errors.New("artifact is rejected by policy")
	// ErrArtifactChanged 表示文件在采集期间被替换或改写。
	ErrArtifactChanged = errors.New("artifact changed while being read")
)

var allowedArtifactTypes = map[string]struct{}{
	"git_diff":           {},
	"changed_files":      {},
	"test_result":        {},
	"final_report":       {},
	"git_status":         {},
	"head_commit":        {},
	"cancelled_snapshot": {},
}

// CollectedArtifact 是已在本地完成校验与哈希计算的产物。
type CollectedArtifact struct {
	ArtifactID   string
	ArtifactType string
	Content      []byte
	SHA256       string
	SizeBytes    int64
	MetadataJSON string
	SourcePath   string
}

// ArtifactPolicy 决定哪些文件允许被读取为产物。
type ArtifactPolicy struct {
	projectRoot  string
	dataDir      string
	maxFileBytes int64
	now          func() time.Time
}

// NewArtifactPolicy 解析项目根与 DataDir 的真实路径。
func NewArtifactPolicy(projectRoot, dataDir string, maxFileBytes int64) (*ArtifactPolicy, error) {
	resolvedRoot, err := security.ResolveRealPath(projectRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve project root: %w", err)
	}
	resolvedDataDir := ""
	if strings.TrimSpace(dataDir) != "" {
		resolvedDataDir, err = security.ResolveRealPath(dataDir)
		if err != nil {
			return nil, fmt.Errorf("resolve worker data directory: %w", err)
		}
		// 构造期双向拒绝交叉：DataDir 在 ProjectRoot 内、ProjectRoot 在 DataDir 内或两者相同，
		// 都在启动期 Fail-Closed，而不是逐文件延迟才暴露；逐文件检查保留作纵深防御。
		// TOCTOU 残余风险：ResolveRealPath 与后续 Open 之间父目录被替换的窗口只能缩小，
		// SameFile + 读后复检不能宣称彻底消除，见 CollectFile 注释。
		if security.PathWithinRoot(resolvedRoot, resolvedDataDir) ||
			security.PathWithinRoot(resolvedDataDir, resolvedRoot) {
			return nil, fmt.Errorf("%w: worker data directory %s overlaps project root %s",
				ErrArtifactRejected, resolvedDataDir, resolvedRoot)
		}
	}
	if maxFileBytes <= 0 || maxFileBytes > MaxArtifactFileBytes {
		maxFileBytes = MaxArtifactFileBytes
	}
	return &ArtifactPolicy{
		projectRoot:  resolvedRoot,
		dataDir:      resolvedDataDir,
		maxFileBytes: maxFileBytes,
		now:          time.Now,
	}, nil
}

// CollectFile 读取项目内一个显式登记的文件。
//
// 拒绝：绝对路径、..、.git 内部、凭据文件、symlink / junction、DataDir 内文件、
// 超过单文件上限、采集期间被替换的文件。
func (policy *ArtifactPolicy) CollectFile(
	artifactType, relativePath string, metadata map[string]any,
) (*CollectedArtifact, error) {
	if _, ok := allowedArtifactTypes[artifactType]; !ok {
		return nil, fmt.Errorf("%w: unknown artifact type %q", ErrArtifactRejected, artifactType)
	}
	cleaned, err := policy.validateRelativePath(relativePath)
	if err != nil {
		return nil, err
	}
	fullPath := filepath.Join(policy.projectRoot, filepath.FromSlash(cleaned))

	beforeInfo, err := os.Lstat(fullPath)
	if err != nil {
		return nil, fmt.Errorf("%w: stat file: %v", ErrArtifactRejected, err)
	}
	if beforeInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: symbolic links are not allowed", ErrArtifactRejected)
	}
	if !beforeInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: not a regular file", ErrArtifactRejected)
	}
	if beforeInfo.Size() > policy.maxFileBytes {
		return nil, fmt.Errorf("%w: file exceeds %d bytes",
			ErrArtifactRejected, policy.maxFileBytes)
	}
	resolvedPath, err := security.ResolveRealPath(fullPath)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve file: %v", ErrArtifactRejected, err)
	}
	if !security.PathWithinRoot(policy.projectRoot, resolvedPath) {
		return nil, fmt.Errorf("%w: file escapes project root", ErrArtifactRejected)
	}
	if policy.dataDir != "" &&
		(security.PathWithinRoot(policy.dataDir, resolvedPath) ||
			security.PathWithinRoot(resolvedPath, policy.dataDir)) {
		return nil, fmt.Errorf("%w: worker data directory is not readable", ErrArtifactRejected)
	}
	if err := rejectSensitiveName(cleaned); err != nil {
		return nil, err
	}

	file, err := os.Open(fullPath)
	if err != nil {
		return nil, fmt.Errorf("%w: open file: %v", ErrArtifactRejected, err)
	}
	defer file.Close()
	handleInfo, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("%w: stat open file: %v", ErrArtifactRejected, err)
	}
	if !os.SameFile(beforeInfo, handleInfo) {
		return nil, ErrArtifactChanged
	}

	content, err := io.ReadAll(io.LimitReader(file, policy.maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read file: %v", ErrArtifactRejected, err)
	}
	if int64(len(content)) > policy.maxFileBytes {
		return nil, fmt.Errorf("%w: file exceeds %d bytes",
			ErrArtifactRejected, policy.maxFileBytes)
	}
	afterInfo, err := os.Stat(fullPath)
	if err != nil || !os.SameFile(handleInfo, afterInfo) ||
		afterInfo.Size() != handleInfo.Size() || !afterInfo.ModTime().Equal(handleInfo.ModTime()) {
		return nil, ErrArtifactChanged
	}
	return policy.build(artifactType, cleaned, content, metadata)
}

// CollectBytes 把内存中已经生成的内容（Git diff、摘要等）封装为产物。
func (policy *ArtifactPolicy) CollectBytes(
	artifactType, sourceName string, content []byte, metadata map[string]any,
) (*CollectedArtifact, error) {
	if _, ok := allowedArtifactTypes[artifactType]; !ok {
		return nil, fmt.Errorf("%w: unknown artifact type %q", ErrArtifactRejected, artifactType)
	}
	if int64(len(content)) > policy.maxFileBytes {
		return nil, fmt.Errorf("%w: content exceeds %d bytes",
			ErrArtifactRejected, policy.maxFileBytes)
	}
	return policy.build(artifactType, sourceName, content, metadata)
}

func (policy *ArtifactPolicy) build(
	artifactType, sourcePath string, content []byte, metadata map[string]any,
) (*CollectedArtifact, error) {
	artifactID, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("generate artifact id: %w", err)
	}
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata["source_path"] = sourcePath
	metadata["collected_at"] = policy.now().UTC().Format("2006-01-02T15:04:05.000Z07:00")
	encodedMetadata, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("encode artifact metadata: %w", err)
	}
	if len(encodedMetadata) > MaxArtifactMetadataBytes {
		return nil, fmt.Errorf("%w: metadata exceeds %d bytes",
			ErrArtifactRejected, MaxArtifactMetadataBytes)
	}
	sum := sha256.Sum256(content)
	return &CollectedArtifact{
		ArtifactID:   artifactID.String(),
		ArtifactType: artifactType,
		Content:      content,
		SHA256:       hex.EncodeToString(sum[:]),
		SizeBytes:    int64(len(content)),
		MetadataJSON: string(encodedMetadata),
		SourcePath:   sourcePath,
	}, nil
}

func (policy *ArtifactPolicy) validateRelativePath(relativePath string) (string, error) {
	trimmed := strings.TrimSpace(relativePath)
	if trimmed == "" {
		return "", fmt.Errorf("%w: path must not be empty", ErrArtifactRejected)
	}
	if filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("%w: absolute paths are not allowed", ErrArtifactRejected)
	}
	cleaned := filepath.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: path escapes project root", ErrArtifactRejected)
	}
	for _, component := range strings.Split(filepath.ToSlash(cleaned), "/") {
		if component == "" || component == "." || component == ".." {
			return "", fmt.Errorf("%w: invalid path component", ErrArtifactRejected)
		}
		if strings.EqualFold(component, ".git") {
			return "", fmt.Errorf("%w: .git internals are not allowed", ErrArtifactRejected)
		}
	}
	return filepath.ToSlash(cleaned), nil
}

func rejectSensitiveName(path string) error {
	base := strings.ToLower(filepath.Base(path))
	if base == ".env" || strings.HasPrefix(base, ".env.") ||
		base == ".npmrc" || base == ".netrc" || base == "credentials" ||
		base == "id_rsa" || base == "id_dsa" || base == "id_ed25519" ||
		strings.HasPrefix(base, "id_rsa.") || strings.HasPrefix(base, "id_ed25519.") ||
		strings.HasSuffix(base, ".pem") || strings.HasSuffix(base, ".key") ||
		strings.HasSuffix(base, ".pfx") || strings.HasSuffix(base, ".p12") ||
		strings.HasSuffix(base, ".keystore") || strings.HasSuffix(base, ".jks") ||
		strings.HasSuffix(base, ".kdbx") {
		return fmt.Errorf("%w: sensitive file %q", ErrArtifactRejected, base)
	}
	return nil
}
