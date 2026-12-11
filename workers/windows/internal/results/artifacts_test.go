package results

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	// DataDir 必须与 ProjectRoot 非交叉（构造期拒绝，见 TestArtifactPolicyRejectsDataDirCrossing）；
	// 此处用独立 DataDir，worker-data/state.json 的拒绝由敏感名/约定覆盖在交叉测试中验证。
	policy, err := NewArtifactPolicy(root, t.TempDir(), 0)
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

// P3-13: 真实 NTFS Junction 指向 ProjectRoot 外部时必须拒绝（非 os.Symlink 冒充）。
func TestArtifactPolicyRejectsNTFSJunctionEscape(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("NTFS Junction is Windows-only")
	}
	root := t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, outside, "secret.txt", "outside content")
	writeTestFile(t, root, "src/code.go", "package x")
	junctionPath := filepath.Join(root, "junction")
	command := exec.Command("cmd", "/c", "mklink", "/J", junctionPath, outside)
	if output, err := command.CombinedOutput(); err != nil {
		t.Skipf("cannot create NTFS junction (SKIP, not PASS): %v (%s)", err, strings.TrimSpace(string(output)))
	}
	// 证据：mklink 成功且 junction 可读回重定向目标（Windows Junction 在 Go 中未必置 ModeSymlink）。
	if target, err := os.Readlink(junctionPath); err != nil || target == "" {
		t.Fatalf("readlink junction target = %q err=%v, want non-empty junction target", target, err)
	}
	policy, err := NewArtifactPolicy(root, "", 0)
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}
	if _, err := policy.CollectFile("test_result", "junction/secret.txt", nil); !errors.Is(err, ErrArtifactRejected) && !errors.Is(err, ErrArtifactChanged) {
		t.Fatalf("NTFS junction escape was not rejected: %v", err)
	}
	if _, err := policy.CollectFile("test_result", "src/code.go", nil); err != nil {
		t.Fatalf("real file inside project must still collect: %v", err)
	}
}

// P3-13: 目录 symlink 逃逸（与 Junction 分开命名，继续保留的独立证据）。
func TestArtifactPolicyRejectsDirSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, outside, "secret.txt", "outside content")
	junctionPath := filepath.Join(root, "dirlink")
	if err := os.Symlink(outside, junctionPath); err != nil {
		t.Skipf("directory symlink not available: %v", err)
	}
	policy, err := NewArtifactPolicy(root, "", 0)
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}
	if _, err := policy.CollectFile("test_result", "dirlink/secret.txt", nil); !errors.Is(err, ErrArtifactRejected) && !errors.Is(err, ErrArtifactChanged) {
		t.Fatalf("directory symlink escape was not rejected: %v", err)
	}
}

// P3-13: DataDir 与 ProjectRoot 双向交叉必须在构造阶段拒绝（逐文件检查保留作纵深防御）。
func TestArtifactPolicyRejectsDataDirCrossing(t *testing.T) {
	// 方向 A：DataDir 在 ProjectRoot 内。
	rootA := t.TempDir()
	dataDirA := filepath.Join(rootA, "worker-data")
	writeTestFile(t, rootA, "worker-data/state.json", "{}")
	writeTestFile(t, rootA, "src/code.go", "package x")
	if _, err := NewArtifactPolicy(rootA, dataDirA, 0); !errors.Is(err, ErrArtifactRejected) {
		t.Fatalf("direction A (DataDir inside ProjectRoot) must fail at construction: %v", err)
	}
	// 方向 B：ProjectRoot 在 DataDir 内。
	baseB := t.TempDir()
	dataDirB := filepath.Join(baseB, "data")
	rootB := filepath.Join(dataDirB, "project")
	writeTestFile(t, baseB, "data/project/src/code.go", "package x")
	writeTestFile(t, baseB, "data/secret.json", "{}")
	if _, err := NewArtifactPolicy(rootB, dataDirB, 0); !errors.Is(err, ErrArtifactRejected) {
		t.Fatalf("direction B (ProjectRoot inside DataDir) must fail at construction: %v", err)
	}
	// 两者相同也必须拒绝。
	if _, err := NewArtifactPolicy(rootA, rootA, 0); !errors.Is(err, ErrArtifactRejected) {
		t.Fatalf("identical DataDir/ProjectRoot must fail at construction: %v", err)
	}
	// 非交叉正常路径仍可构造与采集。
	rootOK := t.TempDir()
	dataOK := t.TempDir()
	writeTestFile(t, rootOK, "src/code.go", "package x")
	policyOK, err := NewArtifactPolicy(rootOK, dataOK, 0)
	if err != nil {
		t.Fatalf("non-overlapping policy must construct: %v", err)
	}
	if _, err := policyOK.CollectFile("test_result", "src/code.go", nil); err != nil {
		t.Fatalf("non-overlapping project file must collect: %v", err)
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
