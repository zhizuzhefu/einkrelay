---
title: quota-dashboard 超过 8–9 家全量渲染时会超出 PW4 1072×1448 单屏容量
date: 2026-12-10
tags: [quota-dashboard, layout, render, markdown, eink]
files: ["examples/quota-dashboard/**", "examples/quota-dashboard/config.go", "examples/quota-dashboard/render.go", "examples/quota-dashboard/markdown.go"]
applies_when: ["在 examples/quota-dashboard 新增额度来源或启用 allProviders 全量展示时", "修改 render.go 或 markdown.go 排版、行高、字号或画布尺寸时"]
rules: []
---
## 原以为 → 实际
原以为在 `examples/quota-dashboard/config.go` 的 `allProviders` 追加第 10 家服务后，现有渲染会自动适配并完整显示；实际无论是图片模式还是文本模式，全量启用都会超出 PW4 `1072×1448` 单屏容量：

- **图片模式（`render.go`）**：默认画布 `1072×1448`（`main.go:49`）、`margin = 48`（`render.go:27`）、内容起点 `y = margin + 148 = 196`（`render.go:204`），页脚横线以上可用高度 `avail = (h - margin - 52) - y = 1152px`（`render.go:217`）。自适应压缩循环的下限为 `blockHead = 34`、`blockGap = 6`、`rowHeight = 46`（`render.go:219-229`）。当 `allProviders` 中 10 家全部启用且返回完整窗口（约 21 行）时，最低总高度 `10*(34+6) + 21*46 = 1366px > 1152px`，底部内容会越过页脚线。
- **文本模式（`markdown.go`）**：`textFontSize = 20`，注释已注明 `20pt 下 8 家厂商恰好排满 1072x1448`，超出部分在设备端按行截断（`markdown.go:12,14`）。

## 做法
- 单纯新增 provider 且不改动排版链路时，默认按“按需用 `-providers` / `DASHBOARD_PROVIDERS` 筛选常用服务”处理，不要假定 `-providers all` 能单屏完整展示；若 spec 刻意冻结 `render.go`/`markdown.go`，需明确这一展示限制。
- 若需要支持 10 家及以上在单台 PW4 上全量展示，必须在 spec 中把排版改造（如分页、双栏、更紧凑单行摘要或下调字号/行高下限）单列为任务，而不能依赖现有压缩循环自动兜底。

## 证据
- `examples/quota-dashboard/config.go:17-30`（`allProviders` 注释及 10 家注册列表）
- `examples/quota-dashboard/main.go:49`（默认画布 `1072, 1448`）
- `examples/quota-dashboard/render.go:27,200-229`（`margin`、`avail = 1152px` 及压缩下限 `blockHead >= 34`、`blockGap >= 6`、`rowHeight >= 46`）
- `examples/quota-dashboard/markdown.go:12,14`（`20pt 下 8 家厂商恰好排满 1072x1448` 与 `textFontSize = 20`）
- `.dev-ce-sdd/command-code-quota/final-review.md`（全局审查及 Minor #5 容量测算）
