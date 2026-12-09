//go:build windows

package security

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// FILE_NAME_NORMALIZED | VOLUME_NAME_DOS = 0；x/sys/windows 未导出这两个常量。
const fileNameNormalizedVolumeDos = 0

// ResolveRealFile 返回已打开句柄的真实物理路径（含 junction / symlink 解析）。
//
// 不能只用 filepath.EvalSymlinks：Windows junction 在该实现下可能保持链接路径，
// 导致「根内路径指向根外目录」逃逸。GetFinalPathNameByHandle 由内核解析 reparse point。
func ResolveRealFile(file *os.File) (string, error) {
	handle := windows.Handle(file.Fd())
	buffer := make([]uint16, 512)
	for {
		length, err := windows.GetFinalPathNameByHandle(
			handle, &buffer[0], uint32(len(buffer)), fileNameNormalizedVolumeDos)
		if err != nil {
			return "", err
		}
		if int(length) < len(buffer) {
			break
		}
		buffer = make([]uint16, length+1)
	}
	raw := windows.UTF16ToString(buffer)
	switch {
	case strings.HasPrefix(raw, `\\?\UNC\`):
		raw = `\\` + raw[len(`\\?\UNC\`):]
	case strings.HasPrefix(raw, `\\?\`):
		raw = raw[len(`\\?\`):]
	}
	return filepath.Clean(raw), nil
}

// ResolveRealPath 打开已存在的文件或目录，返回其真实物理路径。
//
// 路径不存在、无权限或无法解析时返回错误；调用方必须拒绝启动或拒绝操作，
// 不允许降级成词法判断。
func ResolveRealPath(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	return ResolveRealFile(file)
}
