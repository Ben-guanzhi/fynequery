package main

// KV 键视图(建议⑥): Redis 会话的数据页退出"表形伪装"——结构/索引 segment、
// Filter/Columns/≡ 按钮、列结构详情全部退场,换上键元数据与键专用占位符。

import (
	"strings"
	"testing"

	"fyne.io/fyne/v2/test"
	"time"

	"fyne.io/fyne/v2/widget"

	"fynequery/db"
)

func TestKVDetailsFields(t *testing.T) {
	// 永不过期: HasTTL=false
	fs := kvDetailsFields("myhash", &db.KeyMeta{Kind: "hash"}, 128, nil, nil, nil)
	if got := fieldText(t, fs, "类型"); got != "hash" {
		t.Fatalf("类型 = %q, want hash", got)
	}
	if got := fieldText(t, fs, "TTL"); got != "永不过期" {
		t.Fatalf("TTL = %q, want 永不过期", got)
	}
	if got := fieldText(t, fs, "元素数(本窗口)"); got != "128" {
		t.Fatalf("元素数 = %q, want 128", got)
	}
	if got := fieldText(t, fs, "键"); got != "myhash" {
		t.Fatalf("键 = %q, want myhash", got)
	}

	// 有 TTL: 剩余时长可读
	fs = kvDetailsFields("k", &db.KeyMeta{Kind: "string", HasTTL: true, TTL: 90 * time.Second}, 1, nil, nil, nil)
	if got := fieldText(t, fs, "TTL"); got != "剩余 1m30s" {
		t.Fatalf("TTL = %q, want 剩余 1m30s", got)
	}

	// HasTTL 且剩余 0: 已过期
	fs = kvDetailsFields("k", &db.KeyMeta{Kind: "string", HasTTL: true, TTL: 0}, 0, nil, nil, nil)
	if got := fieldText(t, fs, "TTL"); got != "已过期" {
		t.Fatalf("TTL = %q, want 已过期", got)
	}

	// 元数据未取到: 类型未知但界面不留空
	fs = kvDetailsFields("k", nil, 0, nil, nil, nil)
	if got := fieldText(t, fs, "类型"); got != "未知" {
		t.Fatalf("类型 = %q, want 未知", got)
	}
	if got := fieldText(t, fs, "TTL"); got != "永不过期" {
		t.Fatalf("TTL = %q, want 永不过期", got)
	}
}

func fieldText(t *testing.T, fs []detailsField, name string) string {
	t.Helper()
	for _, f := range fs {
		if f.Name == name {
			if f.Value == nil {
				return "<nil>"
			}
			return *f.Value
		}
	}
	t.Fatalf("field %q missing", name)
	return ""
}

// TestQueryPlaceholderRedis 命令面板: Redis 会话的编辑器占位符教的是命令而非 SQL。
func TestQueryPlaceholderRedis(t *testing.T) {
	if p := queryPlaceholder("redis"); !strings.Contains(p, "Redis") || strings.Contains(p, "SELECT id, name") {
		t.Fatalf("redis placeholder = %q, want a command example", p)
	}
	if p := queryPlaceholder("mysql"); !strings.Contains(p, "SELECT id, name") {
		t.Fatalf("sql placeholder = %q, want the SQL example", p)
	}
}

// keyAdminFakeSession is the smallest session satisfying Caps.KV (KeyAdmin);
// kvMode keys off the session capability rather than the driver name string.
type keyAdminFakeSession struct{ fakeSession }

func (keyAdminFakeSession) KeyMeta(string) (db.KeyMeta, error)    { return db.KeyMeta{}, nil }
func (keyAdminFakeSession) DeleteKey(string) error                { return nil }
func (keyAdminFakeSession) RenameKey(string, string) error        { return nil }
func (keyAdminFakeSession) SetKeyTTL(string, time.Duration) error { return nil }

// TestKVChromeHiddenForRedis 专用键视图: KV 会话的数据页隐藏结构/索引 segment
// 与 SQL 专属按钮(Filter/Columns/≡),退回 SQL 连接时全部恢复。
func TestKVChromeHiddenForRedis(t *testing.T) {
	ws := newTabHarness()
	ws.pageMarkBtn = newFlatButton("≡")
	ws.columnsBtn = newFlatButton("Columns")
	ws.prevBtn = newFlatButton("‹")
	ws.nextBtn = newFlatButton("›")
	// 生产代码在 buildBottomBar 构建删除键按钮;测试里手工补齐,否则断言空指针。
	ws.deleteKeyBtn = newFlatButton("删除键")
	tab := &dataTableTab{name: "mykey"}
	tab.grid = newDataTable(emptyTableData(), ws.status)
	ws.dataTabs = append(ws.dataTabs, tab)

	// SQL 连接:完整 chrome 可见。
	ws.conn.Driver = "mysql"
	ws.setSession(&fakeSession{})
	ws.applyDataTab(tab)
	if !ws.segment.Visible() {
		t.Fatal("SQL data view must show the segment control")
	}
	if !ws.filterBtn.Visible() || !ws.columnsBtn.Visible() || !ws.pageMarkBtn.Visible() {
		t.Fatal("SQL data view must show Filter/Columns/≡")
	}
	if !ws.prevBtn.Visible() || !ws.nextBtn.Visible() {
		t.Fatal("SQL data view must show paging controls")
	}
	if ws.deleteKeyBtn.Visible() {
		t.Fatal("SQL data view must not show 删除键")
	}

	// Redis:伪装退场（用实现 KeyAdmin 的会话，而非仅改驱动名）。
	ws.conn.Driver = "redis"
	ws.setSession(&keyAdminFakeSession{})
	ws.applyDataTab(tab)
	if ws.segment.Visible() {
		t.Fatal("KV keys must not show the Structure/Indexes segments")
	}
	if ws.filterBtn.Visible() || ws.columnsBtn.Visible() || ws.pageMarkBtn.Visible() {
		t.Fatal("KV keys must not show SQL-only buttons")
	}
	if ws.prevBtn.Visible() || ws.nextBtn.Visible() {
		t.Fatal("KV keys must hide SQL offset paging controls")
	}
	if !ws.deleteKeyBtn.Visible() {
		t.Fatal("KV keys must show 删除键")
	}
	if tab.segIdx != 0 {
		t.Fatalf("KV view must pin to the Data segment, segIdx = %d", tab.segIdx)
	}

	// 切回 SQL 连接:chrome 恢复。
	ws.conn.Driver = "mysql"
	ws.setSession(&fakeSession{})
	ws.applyDataTab(tab)
	if !ws.segment.Visible() || !ws.filterBtn.Visible() || !ws.prevBtn.Visible() || !ws.nextBtn.Visible() {
		t.Fatal("switching back to SQL must restore the chrome")
	}
	if ws.deleteKeyBtn.Visible() {
		t.Fatal("switching back to SQL must hide 删除键")
	}
}

// TestKVModeDriverMetadataFallback 连接建立前的 chrome 用 DriverInfo 的 KV
// 元数据判定存储形态，而不是在 UI 层比较驱动名字符串。
func TestKVModeDriverMetadataFallback(t *testing.T) {
	ws := &workspace{conn: Connection{Driver: "redis"}}
	if !ws.kvMode() {
		t.Fatal("redis driver metadata must report KV before a session exists")
	}
	ws.conn.Driver = "mysql"
	if ws.kvMode() {
		t.Fatal("mysql driver metadata must not report KV")
	}
}

// TestDeleteActiveKeyGuards 删除键的守卫: 非 KV 连接与空数据页都直接返回,
// 不 panic、不弹确认框。
func TestDeleteActiveKeyGuards(t *testing.T) {
	ws := newTabHarness()
	ws.conn.Driver = "mysql"
	ws.deleteActiveKey() // 非 KV: no-op

	ws.conn.Driver = "redis"
	ws.activeData = nil
	ws.deleteActiveKey() // 无数据页: no-op
}

// TestTTLParseSeconds 钉住 TTL 输入解析: 裸秒数、Go 时长拼写、0(永不过期)
// 都接受;负数、垃圾、非正时长报错。
func TestTTLParseSeconds(t *testing.T) {
	ok := map[string]int64{
		"30": 30, "0": 0, "  45  ": 45,
		"30s": 30, "5m": 300, "1h30m": 5400, "90": 90,
	}
	for in, want := range ok {
		got, err := ttlParseSeconds(in)
		if err != nil || got != want {
			t.Errorf("ttlParseSeconds(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"-5", "abc", "", "1h30m ago"} {
		if _, err := ttlParseSeconds(in); err == nil {
			t.Errorf("ttlParseSeconds(%q) = nil error, want failure", in)
		}
	}
}

// TestHistoryFuzzySearch 历史面板的模糊搜索: 空词返回全部(newest first),
// 关键词走 dbcore/fuzzy 折叠子序列匹配(sel 命中两条 SELECT、hget 命中 HGETALL)。
func TestHistoryFuzzySearch(t *testing.T) {
	t.Setenv("FYNEQUERY_CONFIG_DIR", t.TempDir())
	s := newSidebar(nil, nil)
	s.appendHistory("SELECT * FROM users", "")
	s.appendHistory("HGETALL myhash", "")
	s.appendHistory("SELECT * FROM orders", "")
	body := s.body
	body.historySearch = widget.NewEntry()

	all := body.filteredHistory()
	if len(all) != 3 || all[0].Stmt != "SELECT * FROM orders" || all[2].Stmt != "SELECT * FROM users" {
		t.Fatalf("empty term must return all newest-first, got %v", all)
	}

	body.historySearch.SetText("sel")
	got := body.filteredHistory()
	if len(got) != 2 || got[0].Stmt != "SELECT * FROM orders" || got[1].Stmt != "SELECT * FROM users" {
		t.Fatalf("fuzzy 'sel' = %v, want the two SELECTs newest-first", got)
	}

	body.historySearch.SetText("hget")
	got = body.filteredHistory()
	if len(got) != 1 || got[0].Stmt != "HGETALL myhash" {
		t.Fatalf("fuzzy 'hget' = %v, want only HGETALL", got)
	}

	body.historySearch.SetText("zzz-no-match")
	if got := body.filteredHistory(); len(got) != 0 {
		t.Fatalf("no-match term = %v, want empty", got)
	}
}

// kvDelFakeSession 在 fakeSession 之上补 ValueDeleter 能力,并记录删除调用。
type kvDelFakeSession struct {
	fakeSession
	deleted []db.ValueEdit
}

func (k *kvDelFakeSession) DeleteValue(e db.ValueEdit) error {
	k.deleted = append(k.deleted, e)
	return nil
}

// TestPrepGridWiresKVDelete 值网格右键"删除元素"的接线: 具备 ValueDeleter 的
// KV 会话接通 onKVDelete,SQL 会话保持 nil(右键菜单不出现该项)。
func TestPrepGridWiresKVDelete(t *testing.T) {
	ws := newTabHarness()
	ws.conn.Driver = "redis"
	del := &kvDelFakeSession{}
	ws.sess = del
	g := newDataTable(emptyTableData(), ws.status)
	ws.prepGrid(g)
	if g.onKVDelete == nil {
		t.Fatal("a KV session with ValueDeleter must wire onKVDelete")
	}

	// SQL 会话(fakeSession 无 ValueDeleter): 不接 onKVDelete。
	ws2 := newTabHarness()
	ws2.conn.Driver = "mysql"
	ws2.sess = &fakeSession{}
	g2 := newDataTable(emptyTableData(), ws2.status)
	ws2.prepGrid(g2)
	if g2.onKVDelete != nil {
		t.Fatal("a SQL session must not wire onKVDelete")
	}
}

// kvFakeSession 在 fakeSession 之上补 KeyPager 能力,让 finishRun 的键清单
// 刷新路径无需真实 Redis 即可被测。
type kvFakeSession struct {
	fakeSession
}

func (kvFakeSession) MoreKeys() bool                   { return false }
func (kvFakeSession) LoadMoreKeys() (int, bool, error) { return 0, false, nil }

// TestFinishRunReloadsKVInventory 双模式的联动: KV 会话的命令跑完必须刷新侧栏
// 键清单(SET/RENAME/DEL 会改键空间),SQL 会话则不动(DML 不改表清单)。
func TestFinishRunReloadsKVInventory(t *testing.T) {
	a := test.NewApp()
	w := a.NewWindow("kv")
	fired := false
	qp := newQueryPane(w, Connection{Driver: "redis"}, &keyAdminFakeSession{}, nil)
	qp.CreateRenderer() // builds runBtn etc. that finishRun touches
	qp.onKeysChanged = func() { fired = true }
	qp.finishRun()
	if !fired {
		t.Fatal("a KV run must refresh the sidebar key inventory")
	}

	fired = false
	qp2 := newQueryPane(w, Connection{Driver: "mysql"}, &fakeSession{}, nil)
	qp2.CreateRenderer()
	qp2.onKeysChanged = func() { fired = true }
	qp2.finishRun()
	if fired {
		t.Fatal("a SQL run must not reload the key inventory")
	}
}

// TestSidebarKVFuzzySearch 键清单模糊搜索: 纯文本本地子序列匹配(usr 命中
// user:1/2),含 glob 元字符的词走服务端 MATCH 且命中原样保留(不被本地过滤清空)。
func TestSidebarKVFuzzySearch(t *testing.T) {
	test.NewApp()
	s := newSidebar(nil, nil)
	s.kv = true
	s.setInventory([]TableInfo{
		{Name: "user:1", Kind: "table"},
		{Name: "user:2", Kind: "table"},
		{Name: "myhash", Kind: "hash"},
	}, "0")
	test.WidgetRenderer(s)

	// 纯文本: 本地模糊(子序列)过滤已加载的键。
	s.search.SetText("usr")
	s.applyFilter()
	if len(s.filtered) != 2 {
		t.Fatalf("fuzzy 'usr' = %v, want user:1 + user:2", s.filtered)
	}

	// glob: 服务端 MATCH,命中原样保留(本地不过滤,否则被清空)。
	s.search.SetText("user:*")
	s.applyFilter()
	if len(s.filtered) != 3 {
		t.Fatalf("glob must survive verbatim, got %v", s.filtered)
	}

	// 无匹配: 空列表。
	s.search.SetText("zzz")
	s.applyFilter()
	if len(s.filtered) != 0 {
		t.Fatalf("no-match = %v, want empty", s.filtered)
	}
}

// TestHistoryConnAttribution 连接归属: 历史条目记录执行它的连接,详情列表显示
// [conn] 前缀,模糊搜索可按连接名命中(跨连接全局历史的可用性核心)。
func TestHistoryConnAttribution(t *testing.T) {
	t.Setenv("FYNEQUERY_CONFIG_DIR", t.TempDir())
	s := newSidebar(nil, nil)
	s.appendHistory("SELECT 1", "dev")
	s.appendHistory("HGETALL k", "cache")
	body := s.body
	body.historySearch = widget.NewEntry()

	recs := body.filteredHistory()
	if len(recs) != 2 || recs[0].Conn != "cache" || recs[1].Conn != "dev" {
		t.Fatalf("recs = %+v, want cache newest-first then dev", recs)
	}

	// 按连接名模糊命中(跨连接筛选)。
	body.historySearch.SetText("cache")
	got := body.filteredHistory()
	if len(got) != 1 || got[0].Conn != "cache" {
		t.Fatalf("fuzzy on conn = %v, want only cache", got)
	}

	// 持久化往返保留连接归属。
	path := commandHistoryPath()
	if err := saveCommandHistory(path, s.history); err != nil {
		t.Fatal(err)
	}
	loaded := loadCommandHistory()
	// Storage order mirrors the in-memory slice (oldest appended last), and only the
	// DISPLAY reverses it — filteredHistory walks backwards. Asserting newest-first
	// here would demand a load-time reversal that nothing else needs, and would then
	// disagree with s.history after a restart.
	if len(loaded) != 2 || loaded[0].Conn != "dev" || loaded[1].Conn != "cache" {
		t.Fatalf("persisted conns = %+v", loaded)
	}
}

// TestSidebarKVFuzzyZeroMatchKeepsLoadMore 大键空间的关键联动: 模糊搜索在已加载页
// 0 命中时,只要还有可加载的键页,树(含"加载更多键…"行)必须保持可见——否则
// "无匹配"文本会替换整棵树,用户无法加载更多键来继续搜索。键空间耗尽后才显示
// "无匹配"死胡同。
func TestSidebarKVFuzzyZeroMatchKeepsLoadMore(t *testing.T) {
	test.NewApp()
	s := newSidebar(nil, nil)
	s.kv = true
	s.moreKeys = true
	s.setInventory([]TableInfo{{Name: "a", Kind: "table"}}, "0")
	test.WidgetRenderer(s)

	s.search.SetText("zzz") // 已加载页 0 命中
	if txt, show := s.treeStatusText(); show {
		t.Fatalf("0-match KV search with more keys must keep the tree visible, got %q", txt)
	}

	// 键空间耗尽(无更多键页): "无匹配"死胡同是正确的。
	s.moreKeys = false
	if _, show := s.treeStatusText(); !show {
		t.Fatal("0-match KV search with no more keys should show 无匹配")
	}
}
