# CardeX 工作流 / Workflows

| 文件 / File | 用途 / Use |
| --- | --- |
| [burst-dev-audit.json](burst-dev-audit.json) | 高频开发，逐次复核 / High-throughput development with per-change review |
| [design-review-dual-model.json](design-review-dual-model.json) | 设计与复核分用两个模型，批量审查 / Separate design and review models with batch review |
| [batch-sprint.json](batch-sprint.json) | 快速冻结，批量审查。先替换示例槽位 / Fast freeze with batch review. Replace the placeholders first. |
| [codex-fast-burst.json](codex-fast-burst.json) | 开发、设计、修复走 fast，复核保持标准速度 / Development, design, and repair use fast; review stays at standard speed. |

## 快速开始

从仓库根目录导入一个模板。用任意文本编辑器打开 `<home>/workflows/batch-sprint.json`，把每个 `channel` 和 `model` 改为本机可用的组合。`<home>` 是 CardeX 数据目录，可由 `--home` 或 `CARDEX_HOME` 指定。路由修改从下一次命令或调度轮次生效，无需重新编译。

```sh
cardex workflow import workflows/batch-sprint.json
cardex workflow list
cardex workflow show batch-sprint --json
```

按需选择全局或单目标使用。全局激活只设置路由偏好，可随时清除。若工作流已过期，`workflow apply` 会报错并保留原选择。

```sh
cardex workflow apply batch-sprint
cardex route profile show
cardex route profile clear
```

创建目标时将 `my-project` 换成已有项目 ID。目标会记录工作流名称，并在创建时读取默认设置。显式指定的 `--mode`、`--review`、`--freeze-mode`、`--profile` 优先。重复的 `--hard-rule` 会追加到默认规则后，再统一去重。

```sh
cardex objective add --project my-project --title "Sprint" --workflow batch-sprint
cardex workflow export batch-sprint --out batch-sprint.json
```

分享前检查导出的 JSON。改名时同步修改 `name` 和文件名，接收方用 `workflow import` 导入。导出会移除已过期的 `profile.expires_at`，保留未来的绝对时间。导入和导出上限均为 64 KiB。导出时会按需去除缩进，若仍超限，请缩短模板后重试。仅在确认要覆盖本地文件时加 `--force`。同名的 `config.json` 显式路由优先，导入会拒绝冲突。

模板只能表达路由偏好和目标默认值，禁止加入 shell 命令或凭据。请先检查 `review_focus` 和 `hard_rules`，它们会进入提示词。跨模型家族复核和额度池预留限制仍然生效。

## Quick start

Run the import command above from the repository root. Open `<home>/workflows/batch-sprint.json` in any text editor and set each `channel` and `model` to a pair available on your machine. Select the CardeX home with `--home` or `CARDEX_HOME`. Routing edits take effect on the next command or scheduler tick without recompilation.

Use `cardex workflow apply batch-sprint` for global routing preferences. Applying an expired workflow fails and leaves the current selection unchanged. Inspect it with `cardex route profile show` and undo with `cardex route profile clear`. For one objective, use the `objective add --workflow` example above with an existing project ID. It saves the profile name and copies defaults at creation. Explicit mode, review, freeze mode and profile flags win. Repeated hard rules follow the workflow rules, with duplicates removed.

Export to a new file with `cardex workflow export batch-sprint --out batch-sprint.json`. Expired timestamps are omitted. Future absolute timestamps are preserved. Imports and exports are limited to 64 KiB. Export removes indentation when needed. If the compact JSON still exceeds the limit, shorten the template and retry. To rename a template, change both its filename and its `name`. Share the JSON and import it on another machine. Use `--force` only to replace a local workflow. An explicit profile of the same name in `config.json` takes precedence and blocks import.

Keep shell commands and credentials out of templates. Inspect `review_focus` and `hard_rules` before use because they enter prompts. Existing cross-family review and pool reserve checks still apply.

## 文件格式 / File format

- `schema_version` = `1`, `name` = `^[a-z0-9][a-z0-9._-]{0,63}$`, `<name>.json` ≤ 64 KiB
- `description` ≤ 512 UTF-8 bytes, `profile.review_focus` ≤ 2 KiB
- `profile.kinds.<kind>` = `{"channel":"…","model":"…"}` with optional `"speed":"fast"` (empty means standard), `profile.expires_at` = RFC 3339
- `objective_defaults` 可选 / optional — `mode`, `review`, `freeze_mode`, `hard_rules`
