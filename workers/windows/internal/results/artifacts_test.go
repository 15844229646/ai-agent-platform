package results

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestFile(t *testing.T, root, relative, content string) string {
	t.Helper()
	fullPath := filepath.Join(root, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
		t.Fatalf("create directory: %v", err)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	return fullPath
}

func TestArtifactPolicyCollectsFileInsideProject(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "reports/test.txt", "hello artifact")
	policy, err := NewArtifactPolicy(root, "", 0)
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}

	artifact, err := policy.CollectFile("test_result", "reports/test.txt",
		map[string]any{"suite": "unit"})
	if err != nil {
		t.Fatalf("collect file: %v", err)
	}
	expected := sha256.Sum256([]byte("hello artifact"))
	if artifact.SHA256 != hex.EncodeToString(expected[:]) {
		t.Fatalf("unexpected sha256: %s", artifact.SHA256)
	}
	if artifact.SizeBytes != int64(len("hello artifact")) {
		t.Fatalf("unexpected size: %d", artifact.SizeBytes)
	}
	if !strings.Contains(artifact.MetadataJSON, "\"suite\":\"unit\"") {
		t.Fatalf("metadata was not preserved: %s", artifact.MetadataJSON)
	}
	if !strings.Contains(artifact.MetadataJSON, "source_path") {
		t.Fatalf("metadata is missing source path: %s", artifact.MetadataJSON)
	}
	if filepath.IsAbs(artifact.SourcePath) {
		t.Fatalf("source path should stay relative, got %s", artifact.SourcePath)
	}
}

func TestArtifactPolicyRejectsEscapesAndSecrets(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "src/main.go", "package main")
	writeTestFile(t, root, ".git/config", "[core]")
	writeTestFile(t, root, ".env", "SECRET=value")
	writeTestFile(t, root, "deploy/server.pem", "key")
	outside := t.TempDir()
	writeTestFile(t, outside, "outside.txt", "outside")
	writeTestFile(t, root, "worker-data/state.json", "{}")

	policy, err := NewArtifactPolicy(root, filepath.Join(root, "worker-data"), 0)
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}
	cases := []string{
		filepath.Join(root, "src", "main.go"),
		"../outside.txt",
		filepath.Join("..", "outside.txt"),
		".git/config",
		".env",
		"deploy/server.pem",
		"worker-data/state.json",
	}
	for _, relativePath := range cases {
		if _, err := policy.CollectFile("test_result", relativePath, nil); !errors.Is(err, ErrArtifactRejected) {
			t.Fatalf("%q was not rejected: %v", relativePath, err)
		}
	}
}

func TestArtifactPolicyRejectsSymlinkedFile(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	targetPath := writeTestFile(t, outside, "secret.txt", "outside content")
	linkPath := filepath.Join(root, "link.txt")
	if err := os.Symlink(targetPath, linkPath); err != nil {
		t.Skipf("symlinks are not available: %v", err)
	}

	policy, err := NewArtifactPolicy(root, "", 0)
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}
	if _, err := policy.CollectFile("test_result", "link.txt", nil); !errors.Is(err, ErrArtifactRejected) {
		t.Fatalf("symlink escape was not rejected: %v", err)
	}
}

// P3-13: Windows Junction/Reparse 目录下的文件必须被拒绝（真实路径逃逸或非普通文件组件）。
func TestArtifactPolicyRejectsJunctionEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, outside, "secret.txt", "outside content")
	junctionPath := filepath.Join(root, "junction")
	if err := os.Mkdir(junctionPath, 0o700); err != nil {
		t.Fatalf("mkdir junction placeholder: %v", err)
	}
	if err := os.RemoveAll(junctionPath); err != nil {
		t.Fatalf("remove placeholder: %v", err)
	}
	linked := false
	for _, cmdName := range []string{"mklink"} {
		_ = cmdName
		break
	}
	// 使用 os.Symlink 创建目录链接；Windows 上目录 symlink 同样是 reparse point，
	// ResolveRealPath 应解析到 outside 并按逃逸拒绝。无权限时跳过（环境限制，非 PASS）。
	if err := os.Symlink(outside, junctionPath); err != nil {
		t.Skipf("directory symlink/junction not available: %v", err)
	}
	linked = true
	_ = linked
	policy, err := NewArtifactPolicy(root, "", 0)
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}
	if _, err := policy.CollectFile("test_result", "junction/secret.txt", nil); !errors.Is(err, ErrArtifactRejected) && !errors.Is(err, ErrArtifactChanged) {
		t.Fatalf("junction escape was not rejected: %v", err)
	}
}

// P3-13: DataDir 与 ProjectRoot 交叉时，DataDir 内文件不可读（已有覆盖点上显式交叉断言）。
func TestArtifactPolicyRejectsDataDirCrossing(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "worker-data")
	writeTestFile(t, root, "worker-data/state.json", "{}")
	writeTestFile(t, root, "src/code.go", "package x")
	policy, err := NewArtifactPolicy(root, dataDir, 0)
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}
	if _, err := policy.CollectFile("test_result", "worker-data/state.json", nil); !errors.Is(err, ErrArtifactRejected) {
		t.Fatalf("data-dir file was not rejected: %v", err)
	}
	if _, err := policy.CollectFile("test_result", "src/code.go", nil); err != nil {
		t.Fatalf("project file must still collect: %v", err)
	}
}

func TestArtifactPolicyRejectsOversizedFile(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "big.bin", strings.Repeat("x", 1024))
	policy, err := NewArtifactPolicy(root, "", 128)
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}
	if _, err := policy.CollectFile("test_result", "big.bin", nil); !errors.Is(err, ErrArtifactRejected) {
		t.Fatalf("oversized file was not rejected: %v", err)
	}
}

func TestArtifactPolicyCollectBytesValidatesType(t *testing.T) {
	root := t.TempDir()
	policy, err := NewArtifactPolicy(root, "", 0)
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}
	if _, err := policy.CollectBytes("unknown_type", "x", []byte("x"), nil); !errors.Is(err, ErrArtifactRejected) {
		t.Fatalf("unknown artifact type was not rejected: %v", err)
	}
	artifact, err := policy.CollectBytes("final_report", "summary.json", []byte("{}"), nil)
	if err != nil {
		t.Fatalf("collect bytes: %v", err)
	}
	if len(artifact.ArtifactID) != 36 {
		t.Fatalf("artifact id is not a canonical UUID: %s", artifact.ArtifactID)
	}
}

func TestArtifactPolicyRejectsOversizedMetadata(t *testing.T) {
	root := t.TempDir()
	policy, err := NewArtifactPolicy(root, "", 0)
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}
	_, err = policy.CollectBytes("final_report", "summary.json", []byte("{}"),
		map[string]any{"blob": strings.Repeat("x", MaxArtifactMetadataBytes)})
	if !errors.Is(err, ErrArtifactRejected) {
		t.Fatalf("oversized metadata was not rejected: %v", err)
	}
}
