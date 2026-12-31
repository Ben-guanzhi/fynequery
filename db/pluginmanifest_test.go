package db

// P7 trust-chain gate tests: a plugin registers and spawns only when
// manifest.json names it with valid fields and its SHA-256 matches the exe.
// Every failure path fails closed (rejected, no process started).

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"fynequery/proto"
)

func sha256Hex(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeManifestJSON(t *testing.T, dir string, entries ...map[string]any) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"plugins": entries})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, pluginManifestFile), b, 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
}

func TestManifestValidateRequiresFields(t *testing.T) {
	full := map[string]any{
		"code": "x", "version": "1.0.0", "capabilities": []string{},
		"sha256": strings.Repeat("a", 64),
	}
	variants := []struct {
		name string
		drop string
	}{
		{"missing code", "code"},
		{"missing version", "version"},
		{"missing capabilities", "capabilities"},
		{"missing sha256", "sha256"},
	}
	for _, v := range variants {
		dir := t.TempDir()
		entry := map[string]any{}
		for k, val := range full {
			if k != v.drop {
				entry[k] = val
			}
		}
		writeManifestJSON(t, dir, entry)
		if _, err := loadPluginManifest(dir); err == nil {
			t.Errorf("%s: accepted, want error", v.name)
		}
	}

	// malformed digest lengths / hex
	for _, bad := range []string{"abc", strings.Repeat("z", 64)} {
		dir := t.TempDir()
		entry := map[string]any{}
		for k, val := range full {
			entry[k] = val
		}
		entry["sha256"] = bad
		writeManifestJSON(t, dir, entry)
		if _, err := loadPluginManifest(dir); err == nil {
			t.Errorf("sha256 %q accepted, want error", bad)
		}
	}

	// missing manifest file
	if _, err := loadPluginManifest(t.TempDir()); err == nil {
		t.Error("missing manifest accepted, want error")
	}
}

func TestDiscoverRejectsNoManifestAndHashMismatch(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "fq-plugin-nomf.exe")
	if out, err := exec.Command("go", "build", "-o", exe, "./testdata/fakeplugin").CombinedOutput(); err != nil {
		t.Fatalf("build fakeplugin: %v\n%s", err, out)
	}
	defer UndiscoverPlugins(dir)

	// 1) No manifest.json at all → rejected before registration.
	DiscoverPlugins(dir)
	if _, ok := Driver("nomf"); ok {
		fatalRejected(t, "no manifest")
	}

	// 2) Manifest present but wrong hash → rejected.
	writeManifestJSON(t, dir, map[string]any{
		"code": "nomf", "version": "1.0.0", "capabilities": []string{},
		"sha256": strings.Repeat("0", 64),
	})
	DiscoverPlugins(dir)
	if _, ok := Driver("nomf"); ok {
		fatalRejected(t, "hash mismatch")
	}

	// 3) Matching hash → accepted, lazily (no process started).
	writeTestManifest(t, exe, "nomf")
	DiscoverPlugins(dir)
	d, ok := Driver("nomf")
	if !ok {
		t.Fatal("matching manifest did not register the plugin")
	}
	p := d.(*pluginProc)
	p.mu.Lock()
	started := p.conn != nil
	p.mu.Unlock()
	if started {
		t.Fatal("discovery must not spawn the process")
	}

	// 4) Tampered exe after discovery → spawn refuses before starting.
	if err := os.WriteFile(exe, []byte("not the plugin"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := spawnPlugin(exe); err == nil {
		t.Fatal("spawn accepted a tampered exe, want hash mismatch error")
	}
	if _, err := p.Connect(proto.ConnectParams{Name: "x", Host: "localhost"}); err == nil {
		t.Fatal("Connect started a tampered plugin, want refusal")
	}
}

func fatalRejected(t *testing.T, why string) {
	t.Helper()
	t.Fatalf("plugin was registered despite %s", why)
}

func TestVerifyFileSHA256MatchesRealExe(t *testing.T) {
	exe := buildFakePlugin(t)
	if err := verifyFileSHA256(exe, sha256Hex(t, exe)); err != nil {
		t.Fatalf("valid digest rejected: %v", err)
	}
	if err := verifyFileSHA256(exe, strings.Repeat("0", 64)); err == nil {
		t.Fatal("wrong digest accepted")
	}
	if err := verifyFileSHA256(filepath.Join(t.TempDir(), "missing.exe"), strings.Repeat("0", 64)); err == nil {
		t.Fatal("missing file accepted")
	}
}
