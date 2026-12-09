//go:build !windows

package security

import (
	"os"
	"path/filepath"
)

// ResolveRealFile 返回已打开文件的真实物理路径（解析 symlink）。
func ResolveRealFile(file *os.File) (string, error) {
	return filepath.EvalSymlinks(file.Name())
}

// ResolveRealPath 返回已存在路径的真实物理路径（解析 symlink）。
//
// 路径不存在、无权限或无法解析时返回错误；调用方必须拒绝启动或拒绝操作，
// 不允许降级成词法判断。
func ResolveRealPath(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}
