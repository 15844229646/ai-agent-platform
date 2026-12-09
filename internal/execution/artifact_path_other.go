//go:build !windows

package execution

import (
	"os"
	"path/filepath"
)

// resolveOpenedPath 返回已打开文件的真实路径（解析 symlink）。
func resolveOpenedPath(file *os.File) (string, error) {
	return filepath.EvalSymlinks(file.Name())
}
