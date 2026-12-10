//go:build !windows

package credentials

import (
	"errors"
	"testing"
)

func TestSystemProtectorUnsupported(t *testing.T) {
	if _, err := (systemProtector{}).Protect([]byte("data")); !errors.Is(err, ErrProtectionUnsupported) {
		t.Fatalf("Protect = %v", err)
	}
	if _, err := (systemProtector{}).Unprotect([]byte("data")); !errors.Is(err, ErrProtectionUnsupported) {
		t.Fatalf("Unprotect = %v", err)
	}
}
