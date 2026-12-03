# 2026-12-04 重评估：#9 编辑原语后仍不接

architecture-redesign-v2 #11 要求在本轮编辑原语（#9）落地后重跑绑定接入评估。

## 结论

**仍然不接 `bindings/fyneui`，维持 fynequery 独立网格实现。**

## 新增事实

绑定层现在具备编辑状态原语：`Scalar/CellKey/CellEdit/GridEditState` 与
set/commit/revert/clear/dirtyRows/editedValue（`bindings/fyneui/edit.go`）。
这补上了此前评估中「无编辑流原语」的缺口，但不改变原评估的其余结论：

- fyneui 渲染映射仍只有 5 种 kind；fynequery 产品实现覆盖 8 种（含 float/blob/time/decimal）。
- 产品侧已有虚拟滚动、Query Magics 着色、列类型着色、NULL 斜体等 6 项差异化能力；
  绑定 L3 按红线不得吸收这些产品逻辑。
- host-sdk 的 `changes`（字面量 SQL）与 fynequery（参数化绑定）语义不匹配；
  `pool` 池化对象不同（插件进程 Session vs *sql.DB）；`paging` 在 fynequery 无 keyset 调用点。
- 接入只会增加两个依赖面，没有可观测的产品能力提升。

## 正式裁定

- fynequery **不接** L2/L3 绑定；保留独立网格实现。
- 若将来出现第二个 Fyne 宿主，或 fynequery 决定放弃虚拟滚动/差异化渲染转为标准
  `widget.Table`，再重开评估。
- 该决定归档，不再作为未决技术债。