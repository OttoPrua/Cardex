# grok 渠道的无人值守授权模式

CardeX 无人值守启动 Grok Build（`grok` 执行器）时，默认只带 `--permission-mode auto`。auto 分类器不批准的 shell 命令（比如 `export PATH=…`，或以 `set -eu` 开头的多行脚本）在无人值守运行里没人能点批准，grok 会报 `permission required … headless run cannot ask for approval` 并退出，这一次尝试就失败了，路由再回退到别的渠道。

在 `~/.cardex/config.json` 里可以按渠道或按目标（objective）另选两种模式。不写这一节，行为和以前完全一样。

```json
{
  "grok_approval": {
    "channels": {
      "grok": {
        "mode": "allowlist",
        "allow": ["Bash(export *)", "Bash(set *)", "Bash(go test *)", "Bash(go build *)", "Bash(make *)"],
        "deny": ["Bash(git push *)", "Bash(rm -rf *)"]
      }
    },
    "objectives": {
      "<objective-id>": { "mode": "always", "deny": ["Bash(git push *)"] }
    }
  }
}
```

## 生效规则

- 只对 `runner` 为 `grok` 的渠道生效，其他执行器忽略这一节。
- 同一张卡先看它所属目标在 `objectives` 里有没有条目，有就用它；没有再看渠道 id 在 `channels` 里的条目；都没有就是默认。两者不合并。
- 条目写错（未知 mode、`allowlist` 没有 allow 规则、在非 `allowlist` 模式写了 allow、规则以 `-` 开头或跨行）时，这张卡不会启动，会带着原因交回调度，不会悄悄退回默认或放宽。
- `config.json` 不存在或解析失败时一律按默认处理：放宽权限必须是能读到的明确配置。
- 修改 `config.json` 对之后启动的尝试生效，不需要重启 `cardex serve`。

## 三种模式

| mode | 追加的 grok 参数 | 效果 |
| --- | --- | --- |
| 不写 / `""` | 无 | 现状。分类器不批准的命令会让这次尝试失败。 |
| `allowlist` | 每条规则一个 `--allow` | 规则命中的命令直接批准；没命中的仍交给 auto 分类器，可能批准也可能失败。 |
| `always` | `--always-approve` | 所有工具调用自动批准，包括 `rm`、`git push` 这类危险命令。 |

`deny` 在三种模式下都可用，对应 `--deny`，grok 总是强制执行，`always` 下也一样。`--permission-mode auto`、`--sandbox none`、`--no-subagents`、`--disable-web-search` 等内置参数在任何模式下都不变。

## 规则写法要点（摘自 grok 权限文档）

- `Bash(git *)` 是前缀加通配；前缀没有词边界，`Bash(git)` 也会命中 `gitleaks`，所以建议写成带空格和 `*` 的形式。
- 命令会按 `&&`、`||`、`;`、`|` 和换行拆段。allow 要求**每一段**都命中某条规则，所以 `set -eu` 开头的多行脚本，需要脚本里每一行的命令都在 allow 里（例如同时有 `Bash(set *)`、`Bash(export *)`、`Bash(go test *)`）。
- 段首的 `FOO=bar` 环境赋值和 `timeout`、`env` 等包装会先剥掉再匹配。
- 子 shell、`$(...)`、反引号、后台 `&`、控制流这类没法拆段的命令，无人值守时仍会被拒，需要让模型改写。

## 风险差异

- **allowlist**：风险范围由你写的规则决定。它不是封闭白名单：规则外的命令仍走 auto 分类器，不会因为不在名单里就被拒，也不会因此被放行。规则写宽（如 `Bash(*)`、`Bash(rm *)`、不带空格的前缀）等于扩大了自动批准范围。适合常驻打开，用来消掉 `export`、`set -eu`、测试和构建这类高频误拦。
- **always**：grok 在 worktree 里能执行任何命令，包括删除文件、改 git 远端、联网下载、读写 worktree 外的路径（CardeX 给 grok 关闭了 grok 自带沙箱，隔离只靠 CardeX 主机侧的 worktree 和进程管理）。只有 `deny` 规则能挡住具体命令。建议只对单个目标短期打开，并至少配上 `Bash(git push *)`、`Bash(rm -rf *)` 这类 deny；不要在渠道级常开。
