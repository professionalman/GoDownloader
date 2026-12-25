package notices

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// The parts of CycloneDX 1.7 (https://cyclonedx.org/docs/1.7/json/) that the component list uses.
type bom struct {
	Schema       string          `json:"$schema"`
	BOMFormat    string          `json:"bomFormat"`
	SpecVersion  string          `json:"specVersion"`
	SerialNumber string          `json:"serialNumber,omitempty"`
	Version      int             `json:"version"`
	Metadata     bomMetadata     `json:"metadata"`
	Components   []bomComponent  `json:"components"`
	Dependencies []bomDependency `json:"dependencies"`
}

type bomMetadata struct {
	Component bomComponent `json:"component"`
}

type bomComponent struct {
	Type     string       `json:"type"`
	Ref      string       `json:"bom-ref"`
	Name     string       `json:"name"`
	Version  string       `json:"version"`
	Hashes   []bomHash    `json:"hashes,omitempty"`
	Licenses []bomLicense `json:"licenses"`
	PURL     string       `json:"purl,omitempty"`
}

type bomHash struct {
	Algorithm string `json:"alg"`
	Content   string `json:"content"`
}

type bomLicense struct {
	License struct {
		ID string `json:"id"`
	} `json:"license"`
}

type bomDependency struct {
	Ref       string   `json:"ref"`
	DependsOn []string `json:"dependsOn"`
}

// SBOM returns the list of the third-party components in the Windows program of the given version, as CycloneDX JSON. The
// same sources give the same bytes. The hash of a Go module is the one of go.sum (of the list of its files, not of an
// archive), the hash of an npm package is the one of its archive.
func SBOM(repoRoot, version string) ([]byte, error) {
	mods, err := linkedModules(repoRoot, []string{"GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=1"}, "-tags", "production", "./cmd/desktop")
	if err != nil {
		return nil, err
	}
	modHashes, err := goSum(filepath.Join(repoRoot, "go.sum"))
	if err != nil {
		return nil, err
	}
	webDir := filepath.Join(repoRoot, "web")
	npm, err := NpmPackages(webDir)
	if err != nil {
		return nil, err
	}
	std, err := goStandardLibrary(repoRoot)
	if err != nil {
		return nil, err
	}

	components := []bomComponent{std}
	for _, m := range mods {
		sum := modHashes[m.Name+" "+m.Version]
		if sum == "" {
			return nil, fmt.Errorf("module %s %s is not in go.sum", m.Name, m.Version)
		}
		c, err := bomEntry(m, "pkg:golang/"+strings.ToLower(m.Name)+"@"+m.Version, "SHA-256", sum)
		if err != nil {
			return nil, err
		}
		components = append(components, c)
	}
	var lock struct {
		Packages map[string]struct {
			Version   string `json:"version"`
			Integrity string `json:"integrity"`
		} `json:"packages"`
	}
	if err := readJSON(filepath.Join(webDir, "package-lock.json"), &lock); err != nil {
		return nil, err
	}
	for _, p := range npm {
		locked := lock.Packages["node_modules/"+p.Name]
		sum, sha512 := strings.CutPrefix(locked.Integrity, "sha512-")
		if locked.Version != p.Version || !sha512 {
			return nil, fmt.Errorf("npm package %s %s is not in package-lock.json", p.Name, p.Version)
		}
		c, err := bomEntry(p, "pkg:npm/"+strings.Replace(p.Name, "@", "%40", 1)+"@"+p.Version, "SHA-512", sum)
		if err != nil {
			return nil, err
		}
		components = append(components, c)
	}

	program := bomComponent{Type: "application", Ref: "GoDownloader", Name: "GoDownloader", Version: version, Licenses: licensedUnder("Apache-2.0")}
	uses := bomDependency{Ref: program.Ref}
	for _, c := range components {
		uses.DependsOn = append(uses.DependsOn, c.Ref)
	}
	list := bom{
		Schema: "http://cyclonedx.org/schema/bom-1.7.schema.json", BOMFormat: "CycloneDX", SpecVersion: "1.7", Version: 1,
		Metadata: bomMetadata{Component: program}, Components: components, Dependencies: []bomDependency{uses},
	}
	content, err := json.Marshal(list)
	if err != nil {
		return nil, err
	}
	list.SerialNumber = "urn:uuid:" + uuid.NewSHA1(uuid.NameSpaceURL, content).String()
	out, err := json.MarshalIndent(list, "", "  ")
	return append(out, '\n'), err
}

// bomEntry describes c with the base64 hash of a lock file.
func bomEntry(c Component, purl, algorithm, base64Hash string) (bomComponent, error) {
	hash, err := base64.StdEncoding.DecodeString(base64Hash)
	if err != nil {
		return bomComponent{}, fmt.Errorf("%s: unreadable hash: %w", c.Name, err)
	}
	if strings.Contains(c.License, " ") {
		return bomComponent{}, fmt.Errorf("%s: licence %q has no SPDX identifier", c.Name, c.License)
	}
	return bomComponent{Type: "library", Ref: purl, Name: c.Name, Version: c.Version, PURL: purl,
		Hashes: []bomHash{{algorithm, hex.EncodeToString(hash)}}, Licenses: licensedUnder(c.License)}, nil
}

func licensedUnder(id string) []bomLicense {
	licenses := make([]bomLicense, 1)
	licenses[0].License.ID = id
	return licenses
}

// goStandardLibrary is the part of the installed Go version that every program contains.
func goStandardLibrary(repoRoot string) (bomComponent, error) {
	cmd := exec.Command("go", "env", "GOVERSION")
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return bomComponent{}, fmt.Errorf("go env: %w", err)
	}
	version, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "go")
	if !ok {
		return bomComponent{}, errors.New("go env: unexpected version " + string(out))
	}
	purl := "pkg:golang/std@" + version
	return bomComponent{Type: "library", Ref: purl, Name: "std", Version: version, PURL: purl, Licenses: licensedUnder("BSD-3-Clause")}, nil
}

// goSum returns the base64 hashes of go.sum by "module version".
func goSum(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	sums := map[string]string{}
	for line := range strings.Lines(string(data)) {
		if fields := strings.Fields(line); len(fields) == 3 {
			sums[fields[0]+" "+fields[1]] = strings.TrimPrefix(fields[2], "h1:")
		}
	}
	return sums, nil
}
