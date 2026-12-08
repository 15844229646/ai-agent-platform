# ADR-0006：前端 Vue 3 + Arco Design Vue 后台布局

- 状态：已接受
- 日期：2026-12-08
- 决策者：项目所有者

## 背景

控制台的核心用途是**看状态、看日志、审 diff**，不是营销页面。要求：信息密度高、表格多、操作效率优先、Windows 桌面浏览器。

## 决策

**Vue 3.5 + TypeScript 5.9 + Vite 8 + `@arco-design/web-vue` 2.59 + Pinia 4 + Vue Router 5。**

具体：

- 采用 Arco 的后台布局（`a-layout` + `a-menu` 侧边栏 + 内容区），不做花哨的动效。
- 表格、标签、抽屉、日志面板全部用 Arco 现成组件，不自造。
- 时间线/日志用等宽字体，深色底（日志可读性优先）。
- 状态用 `a-tag` 配固定色阶：pending 灰、claimed 蓝、running 处理中、review 橙、completed 绿、failed 红、cancelled 灰暗、waiting_approval 紫。
- 类型定义集中在 `src/types/`，与 Go 结构体一一对应，不用 `any`。

## 后果

好的方面：

- Arco 自带中文文案、完整表格能力、后台布局范例，省掉大量样式工作。
- Vite 8 启动快，TS 类型检查能抓住前后端字段不一致。
- 组件库选型与后端无耦合，将来换 UI 库不影响 API 层。

代价：

- Arco 2.59 相对 Ant Design Vue 生态小一些，遇到冷门组件要自己写。
- Vite 8 / Router 5 / Pinia 4 都是较新的大版本，文档与社区示例可能滞后。锁定版本基线，升级前先读 changelog。
- TypeScript 锁定 5.9 而非 7.x：`vue-tsc` 的 peer 范围是 `>=5.0.0`，但 7.x 是全新编译器实现，与 Vue 工具链的适配尚未验证。等 `vue-tsc` 明确声明支持再升。

## 被否决的方案

- **React + Ant Design**：同样可行，但与作者既有 Vue 项目（本工作区其他项目）一致更重要，降低上下文切换成本。
- **Element Plus**：更常见，但 Arco 的默认视觉更接近「现代后台」，且表格/表单 API 更简洁。
- **自己写 CSS**：控制台是工具，不是作品集。自己写组件库在这里是纯浪费。
- **Nuxt**：需要 SSR/文件路由的场景不存在，纯 SPA 更简单。
