//go:build windows

package execution

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// FILE_NAME_NORMALIZED | VOLUME_NAME_DOS = 0；x/sys/windows 未导出这两个常量。
const fileNameNormalizedVolumeDos = 0

// resolveOpenedPath 返回已打开句柄的真实路径（含 junction / symlink 解析）。
//
// 不能只用 filepath.EvalSymlinks：Windows junction 在该实现下可能保持链接路径，
// 导致「根内路径指向根外目录」逃逸。GetFinalPathNameByHandle 由内核解析 reparse point。
func resolveOpenedPath(file *os.File) (string, error) {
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
