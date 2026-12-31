package db

// Static plugin trust chain (P7): plugins are described by a manifest.json in
// the plugin directory (code/version/capabilities/sha256) and the executable's
// SHA-256 is checked before registration AND again before every spawn. Missing,
// malformed or mismatched entries fail closed: the plugin is not registered.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

const pluginManifestFile = "manifest.json"

type pluginManifest struct {
	Plugins []pluginManifestEntry `json:"plugins"`
}

type pluginManifestEntry struct {
	Code         string    `json:"code"`
	Version      string    `json:"version"`
	Capabilities *[]string `json:"capabilities"`
	SHA256       string    `json:"sha256"`
}

// validate checks the required shape only; the digest is checked against the
// executable bytes by verifyFileSHA256.
func (e pluginManifestEntry) validate() error {
	if e.Code == "" {
		return fmt.Errorf("missing code")
	}
	if e.Version == "" {
		return fmt.Errorf("%s: missing version", e.Code)
	}
	if e.Capabilities == nil {
		return fmt.Errorf("%s: missing capabilities", e.Code)
	}
	if len(e.SHA256) != 64 {
		return fmt.Errorf("%s: sha256 must be 64 hex chars", e.Code)
	}
	if _, err := hex.DecodeString(e.SHA256); err != nil {
		return fmt.Errorf("%s: sha256 not hex: %w", e.Code, err)
	}
	return nil
}

// loadPluginManifest reads and statically validates <dir>/manifest.json.
// It never starts a process.
func loadPluginManifest(dir string) ([]pluginManifestEntry, error) {
	data, err := os.ReadFile(filepath.Join(dir, pluginManifestFile))
	if err != nil {
		return nil, err
	}
	var m pluginManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("decode %s: %w", pluginManifestFile, err)
	}
	out := make([]pluginManifestEntry, 0, len(m.Plugins))
	for _, e := range m.Plugins {
		if err := e.validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", pluginManifestFile, err)
		}
		out = append(out, e)
	}
	return out, nil
}

func pluginExePath(dir, code string) string {
	name := pluginPrefix + code
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(dir, name)
}

// verifyFileSHA256 streams path through SHA-256 and compares with want (64
// lowercase hex).
func verifyFileSHA256(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != want {
		return fmt.Errorf("%s: sha256 mismatch: got %s, manifest wants %s", filepath.Base(path), got, want)
	}
	return nil
}
