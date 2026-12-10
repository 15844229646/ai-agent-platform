package credentials

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type testProtector struct{}

func (testProtector) Protect(plain []byte) ([]byte, error) {
	// 仅用于测试文件读写逻辑：base64 只是为了验证落盘不含明文，不冒充生产加密。
	encoded := base64.StdEncoding.EncodeToString(plain)
	return []byte("protected:" + encoded), nil
}

func (testProtector) Unprotect(cipher []byte) ([]byte, error) {
	prefix := []byte("protected:")
	if !bytes.HasPrefix(cipher, prefix) {
		return nil, errors.New("bad test cipher")
	}
	return base64.StdEncoding.DecodeString(string(cipher[len(prefix):]))
}

type failingProtector struct{}

func (failingProtector) Protect([]byte) ([]byte, error)   { return nil, errors.New("protect failed") }
func (failingProtector) Unprotect([]byte) ([]byte, error) { return nil, errors.New("unprotect failed") }

func credentialData() Data {
	return Data{
		HubURL:     "http://127.0.0.1:8765",
		WorkerID:   "worker-id-1",
		WorkerName: "worker-test",
		Token:      "agent_secret-token-value",
	}
}

func TestStoreRoundTripAndNoPlaintext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "worker-credentials.bin")
	store := NewStore(path, testProtector{})
	if store.Exists() {
		t.Fatal("store should not exist yet")
	}
	if _, err := store.Load(); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing load = %v", err)
	}
	if err := store.Save(credentialData()); err != nil {
		t.Fatalf("save: %v", err)
	}
	if !store.Exists() {
		t.Fatal("store should exist")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if bytes.Contains(raw, []byte(credentialData().Token)) {
		t.Error("credential file contains plaintext token")
	}
	if !bytes.HasPrefix(raw, []byte(fileMagic)) {
		t.Error("credential file magic missing")
	}

	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if *loaded != credentialData() {
		t.Errorf("loaded = %+v", loaded)
	}

	// 覆盖写不得残留旧内容。
	second := credentialData()
	second.Token = "agent_second-token"
	if err := store.Save(second); err != nil {
		t.Fatalf("second save: %v", err)
	}
	loaded, err = store.Load()
	if err != nil || loaded.Token != second.Token {
		t.Fatalf("second load = %+v / %v", loaded, err)
	}
}

func TestStoreCorruption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker-credentials.bin")
	store := NewStore(path, testProtector{})
	if err := store.Save(credentialData()); err != nil {
		t.Fatalf("save: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	cases := map[string][]byte{
		"truncated":        raw[:len(raw)-1],
		"wrong magic":      append([]byte("XXXX"), raw[4:]...),
		"only magic":       []byte(fileMagic),
		"invalid payload":  append([]byte(fileMagic), []byte("not-json")...),
		"empty file bytes": nil,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, content, 0o600); err != nil {
				t.Fatalf("write corrupt file: %v", err)
			}
			if _, err := store.Load(); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("load corrupt = %v, want ErrCorrupt", err)
			}
		})
	}

	if err := os.WriteFile(path, append([]byte(fileMagic), []byte("{}")...), 0o600); err != nil {
		t.Fatalf("write empty json: %v", err)
	}
	if _, err := store.Load(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("empty json load = %v", err)
	}
}

func TestStoreProtectFailureLeavesNoFile(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "worker-credentials.bin")
	store := NewStore(path, failingProtector{})
	if err := store.Save(credentialData()); err == nil {
		t.Fatal("protect failure must return error")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("credential file should not exist: %v", err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatalf("read directory: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Errorf("temporary file left behind: %s", entry.Name())
		}
	}
}

func TestStoreRejectsIncompleteData(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "credentials.bin"), testProtector{})
	invalid := []Data{
		{},
		{HubURL: "http://127.0.0.1:8765", WorkerID: "id", WorkerName: "name"},
		{HubURL: "http://127.0.0.1:8765", WorkerID: "id", Token: "token"},
	}
	for index, data := range invalid {
		if err := store.Save(data); err == nil {
			t.Errorf("invalid data %d accepted", index)
		}
	}
}

func TestStoreDelete(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "credentials.bin"), testProtector{})
	if err := store.Delete(); err != nil {
		t.Fatalf("delete missing: %v", err)
	}
	if err := store.Save(credentialData()); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := store.Delete(); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if store.Exists() {
		t.Fatal("credential file still exists")
	}
}

func TestCredentialJSONContainsOnlyExpectedFields(t *testing.T) {
	raw, err := json.Marshal(credentialData())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, forbidden := range []string{"claim_token", "pairing_code", "api_key", "password"} {
		if _, exists := fields[forbidden]; exists {
			t.Errorf("credential JSON contains %s", forbidden)
		}
	}
}

func TestCredentialStringMasksToken(t *testing.T) {
	rendered := fmt.Sprintf("%v", credentialData())
	if strings.Contains(rendered, credentialData().Token) {
		t.Fatalf("credential String leaked token: %s", rendered)
	}
}
