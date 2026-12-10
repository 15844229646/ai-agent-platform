//go:build windows

package credentials

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestSystemProtectorRoundTrip(t *testing.T) {
	plain := []byte(`{"token":"agent_secret"}`)
	cipher, err := (systemProtector{}).Protect(plain)
	if err != nil {
		t.Fatalf("Protect: %v", err)
	}
	if string(cipher) == string(plain) {
		t.Fatal("ciphertext equals plaintext")
	}
	restored, err := (systemProtector{}).Unprotect(cipher)
	if err != nil {
		t.Fatalf("Unprotect: %v", err)
	}
	if string(restored) != string(plain) {
		t.Fatalf("restored = %s", restored)
	}

	cipher[len(cipher)/2] ^= 0xff
	if _, err := (systemProtector{}).Unprotect(cipher); err == nil {
		t.Fatal("tampered ciphertext must fail")
	}
}

func TestSystemStoreCredentialFileACL(t *testing.T) {
	directory := t.TempDir()
	store := NewSystemStore(directory)
	if err := store.Save(credentialData()); err != nil {
		t.Fatalf("save: %v", err)
	}
	if _, err := store.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}

	descriptor, err := windows.GetNamedSecurityInfo(
		store.Path(), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo: %v", err)
	}
	if descriptor == nil {
		t.Fatal("security descriptor is nil")
	}
	control, _, err := descriptor.Control()
	if err != nil {
		t.Fatalf("Control: %v", err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		t.Error("credential DACL is not protected (inheritance not removed)")
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		t.Fatalf("DACL: %v", err)
	}
	if dacl == nil || dacl.AceCount != 1 {
		t.Fatalf("DACL ACE count = %v", dacl)
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, 0, &ace); err != nil {
		t.Fatalf("GetAce: %v", err)
	}
	aceSID := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	currentUser, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser: %v", err)
	}
	if !aceSID.Equals(currentUser.User.Sid) {
		t.Errorf("credential ACE SID = %s, want %s", aceSID, currentUser.User.Sid)
	}
}

func TestSystemStoreCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker-credentials.bin")
	store := NewStore(path, systemProtector{})
	if err := store.Save(credentialData()); err != nil {
		t.Fatalf("save: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	raw[len(raw)-1] ^= 0xff
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write corrupt: %v", err)
	}
	if _, err := store.Load(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("load = %v, want ErrCorrupt", err)
	}
}
