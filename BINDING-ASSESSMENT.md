# fynequery 绑定接入能力评估（2026-12-01）

> 对应「实现剩余工作」中的「fynequery 消费 SDK」。用户裁定：**不接，只写能力评估文档**。
> 结论：接入 `bindings/fyneui` 与 host-sdk 部分包会造成**净降级**，违背 §3.2「绑定层只做渲染映射、
> 保留产品差异化」的原则。

## 涉及层级

L2（host-sdk）+ L3（bindings/fyneui）+ L4（fynequery）。本次为评估文档，不改代码。

---

## 一、为什么是净降级

### 1. fyneui 绑定能力弱于 fynequery 现有实现

| 能力 | `bindings/fyneui/gridmap.go` | fynequery 自有实现 |
|---|---|---|
| kind 覆盖 | 5 种（null/string/int/bool/other） | 8 种（含 float/blob/time/decimal），`proto/kernel.go:147-163` |
| 文本格式化 | 简单 `formatInt` + `String` 直取 | `proto.CellText`（`proto/kernel.go:331-359`）做完整类型化格式 |
| 编辑态 | `CellModel.Editable` 恒 false，无赋值路径 | dirty map + 就地编辑（`grid.go:1556-1562`） |
| NULL 显示 | `IsNull` bool | NULL 斜体渲染（`grid.go:1574-1590`） |
| Query Magics 着色 | 无 | 有（`grid.go:1574-1590`） |
| 列类型着色 | 无 | colMeta 分支（`grid.go:1665-1729`） |
| 虚拟滚动 | 无 | rowsWidget 虚拟行窗（`grid.go:1099-1272`） |

若把渲染切到 `fyneui.MapRow`，会丢失上述 6 项差异化能力。正确做法本应是「扩展 fyneui 到覆盖
fynequery 全部语义」，但那等于把产品逻辑搬进 L3 绑定，违反分层约束。

### 2. host-sdk 可接的包，要么语义不匹配，要么没有调用点

| host-sdk 包 | fynequery 现状 | 接入判断 |
|---|---|---|
| `filters` | 自写 `buildCondition`（`filter.go:170-201`）已直接调 `dbcore/sqltext.QuotedLiteral` | 语义等价，薄转发**收益近零** |
| `changes` | DML 用**参数化绑定**（`pluginkit/dml.go:54-74`）；host-sdk/changes 生成**字面量文本** | 语义错配，整段替换会改变 SQL 安全模型 |
| `pool` | `SessionPool` 池化**插件进程 Session**（`db/pool.go:118-157`）；SDK pool 池化 `*sql.DB` | 完全不兼容，不可直替 |
| `catalogsnap` | 无缓存，每次现搜（`quickopen.go:23-36`） | 可接，但需产品实现 Source，属第二阶段 |
| `paging` | 纯 OFFSET/LIMIT（`workspace.go:2666-2688`），无 keyset 调用点 | 没有现成消费点，接了是死代码 |
| `session`/`gridmodel`/`catalog` | — | SKELETON，多数函数返回 `ErrNotImplemented`（`gridmodel.go:151-155`） |

**结论**：6 个包里 3 个语义不匹配、1 个无调用点、2 个是桩；唯一可接的 `filters` 与现有实现等价。

### 3. 版本与依赖面

- fynequery `go.mod:1` 是 `module fynequery`（非 github 路径），当前 dbcore v0.18.4、0 tag。
- 若加 `require host-sdk v0.2.1` + `require bindings v0.1.0`，会引入两个新依赖，
  但**没有可观测的产品能力提升**（见上表）。
- fynequery CI（`ci.yml:8-39`）单仓 checkout + `go test -race`，新增依赖会扩大 CI 失败面。

---

## 二、决策：不接

这不是「未完成任务」，而是**经评估后的主动不接**。三条理由：

1. L3 绑定层的价值是「消除重复渲染逻辑」，而 fynequery 的渲染逻辑并非重复——它是产品差异化资产。
2. L2 平台服务的价值是「统一通用能力」，而 fynequery 已用 dbcore 类型化 API 达成同等效果，
   与 dbstudio 的诊断一致（`PRODUCT-MATRIX-REPORT:18-32`：「架构已合规，不迁移是对的」）。
3. 强行接入会产生一个「形式上消费 SDK、实质上能力降级」的产品，比不接更差。

---

## 三、什么时候应该重新评估

满足以下任一条件时重新评估：

1. fynequery 决定放弃虚拟滚动/Query Magics 等富样式，转向标准 Fyne widget.Table；
2. `bindings/fyneui` 扩展到覆盖 8 种 kind + 编辑态 + NULL/magic 语义（那时应作为产品能力上提，
   而非简单映射）；
3. host-sdk 增加一个 fynequery 确实缺失且语义匹配的能力（如 catalogsnap 的 Source 由产品实现后）；
4. 出现第二个 Fyne 宿主，需要共享映射层时才值得建 binding。

---

## 四、回滚/影响

本轮没有改任何代码或依赖，只新增本文档。无需回滚。
对 `REDESIGN-GAP-ANALYSIS` 的影响：fynequery 消费 SDK 从「未开始」改判为
「**评估后不接**」，不计入欠账。
