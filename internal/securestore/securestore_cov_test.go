package securestore

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

// errSecretRepo is a Repository whose every method can be made to fail.
type errSecretRepo struct {
	*mockSecretRepo
	getErr, setErr, delErr, hasErr, countErr, allErr error
	count                                            int
}

func (e *errSecretRepo) GetSecret(ctx context.Context, s, o, f string) ([]byte, error) {
	if e.getErr != nil {
		return nil, e.getErr
	}
	return e.mockSecretRepo.GetSecret(ctx, s, o, f)
}
func (e *errSecretRepo) SetSecret(ctx context.Context, s, o, f string, c []byte) error {
	if e.setErr != nil {
		return e.setErr
	}
	return e.mockSecretRepo.SetSecret(ctx, s, o, f, c)
}
func (e *errSecretRepo) DeleteSecret(ctx context.Context, s, o, f string) error {
	if e.delErr != nil {
		return e.delErr
	}
	return e.mockSecretRepo.DeleteSecret(ctx, s, o, f)
}
func (e *errSecretRepo) HasSecret(ctx context.Context, s, o, f string) (bool, error) {
	if e.hasErr != nil {
		return false, e.hasErr
	}
	return e.mockSecretRepo.HasSecret(ctx, s, o, f)
}
func (e *errSecretRepo) CountSecrets(ctx context.Context) (int, error) {
	if e.countErr != nil {
		return 0, e.countErr
	}
	if e.count > 0 {
		return e.count, nil
	}
	return e.mockSecretRepo.CountSecrets(ctx)
}
func (e *errSecretRepo) GetAllSecrets(ctx context.Context) ([]EncryptedRecord, error) {
	if e.allErr != nil {
		return nil, e.allErr
	}
	return e.mockSecretRepo.GetAllSecrets(ctx)
}

func newErrRepo() *errSecretRepo { return &errSecretRepo{mockSecretRepo: newMockSecretRepo()} }

func mustCipher(t *testing.T, key []byte) *Cipher {
	t.Helper()
	c, err := NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCov_NewCipherRejectsBadLength(t *testing.T) {
	for _, n := range []int{0, 16, 31, 33} {
		if c, err := NewCipher(make([]byte, n)); err == nil || c != nil {
			t.Errorf("NewCipher(len=%d) = %v, %v; want error", n, c, err)
		}
	}
}

func TestCov_NewFromEnvironment(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	cases := []struct {
		name      string
		env       string
		wantErr   bool
		available bool
	}{
		{"unset gives unavailable cipher", "", false, false},
		{"hex key", hex.EncodeToString(key), false, true},
		{"base64 key", base64.StdEncoding.EncodeToString(key), false, true},
		{"garbage", "not-a-key", true, false},
		{"base64 of wrong length", base64.StdEncoding.EncodeToString(make([]byte, 16)), true, false},
		{"64 chars non-hex decodes to 48 bytes", strings.Repeat("Z", 64), true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("V0.7_SETTINGS_ENCRYPTION_KEY", c.env)
			ci, err := NewFromEnvironment()
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, c.wantErr)
			}
			if err == nil && ci.Available() != c.available {
				t.Fatalf("Available = %v, want %v", ci.Available(), c.available)
			}
		})
	}
}

func TestCov_CipherDecryptErrors(t *testing.T) {
	c := mustCipher(t, bytes.Repeat([]byte{1}, 32))
	ct, err := c.Encrypt("s", "o", "f", "hello")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.Decrypt("s", "o", "f", ct); err != nil || got != "hello" {
		t.Fatalf("roundtrip = %q, %v", got, err)
	}
	tampered := append([]byte(nil), ct...)
	tampered[len(tampered)-1] ^= 0xff
	wrongPrefix := append([]byte("v2"), ct[2:]...)
	cases := []struct {
		name string
		ct   []byte
		msg  string
	}{
		{"too short", []byte("v1abc"), "invalid encrypted secret"},
		{"wrong version", wrongPrefix, "invalid encrypted secret"},
		{"tampered", tampered, "cannot decrypt stored secret"},
	}
	for _, tc := range cases {
		if _, err := c.Decrypt("s", "o", "f", tc.ct); err == nil || err.Error() != tc.msg {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.msg)
		}
	}
	if _, err := c.Decrypt("s", "o", "other", ct); err == nil {
		t.Error("decrypt with different AAD should fail")
	}

	var nilCipher *Cipher
	if _, err := nilCipher.Encrypt("s", "o", "f", "x"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("nil Encrypt err = %v", err)
	}
	if _, err := (&Cipher{}).Decrypt("s", "o", "f", ct); !errors.Is(err, ErrUnavailable) {
		t.Errorf("empty Decrypt err = %v", err)
	}
}

func TestCov_MemoryKeyProvider(t *testing.T) {
	m := NewMemoryKeyProvider()
	if m.Name() != "memory" || !m.Available() {
		t.Fatalf("fresh provider: name=%q available=%v", m.Name(), m.Available())
	}
	if err := m.SetKey("t", []byte("short")); err == nil {
		t.Error("SetKey with short key should fail")
	}
	m.SetRawKey("bad", []byte("short"))
	if _, err := m.GetKey("bad"); !errors.Is(err, ErrCorruptKey) {
		t.Errorf("corrupt key err = %v", err)
	}

	m.SetAvailable(false)
	if m.Available() {
		t.Error("SetAvailable(false) not honoured")
	}
	if _, err := m.GetKey("t"); !errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("GetKey unavailable err = %v", err)
	}
	if err := m.SetKey("t", make([]byte, 32)); !errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("SetKey unavailable err = %v", err)
	}
	if err := m.DeleteKey("t"); !errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("DeleteKey unavailable err = %v", err)
	}
	m.SetAvailable(true)

	boom := errors.New("boom")
	m.SetFailGetKey(boom)
	if _, err := m.GetKey("t"); !errors.Is(err, boom) {
		t.Errorf("SetFailGetKey err = %v", err)
	}
	m.SetFailGetKey(nil)

	alt := bytes.Repeat([]byte{9}, 32)
	m.SetDifferentReadBytes(alt)
	got, err := m.GetKey("whatever")
	if err != nil || !bytes.Equal(got, alt) {
		t.Errorf("SetDifferentReadBytes: %v %v", got, err)
	}
	got[0] = 0 // returned slice must be a copy
	if again, _ := m.GetKey("whatever"); again[0] != 9 {
		t.Error("GetKey returned an aliased slice")
	}
}

func TestCov_EnvKeyProvider(t *testing.T) {
	if p := NewEnvKeyProvider(""); p.envVar != DefaultLegacyEnvVar {
		t.Errorf("default envVar = %q", p.envVar)
	}
	const v = "GODL_COV_ENV_KEY"
	t.Setenv(v, "")
	p := NewEnvKeyProvider(v)
	if p.Name() != "environment" {
		t.Errorf("Name = %q", p.Name())
	}
	if p.Available() {
		t.Error("should be unavailable when env empty")
	}
	if _, err := p.GetKey("x"); !errors.Is(err, ErrKeyNotFound) {
		t.Errorf("GetKey empty err = %v", err)
	}
	if err := p.SetKey("x", []byte("short")); err == nil {
		t.Error("SetKey short should fail")
	}
	key := bytes.Repeat([]byte{0xab}, 32)
	if err := p.SetKey("x", key); err != nil {
		t.Fatal(err)
	}
	if !p.Available() {
		t.Error("should be available after SetKey")
	}
	got, err := p.GetKey("x")
	if err != nil || !bytes.Equal(got, key) {
		t.Errorf("GetKey = %x, %v", got, err)
	}
	t.Setenv(v, "garbage")
	if _, err := p.GetKey("x"); !errors.Is(err, ErrCorruptKey) {
		t.Errorf("garbage err = %v", err)
	}
	if err := p.DeleteKey("x"); err != nil {
		t.Fatal(err)
	}
	if p.Available() {
		t.Error("should be unavailable after DeleteKey")
	}
}

func TestCov_ManagerConstructionAndAccessors(t *testing.T) {
	m := NewMasterKeyManager(nil, "", "")
	if m.TargetName() != DefaultTargetName || m.legacyEnv != DefaultLegacyEnvVar {
		t.Errorf("defaults: target=%q env=%q", m.TargetName(), m.legacyEnv)
	}
	if m.ProviderName() != NewDefaultKeyProvider().Name() {
		t.Errorf("ProviderName = %q", m.ProviderName())
	}

	t.Setenv("GODOWNLOADER_KEY_TARGET", "")
	if d := NewDefaultMasterKeyManager(); d.TargetName() != DefaultTargetName {
		t.Errorf("default target = %q", d.TargetName())
	}
	t.Setenv("GODOWNLOADER_KEY_TARGET", "Custom/Target")
	if d := NewDefaultMasterKeyManager(); d.TargetName() != "Custom/Target" {
		t.Errorf("env target = %q", d.TargetName())
	}

	empty := &MasterKeyManager{}
	if empty.ProviderName() != "none" {
		t.Errorf("nil provider name = %q", empty.ProviderName())
	}
	if _, _, err := empty.ResolveKey(context.Background(), nil); !errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("ResolveKey nil provider err = %v", err)
	}
	if _, _, err := empty.ResolveCipher(context.Background(), nil); !errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("ResolveCipher nil provider err = %v", err)
	}
	if err := empty.DeleteMasterKey(); !errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("DeleteMasterKey nil provider err = %v", err)
	}
}

const covEnv = "GODL_COV_LEGACY_KEY"

func newCovManager(t *testing.T, p KeyProvider) *MasterKeyManager {
	t.Helper()
	t.Setenv(covEnv, "")
	t.Setenv("GODOWNLOADER_MASTER_KEY", "")
	return NewMasterKeyManager(p, "cov-target", covEnv)
}

func TestCov_ResolveKeyErrorPaths(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")

	t.Run("OS key with wrong length", func(t *testing.T) {
		p := NewMemoryKeyProvider()
		p.SetDifferentReadBytes(make([]byte, 16))
		_, _, err := newCovManager(t, p).ResolveKey(ctx, nil)
		if !errors.Is(err, ErrCorruptKey) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("OS read generic failure", func(t *testing.T) {
		p := NewMemoryKeyProvider()
		p.SetFailGetKey(boom)
		_, _, err := newCovManager(t, p).ResolveKey(ctx, nil)
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), `read key from provider "memory"`) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("validation cannot list secrets", func(t *testing.T) {
		p := NewMemoryKeyProvider()
		_ = p.SetKey("cov-target", make([]byte, 32))
		repo := newErrRepo()
		repo.allErr = boom
		_, _, err := newCovManager(t, p).ResolveKey(ctx, repo)
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("invalid environment key", func(t *testing.T) {
		m := newCovManager(t, NewMemoryKeyProvider())
		t.Setenv(covEnv, "garbage")
		_, _, err := m.ResolveKey(ctx, nil)
		if err == nil || !strings.Contains(err.Error(), "invalid environment key") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("count secrets fails", func(t *testing.T) {
		repo := newErrRepo()
		repo.countErr = boom
		_, _, err := newCovManager(t, NewMemoryKeyProvider()).ResolveKey(ctx, repo)
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("secrets exist but key missing", func(t *testing.T) {
		repo := newErrRepo()
		repo.count = 3
		_, _, err := newCovManager(t, NewMemoryKeyProvider()).ResolveKey(ctx, repo)
		if !errors.Is(err, ErrKeyMissingForExistingSecrets) || !strings.Contains(err.Error(), "3 encrypted secrets") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("provider unavailable, no env, empty db", func(t *testing.T) {
		p := NewMemoryKeyProvider()
		p.SetAvailable(false)
		_, _, err := newCovManager(t, p).ResolveKey(ctx, nil)
		if !errors.Is(err, ErrProviderUnavailable) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("fresh key write fails", func(t *testing.T) {
		p := NewMemoryKeyProvider()
		p.SetFailSetKey(boom)
		_, _, err := newCovManager(t, p).ResolveKey(ctx, nil)
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), "persist fresh master key") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("fresh key read-back fails", func(t *testing.T) {
		p := NewMemoryKeyProvider()
		p.SetFailGetKeyAfterWrite(boom)
		_, _, err := newCovManager(t, p).ResolveKey(ctx, nil)
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), "read-back verification failed for fresh key") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("fresh key read-back mismatch", func(t *testing.T) {
		p := NewMemoryKeyProvider()
		p.SetDifferentReadBytesAfterWrite(bytes.Repeat([]byte{5}, 32))
		_, _, err := newCovManager(t, p).ResolveKey(ctx, nil)
		if err == nil || !strings.Contains(err.Error(), "identical fresh key bytes") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestCov_ResolveKeyEnvironmentPaths(t *testing.T) {
	ctx := context.Background()
	key := bytes.Repeat([]byte{3}, 32)

	t.Run("GODOWNLOADER_MASTER_KEY migrates into OS store", func(t *testing.T) {
		p := NewMemoryKeyProvider()
		m := newCovManager(t, p)
		t.Setenv("GODOWNLOADER_MASTER_KEY", hex.EncodeToString(key))
		got, status, err := m.ResolveKey(ctx, nil)
		if err != nil || status != KeyStatusMigratedFromEnv || !bytes.Equal(got, key) {
			t.Fatalf("got %x %s %v", got, status, err)
		}
		stored, _ := p.GetKey("cov-target")
		if !bytes.Equal(stored, key) {
			t.Fatal("key not persisted to provider")
		}
	})
	t.Run("non-windows provider unavailable falls back to env", func(t *testing.T) {
		p := NewMemoryKeyProvider()
		p.SetAvailable(false)
		m := newCovManager(t, p)
		t.Setenv(covEnv, base64.StdEncoding.EncodeToString(key))
		c, status, err := m.ResolveCipher(ctx, nil)
		if err != nil || status != KeyStatusEnvFallback || !c.Available() {
			t.Fatalf("status %s err %v", status, err)
		}
	})
}

func TestCov_StoreOperations(t *testing.T) {
	ctx := context.Background()
	c := mustCipher(t, bytes.Repeat([]byte{4}, 32))

	var nilStore *Store
	unavail := []struct {
		name string
		s    *Store
	}{
		{"nil store", nilStore},
		{"nil repo", NewStore(nil, c)},
	}
	for _, u := range unavail {
		if err := u.s.Put(ctx, "a", "b", "c", "v"); !IsUnavailable(err) {
			t.Errorf("%s Put err = %v", u.name, err)
		}
		if _, err := u.s.Get(ctx, "a", "b", "c"); !IsUnavailable(err) {
			t.Errorf("%s Get err = %v", u.name, err)
		}
		if err := u.s.Delete(ctx, "a", "b", "c"); !IsUnavailable(err) {
			t.Errorf("%s Delete err = %v", u.name, err)
		}
		if _, err := u.s.Has(ctx, "a", "b", "c"); !IsUnavailable(err) {
			t.Errorf("%s Has err = %v", u.name, err)
		}
	}
	if err := NewStore(newErrRepo(), &Cipher{}).Put(ctx, "a", "b", "c", "v"); !IsUnavailable(err) {
		t.Errorf("unavailable cipher Put err = %v", err)
	}
	if IsUnavailable(errors.New("other")) {
		t.Error("IsUnavailable(other) = true")
	}

	repo := newErrRepo()
	s := NewStore(repo, c)
	if !s.Available() {
		t.Fatal("store should be available")
	}
	if v, err := s.Get(ctx, "a", "b", "c"); err != nil || v != "" {
		t.Fatalf("missing Get = %q, %v", v, err)
	}
	if err := s.Put(ctx, "a", "b", "c", "secret"); err != nil {
		t.Fatal(err)
	}
	if raw := repo.secrets["a/b/c"]; bytes.Contains(raw, []byte("secret")) {
		t.Fatal("plaintext persisted")
	}
	if v, err := s.Get(ctx, "a", "b", "c"); err != nil || v != "secret" {
		t.Fatalf("Get = %q, %v", v, err)
	}
	if ok, err := s.Has(ctx, "a", "b", "c"); err != nil || !ok {
		t.Fatalf("Has = %v, %v", ok, err)
	}
	if err := s.Delete(ctx, "a", "b", "c"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.Has(ctx, "a", "b", "c"); ok {
		t.Fatal("Has after delete = true")
	}

	boom := errors.New("boom")
	repo.getErr, repo.setErr, repo.hasErr, repo.delErr = boom, boom, boom, boom
	if err := s.Put(ctx, "a", "b", "c", "x"); !errors.Is(err, boom) {
		t.Errorf("Put err = %v", err)
	}
	if _, err := s.Get(ctx, "a", "b", "c"); !errors.Is(err, boom) {
		t.Errorf("Get err = %v", err)
	}
	if _, err := s.Has(ctx, "a", "b", "c"); !errors.Is(err, boom) {
		t.Errorf("Has err = %v", err)
	}
	if err := s.Delete(ctx, "a", "b", "c"); !errors.Is(err, boom) {
		t.Errorf("Delete err = %v", err)
	}
}
