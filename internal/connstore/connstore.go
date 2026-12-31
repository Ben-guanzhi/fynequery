// Package connstore owns the connection model, its persistence
// (connections.json under the user config dir), the OS keyring fallback and
// dialing through the global session pool. No Fyne imports: root package main
// keeps the display metadata (badges, tag colours) that sits on top of it.
package connstore

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"fynequery/db"
)

// hexDigest renders bytes as lowercase hex without importing the package name
// into the file's identifier space (theme.go already owns a `hex` value).
func hexDigest(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = digits[v>>4]
		out[i*2+1] = digits[v&0xf]
	}
	return string(out)
}

// Connection is one saved connection entry. Passwords default to plain text
// in this file (local developer tool); when UseKeyring is set the password
// lives in the OS keyring instead (Windows Credential Manager) and the JSON
// copy is left empty.
type Connection struct {
	Name        string       `json:"name"`
	Driver      string       `json:"driver"` // driver code: mysql, postgres, mssql, oracle...
	Host        string       `json:"host"`
	Port        string       `json:"port"`
	User        string       `json:"user"`
	Password    string       `json:"password"`
	Database    string       `json:"database"`
	Group       string       `json:"group"`
	Tags        []string     `json:"tags,omitempty"`
	StatusColor string       `json:"statusColor,omitempty"` // preset name (TablePlus Status Color)
	SafeMode    int          `json:"safeMode"`              // 0-4, see safe_gate.go (0 = silent)
	UseKeyring  bool         `json:"keyring,omitempty"`     // store the password in the OS keyring
	SSH         db.SSHConfig `json:"ssh,omitempty"`         // optional SSH bastion tunnel
}

// ResolvePassword fills Password from the OS keyring when the JSON copy is
// empty (keyring-stored connections).
func (c *Connection) ResolvePassword() {
	if c.Password != "" || !c.UseKeyring {
		return
	}
	if v, ok := KeyringGet(c.Name); ok {
		c.Password = v
	}
}

// Params converts the saved connection into driver dial parameters.
func (c *Connection) Params() db.ConnectParams {
	return db.ConnectParams{
		Name:     c.Name,
		Host:     c.Host,
		Port:     c.Port,
		User:     c.User,
		Password: c.Password,
		Database: c.Database,
	}
}

// Fingerprint identifies a connection for the session pool: same engine,
// host/port/user/database, credentials, and SSH settings map to the same
// cached session. Two distinct connections (or a changed password) never share
// a session.
//
// Two properties matter here, because the result is a map key that may end up
// in a log line or a pprof dump:
//   - The password is hashed, never embedded. A plaintext join would put the
//     secret into any key that gets printed.
//   - Every field is length-prefixed, so a value containing the separator
//     cannot forge a collision: "user=a|b, db=c" and "user=a, db=b|c" would
//     otherwise hash to the same key.
func (c Connection) Fingerprint() string {
	s := c.SSH
	var b strings.Builder
	write := func(parts ...string) {
		for _, p := range parts {
			b.WriteString(strconv.Itoa(len(p)))
			b.WriteByte(':')
			b.WriteString(p)
			b.WriteByte('|')
		}
	}
	write("v2", c.Driver, c.Host, c.Port, c.User, c.Database)
	// The credential enters as a fixed-width digest: same password → same
	// session (that is the point of the fingerprint), different password →
	// different key, and the secret itself never appears in the key.
	sum := sha256.Sum256([]byte(c.Password))
	write("pw", hexDigest(sum[:]))
	write("ssh", strconv.FormatBool(s.Enabled), s.Host, s.Port, s.User, s.AuthMode)
	return b.String()
}

// Dial opens a live session for a saved connection using the driver registry
// (built-in MySQL or a discovered plugin). When the connection enables an SSH
// tunnel, the session is opened through a host-side local forward so the
// database driver connects to 127.0.0.1:<localPort>.
//
// Sessions are returned through the global session pool, so re-opening a
// recently used connection reuses the underlying (plugin/SSH) session instead
// of reconnecting; Close() on the returned session releases it back to the
// pool rather than disconnecting.
func Dial(c Connection) (db.Session, error) {
	c.ResolvePassword()
	d, ok := db.Driver(c.Driver)
	if !ok {
		return nil, fmt.Errorf("no driver registered for %q (plugin missing?)", c.Driver)
	}
	cp := c.Params()
	fp := c.Fingerprint()
	open := func() (db.Session, error) {
		if c.SSH.Enabled {
			t, err := db.OpenTunnel(c.SSH, c.Host, c.Port)
			if err != nil {
				return nil, err
			}
			cp.Host = "127.0.0.1"
			cp.Port = strconv.Itoa(t.LocalPort())
			sess, err := d.Connect(cp)
			if err != nil {
				t.Close()
				return nil, err
			}
			return db.NewTunneledSession(sess, t), nil
		}
		return d.Connect(cp)
	}
	return db.DefaultPool.Get(fp, open)
}

// ConfigDir is the config root for connections.json, history.jsonl and the
// other per-user files.
func ConfigDir() string {
	// Test/portable override: point the whole config (connections.json, keyring
	// salt, logs) at a scratch dir. Unset in normal runs → the user config dir.
	if d := os.Getenv("FYNEQUERY_CONFIG_DIR"); d != "" {
		return d
	}
	base, err := os.UserConfigDir()
	if err != nil {
		base = "."
	}
	return filepath.Join(base, "fynequery")
}

// ConnectionsPath is where connections.json lives.
func ConnectionsPath() string { return filepath.Join(ConfigDir(), "connections.json") }

// Load reads the saved connections; a missing file yields an empty list, a
// corrupt file is reported but not fatal.
func Load() ([]Connection, error) {
	raw, err := os.ReadFile(ConnectionsPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var conns []Connection
	if err := json.Unmarshal(raw, &conns); err != nil {
		return nil, fmt.Errorf("parse %s: %w", ConnectionsPath(), err)
	}
	return conns, nil
}

// Save writes conns atomically and keeps one redacted generation in .bak.
func Save(conns []Connection) error {
	if err := os.MkdirAll(ConfigDir(), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(conns, "", "  ")
	if err != nil {
		return err
	}
	// Keep one generation of the file around: if this write (or a later
	// reader) produces something unusable, the user can recover the previous
	// connection list from connections.json.bak instead of losing everything.
	//
	// The backup is written with passwords stripped. Keeping the previous
	// generation verbatim would leave a plaintext snapshot on disk even after
	// the user enables the keyring — the very secret the JSON copy is
	// promised to keep out (see Upsert: "JSON keeps only the flag, not the
	// secret"). A .bak is for recovering the connection list (names, hosts,
	// users, options), never for recovering secrets; a recovered connection
	// simply asks for its password again.
	if old, err := os.ReadFile(ConnectionsPath()); err == nil {
		if redacted, rerr := redactPasswords(old); rerr == nil {
			_ = os.WriteFile(ConnectionsPath()+".bak", redacted, 0o600)
		}
		// An unparseable previous generation is not worth backing up: it
		// cannot be restored anyway, and copying it verbatim is exactly the
		// plaintext-leak path this avoids.
	}
	// tmp + rename 原子写：connections.json 是最关键的状态文件（丢它 = 全部
	// 连接丢失），崩溃/断电时直接 WriteFile 会留下半个文件。同仓的 history /
	// editjournal / ssh 都用这一纪律，这里是最后一个漏网的。
	tmp := ConnectionsPath() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, ConnectionsPath())
}

// redactPasswords returns the connection file with every secret field cleared,
// for the backup copy. Three secrets live in a connection entry, not one: the
// database password, the SSH password and the SSH key passphrase. Missing the
// last two would leave a bastion credential recoverable from .bak — the same
// leak the database password fix closed.
//
// The keyring flag and the key path are preserved: a restored entry still
// knows where its secret lives and which key it used, it just does not carry
// the secret itself.
func redactPasswords(raw []byte) ([]byte, error) {
	var conns []Connection
	if err := json.Unmarshal(raw, &conns); err != nil {
		return nil, err
	}
	for i := range conns {
		conns[i].Password = ""
		conns[i].SSH.Password = ""
		conns[i].SSH.KeyPassphrase = ""
	}
	return json.MarshalIndent(conns, "", "  ")
}

// Upsert inserts or updates by name and persists. When UseKeyring is set and
// a password is present, the password is moved to the OS keyring and the JSON
// copy is emptied.
func Upsert(c Connection) error {
	if c.UseKeyring && KeyringAvailable() && c.Password != "" {
		if err := KeyringSet(c.Name, c.Password); err != nil {
			return fmt.Errorf("keyring: %w", err)
		}
		c.Password = "" // JSON keeps only the flag, not the secret
	} else if c.UseKeyring && !KeyringAvailable() {
		// A connection imported from a platform with a keyring set the flag, but
		// here there is no keyring: fall back to plaintext storage and clear the
		// flag so we never claim the secret is protected when it is not.
		c.UseKeyring = false
	}
	conns, err := Load()
	if err != nil {
		// A corrupt file must not turn into "no saved connections": saving on
		// top of that would wipe every stored connection. Surface the error
		// and leave the file (and its .bak) untouched.
		return fmt.Errorf("load saved connections: %w", err)
	}
	replaced := false
	for i := range conns {
		if conns[i].Name == c.Name {
			conns[i] = c
			replaced = true
			break
		}
	}
	if !replaced {
		conns = append(conns, c)
	}
	return Save(conns)
}

// Delete removes the connection by name and clears its keyring secret.
func Delete(name string) error {
	conns, err := Load()
	if err != nil {
		return err
	}
	out := conns[:0]
	for _, c := range conns {
		if c.Name != name {
			out = append(out, c)
		}
	}
	if err := Save(out); err != nil {
		return err
	}
	_ = KeyringDelete(name) // best effort: orphaned creds are harmless
	return nil
}

// StatusColorPresets are the connection status colours (TablePlus "Status
// Color"): a dot/ribbon accent that separates production from sandbox.
var StatusColorPresets = map[string]string{
	"None":   "",
	"Green":  "#4CAF50",
	"Orange": "#FF9800",
	"Red":    "#E53935",
	"Blue":   "#2F7BD9",
	"Purple": "#9C27B0",
	"Grey":   "#9E9E9E",
}

// StatusColorNames is the ordered preset list for the connection form.
var StatusColorNames = []string{"None", "Green", "Orange", "Red", "Blue", "Purple", "Grey"}

// StatusColorHex resolves the connection's preset to a hex colour, "" for
// "None"/unset (and unknown names, e.g. old custom presets).
func (c *Connection) StatusColorHex() string {
	if h, ok := StatusColorPresets[c.StatusColor]; ok {
		return h
	}
	return ""
}
