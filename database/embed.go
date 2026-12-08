// Package migrations 把 SQL 迁移文件编译进二进制。
//
// 迁移文件的唯一权威位置是仓库根的 database/migrations/。
// 需要单独建这个包：Go 的 //go:embed 指令不能引用父目录，
// 而 internal/database 无法直接 embed 仓库根的 database/migrations。
package migrations

import (
	"embed"
	"io/fs"
)

//go:embed all:migrations
var embeddedFS embed.FS

// FS 返回以 migrations 目录为根的只读文件系统。
// Goose 只会在根目录下 glob "*.sql"，所以必须去掉 migrations/ 前缀。
func FS() (fs.FS, error) {
	return fs.Sub(embeddedFS, "migrations")
}
