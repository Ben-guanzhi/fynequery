//go:build !windows

package connstore

// Non-Windows platforms: no OS keyring integration yet, so all keyring
// operations are no-ops and the connection falls back to plaintext storage.

func KeyringAvailable() bool { return false }

func KeyringSet(_, _ string) error { return nil }

func KeyringGet(name string) (string, bool) { return "", false }

func KeyringDelete(string) error { return nil }
