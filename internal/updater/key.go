package updater

import (
	"crypto/ed25519"
	"encoding/base64"
)

// publicKeyBase64 is the Ed25519 public key that signs GoDownloader update manifests (tools/release genkey). The
// private key is kept by the project owner outside the repository. It is a variable only so that test builds can
// replace it with -ldflags "-X downloader/internal/updater.publicKeyBase64=<test key>"; release builds never do.
var publicKeyBase64 = "ANsovidSmD1E7M/cikF04ZtnID/s2da3p60Tfy8Nfr0="

// backupPublicKeyBase64 is the public half of a second key that the owner keeps offline, for the day the first one is
// lost. Empty until such a key exists. It must be in installed copies before it is needed.
var backupPublicKeyBase64 = ""

// PublicKeys returns the built-in update keys (none when nothing valid is configured).
func PublicKeys() []ed25519.PublicKey {
	var keys []ed25519.PublicKey
	for _, encoded := range []string{publicKeyBase64, backupPublicKeyBase64} {
		if b, err := base64.StdEncoding.DecodeString(encoded); err == nil && len(b) == ed25519.PublicKeySize {
			keys = append(keys, ed25519.PublicKey(b))
		}
	}
	return keys
}
