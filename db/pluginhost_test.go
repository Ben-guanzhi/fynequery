package db

// End-to-end test of the plugin host against the fakeplugin executable
// (db/testdata/fakeplugin): spawn, handshake, open/tables/columns/query
// round trips, plus failure paths. No real database involved.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Ben-guanzhi/dbcore"

	"fynequery/proto"
)

// writeTestManifest writes a manifest.json beside exe covering code with the
// exe's real SHA-256 (and the given capabilities).
func writeTestManifest(t *testing.T, exe, code string, caps ...string) {
	t.Helper()
	if caps == nil {
		caps = []string{}
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatalf("read exe: %v", err)
	}
	sum := sha256.Sum256(data)
	m := map[string]any{"plugins": []map[string]any{{
		"code": code, "version": "test", "capabilities": caps,
		"sha256": hex.EncodeToString(sum[:]),
	}}}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(filepath.Dir(exe), pluginManifestFile), b, 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
}

// buildFakePlugin compiles the testdata plugin into dir and returns its path.
func buildFakePlugin(t *testing.T) string {
	t.Helper()
	// Tests run with cwd = db/, so the testdata package path is direct.
	exe := filepath.Join(t.TempDir(), "fq-plugin-fake.exe")
	cmd := exec.Command("go", "build", "-o", exe, "./testdata/fakeplugin")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build fakeplugin: %v\n%s", err, out)
	}
	writeTestManifest(t, exe, "fake")
	return exe
}

func TestPluginEndToEnd(t *testing.T) {
	exe := buildFakePlugin(t)

	p, err := spawnPlugin(exe)
	if err != nil {
		t.Fatalf("spawnPlugin: %v", err)
	}
	defer p.kill()

	if got := p.Info(); got.Code != "fake" || got.Name != "FakeDB" || !got.Plugin {
		t.Fatalf("Info = %+v", got)
	}

	sess, err := p.Connect(proto.ConnectParams{Name: "t1", Host: "localhost", Database: "db"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	if got := sess.Server(); got != "FakeDB 1.2.3" {
		t.Fatalf("Server = %q", got)
	}

	objs, err := sess.Tables()
	if err != nil || len(objs) != 2 || objs[0].Name != "alpha" || objs[0].Rows != 42 {
		t.Fatalf("Tables = %+v, err %v", objs, err)
	}

	cols, err := sess.Columns("alpha")
	if err != nil || len(cols) != 2 || cols[0].Key != "PK" {
		t.Fatalf("Columns = %+v, err %v", cols, err)
	}

	res, err := sess.Query("SELECT 1", 10)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if res.DurationMS < 0 {
		t.Fatalf("unexpected negative duration %d", res.DurationMS)
	}
	// The NULL must survive the pipe as a NULL and the empty string as an
	// empty string: on the old all-string wire the two were the same value,
	// which is exactly what the tagged cell form fixes. Asserted end to end
	// through the spawned plugin process, the wire, and the host's conversion.
	if len(res.Rows) != 3 || res.Rows[1][0].Kind != "null" {
		t.Fatalf("NULL did not survive the wire: %+v", res.Rows)
	}
	if res.Rows[2][0].Kind != "text" || res.Rows[2][0].Text != "" {
		t.Fatalf("empty string did not survive the wire: %+v", res.Rows[2])
	}
	ui := res.StringRows()
	if ui[1][0] != nil {
		t.Fatalf("NULL rendered as %q, want nil", *ui[1][0])
	}
	if ui[2][0] == nil || *ui[2][0] != "" {
		t.Fatalf("empty string rendered as %v, want an empty string", ui[2][0])
	}

	// Plain first-page browse still uses plain browse.
	if _, err := sess.Browse(BrowseOptions{Table: "alpha", Limit: 5}); err != nil {
		t.Fatalf("Browse: %v", err)
	}
	// Structured browse goes through browsePage and delivers Schema/Offset/Where.
	if !Capabilities(sess).BrowsePage {
		t.Fatal("fakeplugin advertises FeatureBrowsePage; Caps.BrowsePage must be true")
	}
	bres, err := sess.Browse(BrowseOptions{Table: "alpha", Schema: "public", Offset: 10, Where: "id > 3"})
	if err != nil {
		t.Fatalf("structured Browse: %v", err)
	}
	got := bres.StringRows()
	if len(got) != 1 || *got[0][0] != "alpha" || *got[0][1] != "public" || *got[0][2] != "id > 3" {
		t.Fatalf("structured Browse echoed rows = %+v", got)
	}

	// A legacy plugin without FeatureBrowsePage rejects Offset locally with
	// ErrNotSupported instead of silently dropping Offset via plain browse.
	sess.(*remoteSession).p.features = nil
	if c := Capabilities(sess); c.BrowsePage || c.Schema || c.Paging || c.Filter {
		t.Fatalf("clearing plugin features must drop structured page caps, got %+v", c)
	}
	if _, err := sess.Browse(BrowseOptions{Table: "alpha", Offset: 10}); !errors.Is(err, dbcore.ErrNotSupported) {
		t.Fatalf("legacy Offset browse err = %v, want ErrNotSupported", err)
	}
}

func TestPluginConnectFailure(t *testing.T) {
	exe := buildFakePlugin(t)

	p, err := spawnPlugin(exe)
	if err != nil {
		t.Fatalf("spawnPlugin: %v", err)
	}
	defer p.kill()

	if _, err := p.Connect(proto.ConnectParams{Name: "t", Host: "boom"}); err == nil {
		t.Fatal("expected connect error for host 'boom', got nil")
	}
	// The plugin must still be usable after a failed open.
	sess, err := p.Connect(proto.ConnectParams{Name: "t", Host: "ok"})
	if err != nil {
		t.Fatalf("Connect after failure: %v", err)
	}
	sess.Close()
}

func TestPluginUnknownMethod(t *testing.T) {
	exe := buildFakePlugin(t)

	p, err := spawnPlugin(exe)
	if err != nil {
		t.Fatalf("spawnPlugin: %v", err)
	}
	defer p.kill()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = p.call(ctx, "nope", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "unknown method") {
		t.Fatalf("expected unknown-method error, got %v", err)
	}
	if !errors.Is(err, dbcore.ErrNotSupported) {
		t.Fatalf("unknown-method error must match dbcore.ErrNotSupported, got %v", err)
	}
}

// TestNormalizePluginErr pins legacy plain-text mapping and pass-through of
// ordinary query errors (a query error mentioning "unknown" is not "unknown method").
func TestNormalizePluginErr(t *testing.T) {
	legacy := errors.New(`unknown method "cancel"`)
	got := normalizePluginErr(legacy)
	if !errors.Is(got, dbcore.ErrNotSupported) || !strings.Contains(got.Error(), "unknown method") {
		t.Fatalf("legacy unknown method not normalized: %v", got)
	}
	plain := errors.New("column unknown_col does not exist")
	if normalizePluginErr(plain) != plain {
		t.Fatal("ordinary errors must pass through unchanged")
	}
	if normalizePluginErr(nil) != nil {
		t.Fatal("nil error must stay nil")
	}
}

func TestDiscoverySkipsMissingDirs(t *testing.T) {
	DiscoverPlugins(filepath.Join(os.TempDir(), "definitely-not-here-42"))
	// The built-in mysql driver must remain registered regardless.
	if _, ok := Driver("mysql"); !ok {
		t.Fatal("mysql driver missing after discovery")
	}
}

func TestRemoteSessionTransactions(t *testing.T) {
	exe := buildFakePlugin(t)
	p, err := spawnPlugin(exe)
	if err != nil {
		t.Fatalf("spawnPlugin: %v", err)
	}
	defer p.kill()

	sess, err := p.Connect(proto.ConnectParams{Name: "tx", Host: "localhost", Database: "db"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	rs, ok := sess.(*remoteSession)
	if !ok {
		t.Fatalf("Connect returned %T, want *remoteSession", sess)
	}

	tx, ok := AsTransactional(sess)
	if !ok {
		t.Fatal("remoteSession should satisfy Transactional via AsTransactional")
	}
	if tx.InTransaction() {
		t.Fatal("session should not start in a transaction")
	}

	if err := tx.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if !tx.InTransaction() {
		t.Fatal("InTransaction should be true after Begin")
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if tx.InTransaction() {
		t.Fatal("InTransaction should be false after Commit")
	}

	if err := tx.Begin(); err != nil {
		t.Fatalf("Begin (2): %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if tx.InTransaction() {
		t.Fatal("InTransaction should be false after Rollback")
	}

	// Closing with a transaction open must not error (it rolls back internally).
	if err := tx.Begin(); err != nil {
		t.Fatalf("Begin (3): %v", err)
	}
	rs.Close()
	if tx.InTransaction() {
		t.Fatal("Close should roll back and clear the transaction flag")
	}
}

func TestRemoteSessionQueryStream(t *testing.T) {
	exe := buildFakePlugin(t)
	p, err := spawnPlugin(exe)
	if err != nil {
		t.Fatalf("spawnPlugin: %v", err)
	}
	defer p.kill()

	sess, err := p.Connect(proto.ConnectParams{Name: "stream", Host: "localhost", Database: "db"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	st, ok := AsStreamer(sess)
	if !ok {
		t.Fatal("remoteSession should satisfy Streamer via AsStreamer")
	}

	var cols []proto.ColumnInfo
	var got []string
	frames := 0
	final, err := st.QueryStream("SELECT n", 2, func(c []proto.ColumnInfo, rows [][]*string) (bool, error) {
		frames++
		if len(c) > 0 {
			cols = c
		}
		for _, r := range rows {
			got = append(got, *r[0])
		}
		return true, nil
	})
	if err != nil {
		t.Fatalf("QueryStream: %v", err)
	}
	if frames != 2 {
		t.Fatalf("got %d frames, want 2", frames)
	}
	if len(cols) != 1 || cols[0].Name != "n" {
		t.Fatalf("columns = %+v", cols)
	}
	if strings.Join(got, ",") != "1,2,3" {
		t.Fatalf("rows = %v, want 1,2,3", got)
	}
	if final.DurationMS != 1 {
		t.Fatalf("terminal duration = %d, want 1", final.DurationMS)
	}

	// Early stop: emit returning keep=false must end the stream without error.
	n := 0
	_, err = st.QueryStream("SELECT n", 2, func(c []proto.ColumnInfo, rows [][]*string) (bool, error) {
		n += len(rows)
		return false, nil // stop after the first frame
	})
	if err != nil {
		t.Fatalf("early-stop QueryStream: %v", err)
	}
	if n != 2 {
		t.Fatalf("early stop consumed %d rows, want 2", n)
	}
}

func TestRemoteSessionMetrics(t *testing.T) {
	exe := buildFakePlugin(t)
	p, err := spawnPlugin(exe)
	if err != nil {
		t.Fatalf("spawnPlugin: %v", err)
	}
	defer p.kill()

	sess, err := p.Connect(proto.ConnectParams{Name: "metrics", Host: "localhost", Database: "db"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	m, ok := AsMetricser(sess)
	if !ok {
		t.Fatal("remoteSession should satisfy Metricser via AsMetricser")
	}
	ms, err := m.Metrics()
	if err != nil {
		t.Fatalf("Metrics: %v", err)
	}
	if len(ms) != 2 || ms[0].Label != "Connections" || ms[0].Value != "7" {
		t.Fatalf("metrics = %+v", ms)
	}
}

// TestDiscoveryLazyLoading pins the lazy-loading contract: discovery registers
// a plugin from its file name alone and starts no process; the first Connect
// spawns it and the provisional display info is corrected from the plugin's
// meta call.
func TestDiscoveryLazyLoading(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "fq-plugin-lazyfake.exe")
	if out, err := exec.Command("go", "build", "-o", exe, "./testdata/fakeplugin").CombinedOutput(); err != nil {
		t.Fatalf("build fakeplugin: %v\n%s", err, out)
	}
	writeTestManifest(t, exe, "lazyfake")

	DiscoverPlugins(filepath.Dir(exe))

	d, ok := Driver("lazyfake")
	if !ok {
		t.Fatal("discovery did not register the plugin by file name")
	}
	p, ok := d.(*pluginProc)
	if !ok {
		t.Fatalf("Driver(lazyfake) = %T, want *pluginProc", d)
	}

	// Nothing spawned yet, and the provisional info is usable by the picker.
	p.mu.Lock()
	started := p.conn != nil
	p.mu.Unlock()
	if started {
		t.Fatal("discovery must not spawn the plugin process")
	}
	info := p.Info()
	if !info.Plugin || info.Code != "lazyfake" {
		t.Fatalf("provisional Info = %+v", info)
	}

	// Connect starts the process on demand and works end to end.
	sess, err := d.Connect(proto.ConnectParams{Name: "lazy", Host: "localhost", Database: "db"})
	if err != nil {
		t.Fatalf("Connect (first, spawns): %v", err)
	}
	defer sess.Close()
	defer p.kill() // release the executable so the TempDir cleanup can remove it
	if got := sess.Server(); got != "FakeDB 1.2.3" {
		t.Fatalf("Server = %q", got)
	}

	// The meta call's authoritative info has replaced the provisional one.
	info = p.Info()
	if info.Name != "FakeDB" || info.Version != "test" || info.DefaultPort != "1234" {
		t.Fatalf("Info after first start = %+v, want the meta call's values", info)
	}

	// A second dialer lookup must not re-register over it.
	if again, ok := Driver("lazyfake"); !ok || again != d {
		t.Fatal("registry lost the plugin after start")
	}
}

// TestRemoteSessionKillQueryWirePath pins the cancel protocol round trip: the
// host speaks MethodCancel through the pipe, and the fake plugin — which never
// has a statement running — answers its honest error. The full
// cancel-while-running behaviour is proven against a real statement in
// pluginkit's TestHandlerCancelAbortsRunningQuery.
func TestRemoteSessionKillQueryWirePath(t *testing.T) {
	exe := buildFakePlugin(t)
	p, err := spawnPlugin(exe)
	if err != nil {
		t.Fatalf("spawnPlugin: %v", err)
	}
	defer p.kill()

	sess, err := p.Connect(proto.ConnectParams{Name: "cancel", Host: "localhost", Database: "db"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	c, ok := AsCanceller(sess)
	if !ok {
		t.Fatal("remoteSession should satisfy Canceller via AsCanceller")
	}
	if err := c.KillQuery(); err == nil || !strings.Contains(err.Error(), "no active query") {
		t.Fatalf("KillQuery with nothing running = %v, want the plugin's no-active-query error", err)
	}
}

// TestRemoteSessionRecoversAfterRestart pins the restart semantics: a plugin
// process that died does not poison the session. The next call reaps the dead
// process, starts a fresh one, re-opens the database connection on it, and the
// session goes on — instead of erroring forever until an explicit restart.
func TestRemoteSessionRecoversAfterRestart(t *testing.T) {
	exe := buildFakePlugin(t)
	p, err := spawnPlugin(exe)
	if err != nil {
		t.Fatalf("spawnPlugin: %v", err)
	}
	defer p.kill()

	sess, err := p.Connect(proto.ConnectParams{Name: "rec", Host: "localhost", Database: "db"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	if sess.(*remoteSession).wide.Dead() {
		t.Fatal("a fresh session reports a dead connection")
	}

	// The process dies out from under the session (crash, lock-screen kill —
	// the cause is irrelevant; the kernel flags the corpse either way).
	p.mu.Lock()
	oldConn := p.conn
	p.mu.Unlock()
	if err := oldConn.Close(); err != nil {
		t.Fatalf("simulate death: %v", err)
	}
	if !sess.(*remoteSession).wide.Dead() {
		t.Fatal("session did not notice the process died")
	}
	if sess.(*remoteSession).InTransaction() {
		t.Fatal("a dead process holds no transaction")
	}
	// Closing a dead session is a no-op, not a re-establishment.
	sess.Close()

	// The next call heals: fresh process, fresh connection, same answer.
	tables, err := sess.Tables()
	if err != nil {
		t.Fatalf("Tables after restart: %v", err)
	}
	if len(tables) != 2 {
		t.Fatalf("Tables after restart = %+v, want the fake catalog", tables)
	}
	p.mu.Lock()
	newConn := p.conn
	p.mu.Unlock()
	if newConn == oldConn {
		t.Fatal("ensure did not start a new process")
	}
	if newConn.Dead() {
		t.Fatal("the restarted process reports dead")
	}

	// The wide paths recover through the same live() point: begin/commit on
	// the new connection.
	tx, ok := sess.(Transactional)
	if !ok {
		t.Fatal("remoteSession should satisfy Transactional")
	}
	if err := tx.Begin(); err != nil {
		t.Fatalf("Begin after restart: %v", err)
	}
	if !tx.InTransaction() {
		t.Fatal("Begin after restart did not open a transaction")
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit after restart: %v", err)
	}
}

// TestPluginProcessRefCount pins FQ-01: the plugin process is a broker (§6.2) —
// it lives while sessions reference it and is unloaded when the last one
// leaves. Two connections share one process and hold two references; closing
// one keeps the process, closing the last kills it.
func TestPluginProcessRefCount(t *testing.T) {
	exe := buildFakePlugin(t)
	p, err := spawnPlugin(exe)
	if err != nil {
		t.Fatalf("spawnPlugin: %v", err)
	}
	defer p.kill()

	if got := p.Sessions(); got != 0 {
		t.Fatalf("a never-connected process serves %d sessions, want 0", got)
	}
	cfg := proto.ConnectParams{Name: "rc", Host: "localhost", Database: "db"}
	s1, err := p.Connect(cfg)
	if err != nil {
		t.Fatalf("Connect 1: %v", err)
	}
	defer s1.Close()
	if got := p.Sessions(); got != 1 {
		t.Fatalf("after one Connect, sessions = %d, want 1", got)
	}
	s2, err := p.Connect(cfg)
	if err != nil {
		t.Fatalf("Connect 2: %v", err)
	}
	defer s2.Close()
	if got := p.Sessions(); got != 2 {
		t.Fatalf("after two Connects, sessions = %d, want 2", got)
	}

	// Closing one session keeps the process alive for the other.
	s1.Close()
	if got := p.Sessions(); got != 1 {
		t.Fatalf("after one Close, sessions = %d, want 1", got)
	}
	p.mu.Lock()
	conn := p.conn
	p.mu.Unlock()
	if conn == nil || conn.Dead() {
		t.Fatal("closing one session must not unload a shared plugin process")
	}

	// The last Close unloads it.
	s2.Close()
	p.mu.Lock()
	conn = p.conn
	p.mu.Unlock()
	if conn == nil || !conn.Dead() {
		t.Fatal("the last session leaving must unload the plugin process")
	}

	// Idempotent: a second Close on the same session must neither send another
	// close frame nor release another reference (closed.Swap guard + the
	// sessions>0 floor keep the count sane).
	s2.Close()
	s2.Close()
	if got := p.Sessions(); got != 0 {
		t.Fatalf("double Close must not double-release, sessions = %d", got)
	}
}

// TestSessionRebuiltAcknowledgesOnce pins the UI's FQ-02 observability surface:
// after the plugin process dies and a session self-heals onto the replacement,
// TakeRebuilt() reports true exactly once (acknowledge-on-read) — the rebuild
// notice must fire once, not on every later call. A rebuild re-opens the
// server connection, so transactions/temp tables/session variables from
// before are gone; this flag is how the user finds out.
func TestSessionRebuiltAcknowledgesOnce(t *testing.T) {
	exe := buildFakePlugin(t)
	p, err := spawnPlugin(exe)
	if err != nil {
		t.Fatalf("spawnPlugin: %v", err)
	}
	defer p.kill()

	cfg := proto.ConnectParams{Name: "rb", Host: "localhost", Database: "db"}
	s, err := p.Connect(cfg)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer s.Close()

	// A fresh session was never rebuilt — and must expose the capability.
	if o, ok := AsRebuildObserver(s); !ok || o.TakeRebuilt() {
		t.Fatal("a fresh session must expose RebuildObserver and report not-rebuilt")
	}

	// Kill the process behind the session's back; the next session call
	// self-heals via live() onto the replacement and must raise the flag.
	p.kill()
	if _, err := s.Query("SELECT 1", 10); err != nil {
		t.Fatalf("query after kill must self-heal onto the rebuilt process: %v", err)
	}
	o, ok := AsRebuildObserver(s)
	if !ok {
		t.Fatal("remoteSession must implement RebuildObserver")
	}
	if !o.TakeRebuilt() {
		t.Fatal("a session re-opened on a replacement process must report rebuilt")
	}
	if o.TakeRebuilt() {
		t.Fatal("TakeRebuilt must acknowledge exactly once (flag cleared on read)")
	}
}

// TestCancelBypassesCallGate pins the cancel path: callGate slots are held for
// a request's whole lifetime (a query can pin one for minutes), so a saturated
// gate must queue a plain call until its context expires — while the cancel
// request (callUngated) still reaches the plugin. Gated, 8 concurrent queries
// would make KillQuery's 10s deadline expire before the frame ever left the
// host: cancellation failed exactly when the user needed it.
func TestCancelBypassesCallGate(t *testing.T) {
	exe := buildFakePlugin(t)
	p, err := spawnPlugin(exe)
	if err != nil {
		t.Fatalf("spawnPlugin: %v", err)
	}
	defer p.kill()

	// Stuff every gate slot without releasing them.
	for i := 0; i < pluginMaxConcurrentCalls; i++ {
		p.callGate <- struct{}{}
	}

	// A plain call is bounded by its context and fails while the gate is full.
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	if err := p.call(ctx, proto.MethodMeta, nil, &proto.MetaResult{}); err == nil {
		cancel()
		t.Fatal("gated call must fail (context deadline) while the gate is saturated")
	}
	cancel()

	// The ungated path still reaches the plugin — the road KillQuery drives.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	var meta proto.MetaResult
	if err := p.callUngated(ctx2, proto.MethodMeta, nil, &meta); err != nil {
		cancel2()
		t.Fatalf("ungated call must bypass the saturated gate: %v", err)
	}
	cancel2()

	// Tidy up the stuffed slots before kill (kill does not need it, but a
	// blocked-gate process shutdown stays clean).
	for i := 0; i < pluginMaxConcurrentCalls; i++ {
		select {
		case <-p.callGate:
		default:
		}
	}
}

// TestUndiscoverPlugins pins FQ-03: the discovery inverse. Discovering a plugin
// and then undiscovering it must return the registry to the state where the
// plugin never existed — no registered driver, no resident process — so a hot
// update / re-scan can revert instead of leaving the old registration behind.
func TestUndiscoverPlugins(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "fq-plugin-undiscfake.exe")
	if out, err := exec.Command("go", "build", "-o", exe, "./testdata/fakeplugin").CombinedOutput(); err != nil {
		t.Fatalf("build fakeplugin: %v\n%s", err, out)
	}
	writeTestManifest(t, exe, "undiscfake")
	dir := filepath.Dir(exe)
	DiscoverPlugins(dir)

	d, ok := Driver("undiscfake")
	if !ok {
		t.Fatal("discovery did not register the plugin by file name")
	}
	p, ok := d.(*pluginProc)
	if !ok {
		t.Fatalf("Driver(undiscfake) = %T, want *pluginProc", d)
	}
	if _, err := p.Connect(proto.ConnectParams{Name: "u", Host: "localhost", Database: "db"}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer p.kill()

	if n := UndiscoverPlugins(dir); n < 1 {
		t.Fatalf("UndiscoverPlugins removed %d, want at least 1", n)
	}
	if _, ok := Driver("undiscfake"); ok {
		t.Fatal("UndiscoverPlugins must unregister the driver code")
	}
	p.mu.Lock()
	conn := p.conn
	p.mu.Unlock()
	if conn == nil || !conn.Dead() {
		t.Fatal("UndiscoverPlugins must kill the plugin process")
	}

	// A later re-scan re-registers from the (still present) executable.
	DiscoverPlugins(dir)
	if _, ok := Driver("undiscfake"); !ok {
		t.Fatal("re-scan did not re-register the plugin")
	}
	UndiscoverPlugins(dir)
}

// TestValuesOfTranslatesDefaultMarker pins 建议5's last mile on the plugin
// path: the UI's DEFAULT sentinel (db.DefaultMarker, NUL-prefixed) must leave
// valuesOf as the wire's proto.DefaultMarker, or the plugin's isDefault
// missed it and wrote the sentinel's literal bytes into the column while the
// preview claimed the column was omitted. valuesOf is the one funnel every
// DML path (UpdateRow/InsertRow/DeleteRow/ApplyChanges) passes through.
func TestValuesOfTranslatesDefaultMarker(t *testing.T) {
	plain := "plain"
	got := valuesOf(map[string]*string{
		"nil":    nil,
		"plain":  &plain,
		"marker": strp(DefaultMarker),
	})
	if got["nil"].Kind != dbcore.ValNull {
		t.Fatalf("nil must map to ValNull, got %+v", got["nil"])
	}
	if got["plain"].S != "plain" {
		t.Fatalf("plain value must pass through, got %+v", got["plain"])
	}
	if got["marker"].S != proto.DefaultMarker {
		t.Fatalf("DEFAULT marker must translate to the wire sentinel, got %q", got["marker"].S)
	}
}

func strp(s string) *string { return &s }
