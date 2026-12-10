//go:build !windows

package credentials

import (
	"os"
)

// systemProtector 在非 Windows 平台明确拒绝安全存储，避免退化成明文。
type systemProtector struct{}

func (systemProtector) Protect([]byte) ([]byte, error) {
	return nil, ErrProtectionUnsupported
}

func (systemProtector) Unprotect([]byte) ([]byte, error) {
	return nil, ErrProtectionUnsupported
}

func restrictFile(path string) error {
	return os.Chmod(path, 0o600)
}

func atomicReplace(sourcePath, targetPath string) error {
	return os.Rename(sourcePath, targetPath)
}
