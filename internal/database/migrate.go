package database

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/pressly/goose/v3"

	"github.com/acmpjob/ai-agent-platform/database"
)

// MigrationResult 描述一次迁移执行的结果。
type MigrationResult struct {
	Version     int64
	Applied     int
	WasMigrated bool
}

// newProvider 构造 Goose provider。迁移文件来自编译进二进制的 embed.FS。
func newProvider(db *sql.DB) (*goose.Provider, error) {
	migrationFS, err := migrations.FS()
	if err != nil {
		return nil, fmt.Errorf("open embedded migrations: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, db, migrationFS)
	if err != nil {
		return nil, fmt.Errorf("create migration provider: %w", err)
	}
	return provider, nil
}

// Migrate 执行所有未应用的迁移。
//
// 迁移文件编译进二进制，Hub 拷到别的机器也能自举建库。
// Goose 在事务内执行单个迁移，失败整体回滚。
func Migrate(db *sql.DB) (MigrationResult, error) {
	provider, err := newProvider(db)
	if err != nil {
		return MigrationResult{}, err
	}

	beforeVersion, err := provider.GetDBVersion(context.Background())
	if err != nil {
		return MigrationResult{}, fmt.Errorf("read current migration version: %w", err)
	}

	results, err := provider.Up(context.Background())
	if err != nil {
		return MigrationResult{}, fmt.Errorf("apply migrations: %w", err)
	}

	afterVersion, err := provider.GetDBVersion(context.Background())
	if err != nil {
		return MigrationResult{}, fmt.Errorf("read migration version after apply: %w", err)
	}

	return MigrationResult{
		Version:     afterVersion,
		Applied:     len(results),
		WasMigrated: beforeVersion != afterVersion,
	}, nil
}

// CurrentVersion 返回数据库当前迁移版本，用于启动日志与 /system/info。
func CurrentVersion(db *sql.DB) (int64, error) {
	provider, err := newProvider(db)
	if err != nil {
		return 0, err
	}
	version, err := provider.GetDBVersion(context.Background())
	if err != nil {
		return 0, fmt.Errorf("read migration version: %w", err)
	}
	return version, nil
}
