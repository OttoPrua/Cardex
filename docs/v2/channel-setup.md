# 新增或检查一条渠道（给 Agent 的配置引导）

这份说明写给在本机替 Cardex 接入一个新 CLI 渠道的 Agent，也适合检查一条已有的渠道。每一步都有一条可以直接跑的验证命令。照着做完以后，`route explain` 里就能看到这条渠道被选中。

## 0. 先弄清 Cardex 用什么环境启动 CLI

`cardex serve` 一般由 launchd（macOS）或 systemd 拉起，它的环境和你的交互 shell 不一样：

- 不会读 `~/.zshrc`，所以 shell 函数、alias，以及在 zshrc 里 `export` 的令牌都看不到。
- `PATH` 由服务定义里的 `PATH` 决定。

先看清楚：

```
plutil -p ~/Library/LaunchAgents/com.cardex.serve.plist   # macOS
```

如果 CLI 依赖 zshrc 里的东西（比如令牌放在钥匙串里、启动时才读出来），就在服务 `PATH` 最前面那个目录（本机是 `~/.local/cardex-v2-shims/`）里放一个同名小脚本，只补上缺的那几项，然后 `exec` 真正的 CLI。不要改 Cardex 本身。下面是例子：本机的 `claude` 走 AnyRouter，令牌在钥匙串里。

```sh
#!/bin/sh
set -eu
: "${ANTHROPIC_BASE_URL:=https://anyrouter.top}"
if [ -z "${ANTHROPIC_AUTH_TOKEN:-}" ] && [ -z "${ANTHROPIC_API_KEY:-}" ]; then
  ANTHROPIC_AUTH_TOKEN=$(/usr/bin/security find-generic-password -s anyrouter-claude-token -w) || exit 72
  export ANTHROPIC_AUTH_TOKEN
fi
export ANTHROPIC_BASE_URL
exec "$HOME/.local/bin/claude-external" "$@"
```

改之前先备份原来的文件或软链接，比如 `readlink` 的结果存一份。脚本里不要写死令牌。

## 1. 确认 CLI 已登录，列出可用模型

| runner | 登录检查 | 列模型 |
|---|---|---|
| cursor | `cursor-agent status` | `cursor-agent --list-models` |
| grok | `grok models`（第一行就是登录状态） | `grok models` |
| opencode | `opencode auth list` | `opencode models` |
| claude（API 中转） | 直接调用 | `curl $ANTHROPIC_BASE_URL/v1/models -H "x-api-key: …" -H "anthropic-version: 2023-06-01"` |
| codex / kimi / agy | 跑一次冒烟测试 | 看各自的配置文件，或者看订阅页面 |

## 2. 用 Cardex 的真实参数做一次冒烟测试

参数要和 runner 的 `Build` 拼出来的一样（见 `internal/runner/<runner>.go`）。环境尽量贴近服务：用 `env -i` 只带服务定义里那几项，并且一定要设超时。例子：

```
env -i HOME=$HOME USER=$USER PATH="$HOME/.local/cardex-v2-shims:/usr/bin:/bin" \
  perl -e 'alarm 180; exec @ARGV' \
  cursor-agent --print --trust --output-format stream-json --model grok-4.7-high \
  --workspace /tmp/smoke --sandbox enabled "Reply with exactly: CARDEX_OK"
```

结果里出现 `CARDEX_OK` 才算通过。如果失败，先把失败原因和 `internal/runner/classify.go` 对一下，看看会被分成哪一类：

- **quota：** 整条渠道会被停用，直到额度重置。
- **transport：** 在同一条渠道上重试。
- **auth / permission：** 渠道会被标成不健康。

## 3. 建渠道

```
cardex channel set --id cursor --runner cursor --concurrency 6 \
  --model grok-4.7-high --model cursor-grok-4.6-xhigh --model auto --model claude-opus-5-5-high
cardex channel show cursor --json
```

- `--concurrency`：设成上游允许的并行数。填 0 表示 Cardex 本地不设上限，靠上游自己限流，被限流时当作 transport 重试。
- `--model`：可以写多个。第一个是这条渠道的默认模型，只指定渠道、不指定模型时就用它。
- 额度会单独耗尽的模型，比如订阅里单独计量的 Opus，放在列表最后，而且**不要**写进定位表。只有显式指定时才会用到它，这样它额度用完也不会拖着整条渠道一起被停用，因为额度停用是按整条渠道算的。

## 订阅选路

1. 显式导入获准的 CodexBar 快照，再用 `cardex channel confirm-usage --id <channel> --provider <provider>` 确认映射。`channel confirm-usage --list` 可核对映射；看板「模型与额度 → 渠道与额度」显示确认和锁存到期时间。同组共享一份快照，不累加；未确认、过期或渠道配置变化时，快照本身不参与选路。
2. 用 `cardex route explain <card> --json` 查看保存的选路依据及 `current_subscription`，用 `cardex route simulate <card> --policy full --json` 对比当前与完整订阅策略；`soft` 仅假设软避让，`current` 只跑当前配置。模拟不会派卡、改变占用、写锁存或改数据库；分类、checkout、复用/释放 pin 不在模拟范围。
3. 可先在 `$CARDEX_HOME/config.json` 设置 `"subscription_routing": {"mode":"shadow","floor":0.15}`，观察 `cardex route shadow-report --since 7d --json`。`--compare 2026-12-01..2026-12-08` 比较该 UTC 半开区间与前一个等长区间。影子目标未实际运行；没有可靠 ready 时间戳时，不用卡创建时间冒充排队时间。
4. 经确认后可按 `groups`（如 `["group:my-codex"]`）启用 `mode: "soft"`，仅做同档降位；单独用 `redline_mode: "enforce"` 启用红线、`reset_boost_mode: "on"` 启用重置优先。用 `cardex channel set --id <channel> --redline 0.1` 设置渠道红线。显式 pin 等不走订阅自动选路；红线不改本地额度和渠道健康。
5. 三种模式默认都是 `off`，全部设回 `off` 下一 tick 恢复旧行为。`cardex channel clear-redline-hold --id <channel>` 只清锁存，不删除确认或快照；新鲜快照仍触线时，实时红线仍然生效。
6. `subscription_routing.manual_only_models` 列出只能由操作员在卡片上手动点名的模型（精确 ID 或 `path.Match` glob）。自动选路、空定位表合成候选、starter 定位和分类调用都不会选用它们。`subscription_routing.balance.mode` 默认 `off`；`pools` 是参与均衡消耗的白名单。无效 balance 配置会记 warning 并回到 `off`。后续派发里 boost 仍高于均衡权重；硬排除和 family reserve 是不可突破的下限，`release_within` 不能释放 family reserve。

明确的 Grok Build 余额耗尽（402）会记录为独立的渠道订阅锁存，未报告重置时间时不猜测。锁存在红线 `shadow` 中只记录，在 `enforce` 和命中 `groups` 时才从自动候选移除；不会改渠道健康或本地额度。更新且已确认的 Grok 快照报告正余量即可恢复，或运行 `cardex channel clear-redline-hold --id <channel>` 手动清除。已有的 degraded 状态不随之重置。

### 临时切换派发偏好

在 `$CARDEX_HOME/config.json` 的 `dispatch_profiles` 中给一组偏好命名。`kinds` 使用标准卡种，渠道和模型要填本机已配置的 ID。下面的 `review_focus` 和 `expires_at` 都可省略。

```json
{
  "active_profile": "burst",
  "dispatch_profiles": {
    "burst": {
      "kinds": {
        "dev": {"channel": "<开发渠道>", "model": "<开发模型>"},
        "review": {"channel": "<复核渠道>", "model": "<复核模型>"}
      },
      "review_focus": "复查并发占用和失败回退",
      "expires_at": "2030-01-01T08:00:00+08:00"
    }
  }
}
```

- `cardex route profile show --json` 显示全局选择、状态和各组定义。`cardex route profile set burst` 启用，`cardex route profile clear` 清除全局选择。三条命令都不打开数据库。
- 创建目标时可加 `--profile burst`。已有目标用 `cardex objective set --id <目标> --profile burst`，用 `--profile clear` 或 `--profile ''` 恢复继承全局选择。
- 目标设置优先于全局设置。到达所选配置的 RFC3339 截止时间后，选路恢复常规策略，复核重点也随之失效。到期不会修改配置文件。要让已过期的目标设置重新继承全局选择，请清除该目标的设置。

选路优先级依次为卡片显式指定、目标有效指定、活动偏好和常规自动选路。偏好可跨档位、跨卡种选择渠道目录中的模型，也可以选择定位表中没有的模型。仅保留档位下限的复核也可按偏好跨档，原复核明确指定的渠道或模型仍须遵守。

偏好仍受能力要求、复核模型族策略、渠道健康、额度预留和并发限制约束。偏好未命中时回到常规选路。`review_focus` 仅在生成复核提示词时加入，最多 2048 字节，不写入卡片正文。

同渠道重试或自动切换渠道时，调度器会重新检查偏好目标的准入条件。偏好过期、清除或改配后，低于复核档位下限的旧目标不再生效。返工后的复核会保留原档位下限和显式指定的渠道或模型，不继承自动重试写入的偏好目标。

用 `cardex route simulate <卡> --policy current --json` 查看 `current.reason.profile` 中的 `applied` 和 `fallback_reason`。`cardex route explain <卡> --json` 的 `profile` 保留最近一次派发记录，能模拟时另列 `current_profile`。还没有尝试时，`profile` 展示当前模拟结果。

### 按模型和额度窗口试行

在 `subscription_routing.protected_channels` 列出稀缺渠道 ID（如 `["my-protected-channel"]`），可禁止仅因本档无候选而向上借用这些渠道；同档和显式 pin 不变。留空时不启用该限制。Spike 自动要求定位表为候选模型声明 `exec` 能力；只在渠道确实可执行命令时声明。

把下面的 `rules` 合并到 `config.json` 的 `subscription_routing` 中；无需开启旧的渠道级模式。示例先只观察：确认导入的窗口和模型匹配后，再单独把试行规则的 `mode` 改为 `on`。

```json
{
  "subscription_routing": {
    "rules": [
      {
        "id": "agy-gemini-weekly",
        "mode": "shadow",
        "match": {
          "channel": "agy",
          "models": ["gemini-*"],
          "provider": "antigravity",
          "source": "cli",
          "window": {"id": "antigravity-quota-summary-gemini-weekly", "period": "weekly"}
        },
        "demote_below": 0.25,
        "exclude_below": 0.05,
        "release_within": "24h"
      },
      {
        "id": "cursor-monthly",
        "mode": "shadow",
        "match": {
          "channel": "cursor",
          "models": ["grok-4.7-high", "cursor-grok-4.6-xhigh"],
          "provider": "cursor",
          "source": "web",
          "window": {"period": "monthly"}
        },
        "boost": [
          {"reset_within": "168h", "remaining_at_least": 0.50},
          {"reset_within": "72h", "remaining_at_least": 0.25}
        ]
      }
    ]
  }
}
```

- `id` 必须唯一；`mode` 可选 `off`（忽略）、`shadow`（记录）或 `on`（实际应用）。`provider` 必填，`channel`、`source` 可选；`models` 支持精确 ID 和 glob，不填则匹配所有符合其余条件的模型。Gemini 的 glob 不匹配同渠道的 Claude 模型。
- `window` 必须指定稳定 ID 或周期（`5h`、`daily`、`weekly`、`monthly`）；两者都填时必须同时匹配。没有唯一、可用的窗口时不产生新命中。Cursor 周池不匹配示例月池；只有真实快照报告月池时才试行。
- 阈值按 0–1 剩余比例。严格低于 `exclude_below` 才从自动候选移除；严格低于 `demote_below` 则排在本档末尾。满足任一 boost 档的两项条件即提到本档最前；移除优先于降序，降序优先于提权。不改变复核族优先、借档范围或显式路线。
- `release_within` 可选，接受正时长（如 `8h`、`24h`）。有可信重置时间且进入这段时间时，该规则撤销降序和排除（包括锁存），证据记为 `released`；位于释放窗口外的 boost 档其剩余阈值须严格高于该规则的 `demote_below`（若配置），位于释放窗口内（`reset_within <= release_within`）的 boost 档允许低于或等于 `demote_below`（如 `0.05`），用于重置前清零剩余额度。无重置时间不应用释放。
- 开箱即用的周池红线 + 三档临期 boost（`48h/24h/8h`）与月池五档临期 boost（`168h/72h/48h/24h/8h`）配置模板见 [`docs/examples/subscription-routing-rules.json`](../examples/subscription-routing-rules.json)（默认 `shadow` 观察模式，确认命中后再切 `on`）。
- 有可信重置时间的排除可按渠道、模型和规则窗口锁存，快照过期后仍可持续到重置或进入释放期；映射失效或更新的匹配快照恢复时可解除。把该规则改为 `off`（或移除）下个 tick 就忽略它；旧的 `clear-redline-hold` 只清渠道级锁存。
- `route explain` 返回派发时的 `subscription_rules` 以及当前可模拟自动路线的 `current_subscription_rule_hits`；`route simulate --policy full` 可只读试算启用影子规则后的结果；`route shadow-report` 的 `rule_hits` 按候选的订阅组、规则、模式和动作计数。

### 均匀消耗模式（balanced consumption）

`subscription_routing.balance.mode` 默认 `"off"`。省略或保持 `off` 时，选路和派发与空配置基线相同。`pools[].match` 是参与均衡的白名单：只有匹配的渠道/模型进入逻辑池；其余候选记为 `unmanaged`，继续按原来的顺序可用性选路。模型匹配使用精确 ID 或 `path.Match` glob。

把下面一段合并进 `config.json` 的 `subscription_routing`。先保持 `mode: "shadow"` 观察，不要一上来就改成 `balanced`。

```json
{
  "subscription_routing": {
    "manual_only_models": ["scarce-high"],
    "balance": {
      "mode": "shadow",
      "pools": [
        {
          "id": "alpha",
          "weight": 1,
          "match": {"channels": ["alpha"], "models": ["workhorse"]},
          "windows": [
            {
              "id": "alpha-week",
              "period": "weekly",
              "reserve": 0.15,
              "tail_ramp_start": "48h",
              "tail_within": "24h",
              "tail_reserve": 0.05,
              "estimated_cost": 0.04,
              "cost_by_tier": {"T1": 0.06, "T2": 0.04, "T3": 0.02}
            }
          ]
        }
      ]
    }
  }
}
```

- `mode`：`off`（默认，不记录也不改选）、`shadow`（实际仍走基线，只记录均衡试验）、`balanced`（对合格卡片应用均衡权重）。
- `pools[].match`：`channels`、`provider`、`models`。未命中任何池的候选是 `unmanaged`。
- 临期 `boost` 高于均衡权重。硬排除和 family reserve 是下限；`release_within` 不能释放 family reserve。
- 每个窗口的 `reserve` 是 family reserve。`tail_ramp_start` / `tail_within` / `tail_reserve` 控制重置前的平滑下调；省略 `tail_reserve` 时下限保持 `reserve`，不会降到 0。未知余量、成本或重置时间保持未知，不会写成 0 或 100%。
- `estimated_cost` 必填；`cost_by_tier` 可按 T1/T2/T3 覆盖。在途占用按这些估计成本预留。

只读预览与观察：

1. `cardex route simulate <card> --policy balanced`：对比当前基线和均衡试验，不写库。
2. `cardex route shadow`（或 `shadow-report`）：在订阅影子统计之外，汇总 `BalanceRecord` 与 `route_balance_shadow_diverged`。订阅影子记录缺失时，均衡影子记录仍会统计。
3. `cardex route explain <card>`：若该次尝试存了 `BalanceRecord`，会显示模式、所选池或 `unmanaged`、boost 优先还是加权均衡、瓶颈窗口、remaining/available/reserve/in-flight/estimated cost、family reserve、过滤原因，以及影子分歧。

安全的 shadow-first 上线：至少观察 7 天或累计 30 次均衡影子分歧；family reserve 突破次数和 `manual_only` 误选次数必须为 0；同时核对既有质量门 `tokens_per_frozen_node`、`no_progress_attempt_rate`、`tier_borrow_rate`（未知值保持 unavailable，不当成 0）。未达标时留在 `shadow`。确认后再把 `mode` 改为 `balanced`。改回 `off` 下一 tick 恢复基线。

试行前应有至少 7 天或 30 次分歧的同组影子数据。经 Otto 确认先只打开一组，试行 7–14 天，其他组保留影子观察。每周对比该组的撞线率、撞线后跨渠道重派、实测改选撞线率和排队等待；仅当前两项下降、改选撞线率未上升、排队中位数上升不超过 20% 时考虑扩大。没有可信排队样本时不能判定该项达标。改选连续两次撞线、归因于避让的等待超过一小时、可用信号年龄中位数超过 10 分钟，或人工判断选路失常时，改回 `shadow` 并记录原因。

## 4. 加进自动路由池（定位表）

渠道建好以后，它只会在被显式指定时才用到。想让自动路由选它，要给它的模型加一行定位：

1. 用 `cardex positioning show --json` 拿到当前表。
2. 在 `$CARDEX_HOME/positioning/proposals/<id>.json` 写一份提案，格式是 `{"id","entries":[完整的新表],"diff","status":"proposed"}`。表要写全，不能只写新增的那几行。
3. 运行 `cardex positioning approve <id>`。
4. 再跑一次 `cardex positioning show`，确认新行已经在表里。

`family` 填模型的出品方，比如 anthropic、openai、grok、gemini、kimi。复核卡会避开和作者同一 family 的模型，所以 family 一定要填准。只改 `config.json` 里的 `positioning` 不会让当前表生效。

## 5. 收尾检查

```
cardex doctor
cardex channel list
cardex route explain <card>   # 第一张真实卡派出去之后
```

## 6. 模型会更新

渠道的模型列表和定位表都是静态的，CLI 出了新模型也不会被自动选上。建议隔一段时间重新跑一遍第 1 步，和 `channel list --json` 以及 `positioning show` 对比一下。有差别时，提一份新的定位提案，再请 Otto 批准。

## 7. 网络代理（统一入口）

所有出网都走 `~/.cardex/config.json` 里的同一个 `proxy` 段，包括 serve 自己的 git 和通知，以及每个渠道的 CLI 子进程：

```json
"proxy": {
  "url": "http://127.0.0.1:6152",
  "socks": "socks5://127.0.0.1:6153",
  "no_proxy": ["127.0.0.1", "localhost", "::1", "100.64.0.0/10", ".ts.net", ".local"],
  "channels": { "kimi": "direct", "agy": "http://127.0.0.1:7890" }
}
```

- cardex 每次运行都会把 `HTTP_PROXY`、`HTTPS_PROXY`、`ALL_PROXY`、`NO_PROXY` 设好，大小写两种写法都设；启动 attempt 时再按渠道覆盖一次。
- `channels` 里写 `direct` 表示这个渠道直连，会清空继承来的代理变量；写一个 URL 表示这个渠道单独走它。
- `no_proxy` 不写时，默认绕开本机、Tailscale 网段、`.ts.net` 和 `.local`。
- 没有 `proxy` 段时行为不变。地址写错时 cardex 会报 warning，不会悄悄改成直连。
- 渠道子进程每次启动 attempt 都会重读配置，改完立刻生效；serve 自己的 git 和通知要重启 serve 才换出口。用 `cardex proxy show` 查看每个渠道最终用哪个出口，用 `cardex proxy check` 测代理端口通不通。
