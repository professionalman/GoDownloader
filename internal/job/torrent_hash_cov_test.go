package job

import (
	"crypto/sha1"
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"
)

func TestCov_ExtractTorrentIdentityErrors(t *testing.T) {
	cases := []struct {
		name string
		data string
		want string
	}{
		{"empty", "", "empty torrent data"},
		{"not bencode", "not-bencode", "invalid bencoded"},
		{"no info", "d8:announce3:urle", "missing info dictionary"},
		{"info not dict", "d4:infoi42ee", "invalid info dictionary"},
	}
	for _, c := range cases {
		if _, err := ExtractTorrentIdentity([]byte(c.data)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: expected %q, got %v", c.name, c.want, err)
		}
	}
	if _, err := ExtractTorrentIdentityFromFile(filepath.Join(t.TempDir(), "missing.torrent")); err == nil {
		t.Fatal("missing file must fail")
	}
	if _, err := ExtractTorrentInfoHashFromFile(filepath.Join(t.TempDir(), "missing.torrent")); err == nil {
		t.Fatal("missing file must fail")
	}
	if _, err := ExtractTorrentInfoHash(nil); err == nil {
		t.Fatal("empty data must fail")
	}
}

func TestCov_ExtractTorrentIdentityCustomInfoFallsBackToSHA1(t *testing.T) {
	info := "d4:name1:xe"
	ident, err := ExtractTorrentIdentity([]byte("d4:info" + info + "e"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha1.Sum([]byte(info))
	want := hex.EncodeToString(sum[:])
	if ident.V1Hash != want || ident.QBitTorrentID != want || ident.V2Hash != "" {
		t.Fatalf("custom metainfo identity = %+v, want sha1 %s", ident, want)
	}
	// meta version 2 marks v2 even without a file tree.
	ident, err = ExtractTorrentIdentity([]byte("d4:infod12:meta versioni2eee"))
	if err != nil || ident.V2Hash == "" || ident.QBitTorrentID != ident.V2Hash[:40] {
		t.Fatalf("meta version 2 must yield a v2 identity: %+v %v", ident, err)
	}
}

func TestCov_ExtractMagnetIdentityVariants(t *testing.T) {
	v2 := strings.Repeat("ab", 32)
	cases := []struct {
		name    string
		magnet  string
		wantID  string
		wantErr bool
	}{
		{"no prefix", "http://x", "", true},
		{"no hash", "magnet:?dn=x", "", true},
		{"bad btih length", "magnet:?xt=urn:btih:abc", "", true},
		{"bare v2 hex", "magnet:?xt=urn:btmh:" + v2, v2[:40], false},
		{"bad multihash", "magnet:?xt=urn:btmh:1220" + strings.Repeat("zz", 32), "", true},
		{"escaped btih", "magnet:?xt=urn%3Abtih%3A" + strings.Repeat("A", 40), strings.Repeat("a", 40), false},
		{"base32 btih", "magnet:?xt=urn:btih:" + strings.Repeat("A", 32), strings.Repeat("0", 40), false},
	}
	for _, c := range cases {
		id, err := ExtractMagnetHash(c.magnet)
		if c.wantErr {
			if err == nil {
				t.Errorf("%s: expected error, got %s", c.name, id)
			}
			continue
		}
		if err != nil || id != c.wantID {
			t.Errorf("%s: got %q %v want %q", c.name, id, err, c.wantID)
		}
	}
}
