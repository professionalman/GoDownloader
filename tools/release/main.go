// Command release prepares GoDownloader update files for a GitHub release.
//
//	go run ./tools/release genkey -out <folder outside the repository>
//	    Creates the update-signing key pair once. Keep update-signing.key secret and backed up; put the printed public
//	    key into internal/updater/key.go.
//	go run ./tools/release manifest -version 0.9.2 -installer GoDownloader-Setup-0.9.2.exe [-notes "..."] -out update-manifest.json
//	go run ./tools/release sign -key <path>/update-signing.key -in update-manifest.json
//	    Writes update-manifest.json.sig. Attach the installer, update-manifest.json and update-manifest.json.sig to the
//	    GitHub release.
//	go run ./tools/release verify -in update-manifest.json
//	    Checks the signature with the key built into the application.
//	go run ./tools/release setversion -version 0.9.2
//	    Writes the version into build/config.yml and every build file that repeats it.
//	go run ./tools/release package -installer <built installer> -key <path>/update-signing.key [-notes "..."] -out <folder>
//	    Puts the installer, its signed update-manifest.json and update-manifest.json.sig into <folder>, ready to attach
//	    to the GitHub release. See docs/RELEASING.md.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"downloader/internal/releasever"
	"downloader/internal/updater"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: release genkey|manifest|sign|verify ...")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "genkey":
		err = genkey(os.Args[2:])
	case "manifest":
		err = manifest(os.Args[2:])
	case "sign":
		err = sign(os.Args[2:])
	case "verify":
		err = verify(os.Args[2:])
	case "setversion":
		err = setversion(os.Args[2:])
	case "package":
		err = pkg(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "release:", err)
		os.Exit(1)
	}
}

func genkey(args []string) error {
	fs := flag.NewFlagSet("genkey", flag.ExitOnError)
	out := fs.String("out", "", "folder for the private key (outside the repository)")
	_ = fs.Parse(args)
	if *out == "" {
		return errors.New("-out is required")
	}
	keyPath := filepath.Join(*out, "update-signing.key")
	if _, err := os.Stat(keyPath); err == nil {
		return fmt.Errorf("%s already exists; refusing to overwrite a signing key", keyPath)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*out, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(keyPath, []byte(base64.StdEncoding.EncodeToString(priv.Seed())+"\n"), 0o600); err != nil {
		return err
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	if err := os.WriteFile(filepath.Join(*out, "update-signing.pub"), []byte(pubB64+"\n"), 0o644); err != nil {
		return err
	}
	fmt.Println("private key:", keyPath, "(keep secret, back it up)")
	fmt.Println("public key: ", pubB64)
	return nil
}

func manifest(args []string) error {
	fs := flag.NewFlagSet("manifest", flag.ExitOnError)
	version := fs.String("version", "", "release version, e.g. 0.9.2 or 0.9.2-beta.1")
	installer := fs.String("installer", "", "path of GoDownloader-Setup-<version>.exe")
	notes := fs.String("notes", "", "short release notes")
	out := fs.String("out", "update-manifest.json", "output file")
	_ = fs.Parse(args)
	f, err := os.Open(*installer)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	m := updater.Manifest{
		Schema: 1, App: updater.AppName, Version: strings.TrimPrefix(*version, "v"),
		Published: time.Now().UTC().Format(time.RFC3339), Notes: *notes,
		Installer: updater.Installer{Name: filepath.Base(*installer), Size: n, SHA256: hex.EncodeToString(h.Sum(nil))},
	}
	if err := m.Validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(*out, append(data, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Println("wrote", *out)
	return nil
}

func sign(args []string) error {
	fs := flag.NewFlagSet("sign", flag.ExitOnError)
	keyPath := fs.String("key", "", "update-signing.key")
	in := fs.String("in", "update-manifest.json", "manifest to sign")
	_ = fs.Parse(args)
	raw, err := os.ReadFile(*keyPath)
	if err != nil {
		return err
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return errors.New("not an update-signing key")
	}
	priv := ed25519.NewKeyFromSeed(seed)
	data, err := os.ReadFile(*in)
	if err != nil {
		return err
	}
	var m updater.Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	if err := m.Validate(); err != nil {
		return err
	}
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, data))
	if err := os.WriteFile(*in+".sig", []byte(sig+"\n"), 0o644); err != nil {
		return err
	}
	pub := priv.Public().(ed25519.PublicKey)
	if !pub.Equal(updater.PublicKey()) {
		fmt.Println("warning: this key is not the one built into the application (internal/updater/key.go)")
	}
	fmt.Println("wrote", *in+".sig")
	return nil
}

func verify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	in := fs.String("in", "update-manifest.json", "manifest")
	_ = fs.Parse(args)
	data, err := os.ReadFile(*in)
	if err != nil {
		return err
	}
	sig, err := os.ReadFile(*in + ".sig")
	if err != nil {
		return err
	}
	m, err := updater.VerifyManifest(data, sig, updater.PublicKey())
	if err != nil {
		return err
	}
	fmt.Printf("valid: GoDownloader %s, installer %s (%d bytes, sha256 %s)\n", m.Version, m.Installer.Name, m.Installer.Size, m.Installer.SHA256)
	return nil
}

func setversion(args []string) error {
	fs := flag.NewFlagSet("setversion", flag.ExitOnError)
	version := fs.String("version", "", "new version, MAJOR.MINOR.PATCH")
	_ = fs.Parse(args)
	changed, err := releasever.Apply(".", *version)
	if err != nil {
		return err
	}
	for _, f := range changed {
		fmt.Println("updated", f)
	}
	if len(changed) == 0 {
		fmt.Println("already", *version)
	}
	return nil
}

// pkg prepares the files of one GitHub release: the installer, its manifest and the manifest's signature.
func pkg(args []string) error {
	fs := flag.NewFlagSet("package", flag.ExitOnError)
	installer := fs.String("installer", "", "the installer built for the current version")
	keyPath := fs.String("key", "", "update-signing.key")
	notes := fs.String("notes", "", "short release notes shown in the app")
	out := fs.String("out", "", "empty output folder")
	_ = fs.Parse(args)
	version, problems, err := releasever.Check(".")
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		return fmt.Errorf("build files disagree with build/config.yml (run setversion): %s", strings.Join(problems, "; "))
	}
	if want := releasever.InstallerName(version); filepath.Base(*installer) != want {
		return fmt.Errorf("installer %s does not match version %s (expected %s)", filepath.Base(*installer), version, want)
	}
	if *out == "" || *keyPath == "" {
		return errors.New("-out and -key are required")
	}
	if entries, err := os.ReadDir(*out); err == nil && len(entries) > 0 {
		return fmt.Errorf("%s is not empty", *out)
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	dst := filepath.Join(*out, filepath.Base(*installer))
	if err := copyFile(*installer, dst); err != nil {
		return err
	}
	manifestPath := filepath.Join(*out, updater.ManifestAsset)
	if err := manifest([]string{"-version", version, "-installer", dst, "-notes", *notes, "-out", manifestPath}); err != nil {
		return err
	}
	if err := sign([]string{"-key", *keyPath, "-in", manifestPath}); err != nil {
		return err
	}
	if err := verify([]string{"-in", manifestPath}); err != nil {
		return fmt.Errorf("the signed manifest does not verify with the key built into the application: %w", err)
	}
	fmt.Printf("\nAttach these files to the GitHub release v%s:\n  %s\n  %s\n  %s\n", version, dst, manifestPath, manifestPath+".sig")
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
