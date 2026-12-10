//go:build windows

package credentials

import (
	"errors"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

const credentialEntropy = "ai-agent-platform/worker-credentials/v1"

type systemProtector struct{}

func (systemProtector) Protect(plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return nil, errors.New("cannot protect empty credentials")
	}
	input := windows.DataBlob{Size: uint32(len(plain)), Data: &plain[0]}
	entropy := []byte(credentialEntropy)
	entropyBlob := windows.DataBlob{Size: uint32(len(entropy)), Data: &entropy[0]}
	var output windows.DataBlob
	if err := windows.CryptProtectData(
		&input, nil, &entropyBlob, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &output); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(output.Data)))

	result := make([]byte, output.Size)
	copy(result, unsafe.Slice(output.Data, output.Size))
	runtime.KeepAlive(plain)
	return result, nil
}

func (systemProtector) Unprotect(cipher []byte) ([]byte, error) {
	if len(cipher) == 0 {
		return nil, ErrCorrupt
	}
	input := windows.DataBlob{Size: uint32(len(cipher)), Data: &cipher[0]}
	entropy := []byte(credentialEntropy)
	entropyBlob := windows.DataBlob{Size: uint32(len(entropy)), Data: &entropy[0]}
	var output windows.DataBlob
	if err := windows.CryptUnprotectData(
		&input, nil, &entropyBlob, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &output); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(output.Data)))

	result := make([]byte, output.Size)
	copy(result, unsafe.Slice(output.Data, output.Size))
	runtime.KeepAlive(cipher)
	return result, nil
}

// restrictFile 把 DACL 收紧为当前用户，并移除继承。
func restrictFile(path string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	entries := []windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.GENERIC_ALL,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_USER,
			TrusteeValue: windows.TrusteeValueFromSID(user.User.Sid),
		},
	}}
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return err
	}
	if err := windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, acl, nil,
	); err != nil {
		return err
	}
	runtime.KeepAlive(user)
	return nil
}

// atomicReplace 使用 MoveFileEx 覆盖目标，避免先删后改名产生缺口。
func atomicReplace(sourcePath, targetPath string) error {
	sourcePtr, err := windows.UTF16PtrFromString(sourcePath)
	if err != nil {
		return err
	}
	targetPtr, err := windows.UTF16PtrFromString(targetPath)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(
		sourcePtr, targetPtr, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}
