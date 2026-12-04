//go:build windows

package securestore

import (
	"strings"
	"testing"
)

func TestCov_WindowsProviderInvalidTargets(t *testing.T) {
	p := NewWindowsCredentialManagerProvider()
	if p.Name() != "windows_credential_manager" {
		t.Fatalf("Name = %q", p.Name())
	}
	if _, ok := NewDefaultKeyProvider().(*WindowsCredentialManagerProvider); !ok {
		t.Fatal("default provider is not the Windows Credential Manager provider")
	}
	if !p.Available() {
		t.Skip("advapi32 unavailable")
	}
	// A NUL byte cannot be converted to UTF-16, so no credential is ever touched.
	bad := "bad\x00target"
	if _, err := p.GetKey(bad); err == nil || !strings.Contains(err.Error(), "invalid target name") {
		t.Errorf("GetKey err = %v", err)
	}
	if err := p.SetKey(bad, make([]byte, 32)); err == nil || !strings.Contains(err.Error(), "invalid target name") {
		t.Errorf("SetKey err = %v", err)
	}
	if err := p.SetKey("GoDownloader_Cov_Never_Written", make([]byte, 5)); err == nil || !strings.Contains(err.Error(), "32 bytes") {
		t.Errorf("SetKey short err = %v", err)
	}
	if err := p.DeleteKey(bad); err == nil || !strings.Contains(err.Error(), "invalid target name") {
		t.Errorf("DeleteKey err = %v", err)
	}
	// Deleting a target that was never written is idempotent.
	if err := p.DeleteKey("GoDownloader_Cov_Never_Written_Target_7f3a"); err != nil {
		t.Errorf("DeleteKey missing err = %v", err)
	}
}
