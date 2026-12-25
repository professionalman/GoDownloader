package updater

import (
	"crypto/ed25519"
	"encoding/base64"
)

// releaseKeyBase64 is the Ed25519 public key that signs GoDownloader update manifests (tools/release genkey). The
// private key is kept by the project owner outside the repository.
const releaseKeyBase64 = "ANsovidSmD1E7M/cikF04ZtnID/s2da3p60Tfy8Nfr0="

// publicKeyBase64 is a variable only so that test builds can replace the key with
// -ldflags "-X downloader/internal/updater.publicKeyBase64=<test key>"; release builds never do.
var publicKeyBase64 = releaseKeyBase64

// backupPublicKeyBase64 is the public half of a second key that the owner keeps offline, for the day the first one is
// lost. Installed copies know it since 0.9.8. It is a variable only for the tests.
var backupPublicKeyBase64 = "VLJ1zx5O0uIJGqd8xe502gCG61Y2XmE+STtf3D6x4io="

// ReleaseUpdates reports whether this build gets its updates like a release: from GitHub, signed with the release key.
// It is false for a test build with a key or a release server of its own, which must never be published.
func ReleaseUpdates() bool {
	return publicKeyBase64 == releaseKeyBase64 && testReleaseAPI == ""
}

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
