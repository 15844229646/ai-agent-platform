// Package credentials 负责 Worker 身份的加密落盘。
//
// 凭据文件只保存最小身份信息与 Worker Token；Token 使用 Windows DPAPI
// （当前用户范围）加密。非 Windows 平台明确拒绝保存，不退化为明文。
package credentials

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	fileMagic = "A2W1"
	// maxCredentialFileBytes 防止损坏文件被整块读入内存。
	maxCredentialFileBytes = 1 << 20
)

var (
	// ErrNotFound 表示凭据文件不存在。
	ErrNotFound = errors.New("worker credentials not found")
	// ErrCorrupt 表示凭据文件损坏、被截断或无法解密。
	ErrCorrupt = errors.New("worker credentials are corrupt")
	// ErrProtectionUnsupported 表示当前平台不支持安全凭据存储。
	ErrProtectionUnsupported = errors.New("secure credential protection is not supported on this platform")
)

// Data 是加密保存的最小身份信息。Token 只在内存与请求头中存在。
type Data struct {
	HubURL     string `json:"hub_url"`
	WorkerID   string `json:"worker_id"`
	WorkerName string `json:"worker_name"`
	Token      string `json:"token"`
}

// Protector 抽象平台加密实现，便于测试文件读写逻辑。
type Protector interface {
	Protect(plain []byte) ([]byte, error)
	Unprotect(cipher []byte) ([]byte, error)
}

// Store 管理一个凭据文件。
// String 避免 %+v 意外打印 Token。
func (data Data) String() string {
	return fmt.Sprintf("Data{HubURL:%s WorkerID:%s WorkerName:%s Token:***}",
		data.HubURL, data.WorkerID, data.WorkerName)
}

type Store struct {
	path      string
	protector Protector
	now       func() time.Time
}

// NewSystemStore 使用当前平台的安全保护实现。
func NewSystemStore(dataDir string) *Store {
	return &Store{
		path:      filepath.Join(dataDir, "worker-credentials.bin"),
		protector: systemProtector{},
		now:       time.Now,
	}
}

// NewStore 允许测试注入 Protector；生产装配使用 NewSystemStore。
func NewStore(path string, protector Protector) *Store {
	return &Store{path: path, protector: protector, now: time.Now}
}

// Path 返回凭据文件路径（仅用于诊断，不包含 Token）。
func (store *Store) Path() string { return store.path }

// Exists 判断凭据文件是否存在。
func (store *Store) Exists() bool {
	_, err := os.Stat(store.path)
	return err == nil
}

// Save 原子写入加密凭据；失败时不留下半成品。
func (store *Store) Save(data Data) error {
	data.HubURL = strings.TrimSpace(data.HubURL)
	data.WorkerID = strings.TrimSpace(data.WorkerID)
	data.WorkerName = strings.TrimSpace(data.WorkerName)
	if data.HubURL == "" || data.WorkerID == "" || data.WorkerName == "" || data.Token == "" {
		return errors.New("credential fields must not be empty")
	}

	plain, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("encode credentials: %w", err)
	}
	cipher, err := store.protector.Protect(plain)
	if err != nil {
		return fmt.Errorf("protect credentials: %w", err)
	}

	directory := filepath.Dir(store.path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("create credential directory: %w", err)
	}
	tempPath := store.path + ".tmp-" + randomSuffix(store.now)
	file, err := os.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create credential temp file: %w", err)
	}

	writeErr := writeAll(file, []byte(fileMagic))
	if writeErr == nil {
		writeErr = writeAll(file, cipher)
	}
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr != nil {
		os.Remove(tempPath)
		return fmt.Errorf("write credentials: %w", writeErr)
	}
	if closeErr != nil {
		os.Remove(tempPath)
		return fmt.Errorf("close credentials: %w", closeErr)
	}
	if err := restrictFile(tempPath); err != nil {
		os.Remove(tempPath)
		return fmt.Errorf("restrict credential permissions: %w", err)
	}
	if err := atomicReplace(tempPath, store.path); err != nil {
		os.Remove(tempPath)
		return fmt.Errorf("replace credentials: %w", err)
	}
	return nil
}

// Load 读取并解密凭据。错误信息不包含 Token。
func (store *Store) Load() (*Data, error) {
	info, err := os.Stat(store.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("stat credentials: %w", err)
	}
	if info.Size() <= int64(len(fileMagic)) || info.Size() > maxCredentialFileBytes {
		return nil, ErrCorrupt
	}
	raw, err := os.ReadFile(store.path)
	if err != nil {
		return nil, fmt.Errorf("read credentials: %w", err)
	}
	if string(raw[:len(fileMagic)]) != fileMagic {
		return nil, ErrCorrupt
	}
	plain, err := store.protector.Unprotect(raw[len(fileMagic):])
	if err != nil {
		return nil, ErrCorrupt
	}
	var data Data
	if err := json.Unmarshal(plain, &data); err != nil {
		return nil, ErrCorrupt
	}
	if data.HubURL == "" || data.WorkerID == "" || data.WorkerName == "" || data.Token == "" {
		return nil, ErrCorrupt
	}
	return &data, nil
}

// Delete 删除凭据（重新配对时由人工显式操作）。
func (store *Store) Delete() error {
	err := os.Remove(store.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func writeAll(file *os.File, content []byte) error {
	for len(content) > 0 {
		written, err := file.Write(content)
		if err != nil {
			return err
		}
		content = content[written:]
	}
	return nil
}

func randomSuffix(now func() time.Time) string {
	return fmt.Sprintf("%d-%d", now().UnixNano(), os.Getpid())
}
