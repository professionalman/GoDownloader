package updater

import (
	"crypto/ed25519"
	"encoding/base64"
)

// publicKeyBase64 is the Ed25519 public key that signs GoDownloader update manifests (tools/release genkey). The
// private key is kept by the project owner outside the repository. It is a variable only so that test builds can
// replace it with -ldflags "-X downloader/internal/updater.publicKeyBase64=<test key>"; release builds never do.
var publicKeyBase64 = "ANsovidSmD1E7M/cikF04ZtnID/s2da3p60Tfy8Nfr0="

// PublicKey returns the built-in update key (nil when none is configured).
func PublicKey() ed25519.PublicKey {
	b, err := base64.StdEncoding.DecodeString(publicKeyBase64)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil
	}
	return ed25519.PublicKey(b)
}
