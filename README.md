<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/brand/readme-header-dark.png">
  <img src="docs/brand/readme-header-light.png" alt="Cardex" width="1280">
</picture>

# Cardex

**Cardex 是在本机运行的开发卡片调度器。** 它通过你配置的 Claude Code、Codex、Grok Build、Kimi、Antigravity 等渠道，编排一张卡从开发、验收、复核到合并的流程。你定目标，关键环节由你拍板。

**中文** · [English](README.en.md) · [安装](#安装) · [支持的工具](#支持的工具) · [从 V1 升级](docs/v2/upgrade-from-v1.md) · [下载](https://github.com/OttoPrua/Cardex/releases/latest)

![Cardex：Codex 或 Hermes 管理会话交给本机 Cardex 编排，再派发给已配置的执行工具。](docs/images/cardex-v2-overview.svg)

## 解决什么问题

![解决什么问题：额度用不完、一次只能盯一个窗口、AI 说做完其实没做好、重启就丢进度；Cardex 分别用多家同时开工、后台调度、先测试再换一家复核、本地存档来解决。](docs/assets/cardex-problems.svg)

Cardex 在后台派发卡片。你可以在本地看板上查看哪些卡正在执行，哪些在等你决定。开发和复核使用你配置的订阅或 API。

## 特点

![七个特点：多种工具一起用，你定目标它来拆，独立工位可并行，先测再复核再合入，额度记账不浪费，拍板一定问你，进度本地不丢失。](docs/assets/cardex-intro-highlights.svg)

- **按卡选渠道**。Cardex 按卡的难度、工具能力和可用额度派发。用 `route explain` 看这次为什么选中该渠道。
- **自己写卡，也可以让 Cardex 拆卡**。手动目标执行你添加的卡。自动目标先了解仓库、提出设计，方向经你确认后再拆成开发卡。
- **在独立工作区里并行开发**。每次执行都有自己的 Git 工作区。声明的改动范围有冲突时，卡片会排队。
- **验收、复核、合并**。Cardex 运行配置好的验收命令，默认再派不同模型族复核开发卡。通过的卡进入合并队列，合入目标分支。
- **为渠道留出额度**。你可以为渠道设置红线。估算的余量触及红线时，自动派发会跳过该渠道。
- **需要拍板时停下来问你**。自动目标的方向、合入项目主分支等决定会等你确认。返工用完可重试的次数时，也会请你决定下一步。
- **进度留在本机**。卡片状态和执行记录保存在本机，改动由 Git 跟踪。macOS 默认用系统沙箱限制执行器的写入范围。

## 工作方式

![一张卡的路径：入队、选工具开工、收割验收、换一家复核、合入目标分支；测试失败或复核不满意就返工，默认最多 2 次，超出或拿不准就问你。](docs/assets/cardex-intro-card-flow.svg)

`cardex serve` 在后台循环：对账 → 给做完的活下结论 → 推进目标 → 合并 → 派新活 → 送出待你拍板的问题。

- **一张卡**：选工具开工 → 验收 → 复核 → 进合并队列；不过就带意见返工。
- **自动目标**：多一层设计循环，方向确认后才拆卡，设计和开发可交错。
- **合并**：同一目标一次合一张，合前再跑测试；有冲突或变红就派人修。进主分支要你同意，不会擅自推远端。
- **容错**：某张卡出错不影响别的；调度重启不打断正在跑的执行器。

<details>
<summary>更多：网页测试、目标模式</summary>

- **网页测试**：需要时 Cardex 在本机启动只监听本机地址的 Chrome 给执行器用，结束后清理。
- **目标模式**：Grok Build、Kimi Code、Cursor 的原生 `/goal` 可以长时间自主推进一张卡，完成后仍走验收、复核、合并。

</details>

## 安装

第一次用，可以从一个项目、一张卡开始。先安装 Cardex，再接入你要用的执行工具。

**推荐**：把这段发给能操作这台电脑的 Codex 或 Hermes 会话。

```text
请在这个对话里帮我安装并配置 Cardex。从 https://github.com/OttoPrua/Cardex/releases/latest 下载
（已下载就从包含 go.mod 的目录继续）。阅读 docs/v2/guide.md 和 skills/cardex-dispatch/SKILL.md；
若这台机器上已有 Cardex V1 数据，先读 docs/v2/upgrade-from-v1.md。然后逐步引导我：
1. 确认管理会话、运行主机和数据目录，安装并运行 doctor。
2. 列出检测到的执行 CLI，问我要接入哪些订阅或 API，在工具内完成认证（不要把密钥发到对话里）。
3. 按我的账户和额度推荐 T1–T3 模型、不同模型族的复核和额度红线，我确认后再保存并重跑 doctor。
4. 推荐手动或自动目标，展示第一张卡和验收方式，我确认后再启动调度。
```

**手动**：从 [Releases](https://github.com/OttoPrua/Cardex/releases/latest) 下载对应平台的包，或从源码构建（Git + Go 1.24+）：

```sh
git clone https://github.com/OttoPrua/Cardex.git && cd Cardex
go build -o ./cardex ./cmd/cardex && ./cardex --home "$HOME/.cardex-demo" setup
```

`setup` 会找出已安装的 CLI、检查是否登录，并给出推荐渠道；确认后运行 `setup --yes` 写入渠道并生成一份推荐定位，再用 `positioning approve` 批准即可。想手动配置的，接着看[第一个目标](#跑通第一个目标)。

| 平台 | 支持情况 |
| --- | --- |
| macOS | 完整支持，执行器在 seatbelt 沙箱里运行 |
| Linux | 可运行，无沙箱 |
| Windows（amd64 / arm64） | 可运行，无沙箱，需要 Git for Windows 的 `sh` |

## 支持的工具

| 执行工具 | runner | 接入方式 |
| --- | --- | --- |
| Claude Code | `claude` | CLI 登录，或 Anthropic Messages 兼容服务 |
| Codex CLI | `codex` | 已登录账户，或 Responses 兼容 provider |
| Grok Build | `grok` | Grok CLI 账户 |
| Cursor Agent | `cursor` | Cursor 账户可用模型 |
| OpenCode | `opencode` | 已配置的 `provider/model` |
| Kimi CLI | `kimi` | Kimi CLI 账户 |
| Antigravity | `agy` | Antigravity CLI |

Cardex 只把模型 ID 交给已登录的工具，不做协议转换。

## 跑通第一个目标

![自动目标的流程：设计方向、使用者确认、独立执行卡并行、复核与测试、合入目标分支；复核未通过带意见重试。](docs/images/cardex-v2-objective.svg)

下面用一个手动目标跑通第一张卡。Codex 负责开发，Claude Code 负责复核，Cardex 用项目测试验收改动。

```sh
export CARDEX_HOME="$HOME/.cardex-demo"
./cardex project add --id demo --repo /path/to/repo --test-cmd 'go test ./...'
./cardex channel set --id my-codex --runner codex --model 'YOUR_AUTHOR_MODEL_ID' --concurrency 1
./cardex channel set --id my-claude --runner claude --model 'YOUR_REVIEW_MODEL_ID' --concurrency 1
./cardex channel check
```

生成并批准模型定位：`./cardex positioning propose`，再按提示 `./cardex positioning approve <id>`（也可以 `--file` 提交自己写的表，格式见下方示例）。然后：

```sh
./cardex objective add --id first-change --project demo --mode manual \
  --title '修正导出说明' --origin 'codex:YOUR_THREAD_ID'
./cardex card add --objective first-change --kind dev --tier T2 \
  --title '补齐导出示例' --body '更新导出文档，保留现有行为，并运行项目测试'
./cardex serve --addr 127.0.0.1:0
```

打开 `serve` 打印的地址看进度；排查用 `card show ID` 和 `route explain ID`。

看板顶部按「当前工作 / 模型与额度 / 历史」分区。「模型与额度」再分两个页签：

- **模型运行**：按实际选路汇总每个模型的并行路数、渠道和正在处理的卡；已配置但空闲的模型也保留。
- **渠道与额度**：显示执行器、订阅组、本地并发占用、原始渠道等级和本地额度窗口。并发上限为 0 表示不设本地上限，不是没有容量。

额度展示参考 [CodexBar](https://github.com/steipete/CodexBar/blob/main/docs/providers.md) 的渠道隔离、窗口/重置时间和未知值处理。CardeX 可以显式导入其供应商用量 JSON；自动采集和原生凭据读取均须显式开启。未导入时显示 **unknown**；本地额度窗口单独标记，未配置上限、置信度不大于 0、无效比例或已过重置时间时也显示 unknown，不把耗时估算冒充订阅余额。同订阅组的数据不累加为总余额。

#### 导入供应商订阅用量（默认不采集）

```sh
# 只导入用户已授权的单个 provider、单个账号；不将原始 JSON 保存到 CardeX。
cardex channel import-usage --id my-codex-channel --provider codex --input /path/to/authorized-usage.json
```

命令只接受 CodexBar `usage --format json` 的单元素数组，支持 `--input -` 从标准输入读取。由用户把选定的供应商账号映射到已有渠道；CardeX 不保留账号邮箱、身份信息、诊断、原始错误或未知字段，**因此不会自动核验该账号与渠道是否相符**。有 `source_group` 的渠道共用该组的一份快照；未设置订阅组则仅属于当前渠道。不同账号应登记在不同订阅组中，不能把 Cursor 的 Grok 共享池登记为独立 Grok 账户余额。

仅在用户明确授权本地采集后，才运行以下手动导入命令，或开启下文的内置任务。默认不采集：

```sh
codexbar usage --provider codex --source cli --format json | cardex channel import-usage --id my-codex-channel --provider codex --input -
```

手动导入的授权在 CodexBar/对应 CLI 中完成；不要把 token、Cookie 或 API key 放进导入 JSON。多账号时先在 CodexBar 侧选择对应账号，避免 `--all-accounts`。原始输出可能包含身份和诊断，勿打印、提交或留在共享目录；CardeX 只落盘白名单字段到 `$CARDEX_HOME/subscription-usage/`（默认 `~/.cardex/subscription-usage/`），文件权限为 0600。

订阅选路默认关闭。导入并确认映射后，可用 `cardex route explain <card>` 查看上次派发的订阅依据和当前锁存，或用 `cardex route simulate <card>` 只读对比当前配置与完整订阅策略。试行和回滚步骤见[渠道设置](docs/v2/channel-setup.md#订阅选路)。

均匀消耗模式默认关闭（`subscription_routing.balance.mode` 为 `off`）。`pools[].match` 是参与池的白名单，未匹配渠道保持 `unmanaged`。临期 boost 高于均衡权重，硬排除和 family reserve 不能被突破。可先用 `cardex route simulate --policy balanced` 和 `cardex route shadow` 做只读预览与影子观察，步骤见[均匀消耗模式](docs/v2/channel-setup.md#均匀消耗模式balanced-consumption)。

`subscription_routing.rules[]` 可以按渠道、模型（含 glob）、来源和额度窗口配置红线与临期提权。三个阶段的配合：

1. **平时**：剩余比例严格低于 `demote_below` 时排到本档末尾，严格低于 `exclude_below` 时移出自动候选。
2. **临期**：仍有大量余量且满足一档 `boost` 时提到本档队首；红线仍生效，排除优先于降序，降序优先于提权。在 `release_within` 之外的 boost 档，余量阈值须严格大于该规则的 `demote_below`。
3. **最后冲刺（释放窗口）**：配置 `"release_within": "8h"`（或 `"24h"`）后，该窗口距可信重置时间不超过该时长即撤销规则降序与排除（含锁存），留下 `released` 证据；位于 `release_within` 内的 boost 档（`reset_within <= release_within`）允许设置低于或等于 `demote_below` 的余量阈值（如 `0.05`），便于在重置前把剩余额度用尽。无重置时间不释放，也不改变其他窗口、显式路线或借档范围。

完整配置模板见 [`docs/examples/subscription-routing-rules.json`](docs/examples/subscription-routing-rules.json) 与[按模型和额度窗口试行](docs/v2/channel-setup.md#按模型和额度窗口试行)。

可信的明确耗尽诊断会立即写入公共池；Cursor 提示可切到 Auto 时只标记报错的模型。未达到一次确认标准的额度报错，默认同池同模型连续 2 次标记，12 小时后复查。可用 `subscription_routing.suspected_failures` 和 `subscription_routing.suspected_recheck`（如 `"24h"`）调整。裸 429、网络错误、超时及未分类失败不计。到期后优先用已启用且映射唯一的原生采集，否则仅放行一个正常任务；复查失败则重新等待，成功或新鲜正余额则清除。明确耗尽仍使用原有的 `exhaustion_every`。显式 pin 不受此自动限制；用 `cardex route explain <card>` 查看计数和复查时间，或用 `cardex channel clear-exhaustion-pool --id <channel>` 清除。

快照必须有供应商采集时间，**默认 15 分钟内有效**，可用 `subscription_routing.max_age` 调整（例如 `"15m"`）；未来超出 1 分钟、已过重置时间、缺失比例、超出 0–100、非有限数、synthetic placeholder、`usageKnown: false` 或显式 `estimated`/`unknown` confidence 均显示 unknown。合法 0% 剩余仍显示 0%，不解释为缺测。兼容 CodexBar 省略 confidence 的原生响应，但仍严格校验来源、百分比和时间。采集失败的标准 error payload 会覆盖旧快照为 unknown；无效 JSON 被拒绝，已有快照仅在其原有效期内保留，并始终显示采集时间。页面的 5 秒刷新只重读本地快照，**不代表重新采集**。导入不修改渠道健康、本地 quota ledger 或路由权重。

#### 内置额度导入和每周模型核对

两个任务默认关闭；`cardex serve` 运行中可重新读取配置，改动不需重启。开启示例（将这一段合并到现有 `config.json`）：

```json
{
  "scheduled_jobs": {
    "usage_import": {"enabled": true, "every": "10m", "provider_every": {"minimax": "12m"}},
    "model_check": {"enabled": false, "every": "168h"}
  }
}
```

- **额度导入**只刷新已有确认映射，不自动绑定账号。默认调用 PATH 中的 `codexbar usage --provider {provider} --format json`。没有 CodexBar 时，可用 `"command": ["/absolute/collector", "{provider}"]` 或 `"file": "/absolute/usage/{provider}.json"` 指定同格式采集源（二选一）。只配置可信命令并使用已授权账号。找不到采集源时报告 `collector_missing` 并跳过，其他 provider 照常处理。保证采集间隔小于快照时效；延长间隔不会隐式延长时效。默认采集命令是查用量，不是模型探测；自定义采集器的开销由其实现决定。
- **耗尽复查**：已启用原生采集且确认映射唯一的 Codex、Kimi、Grok、MiniMax 和 Antigravity，额度池耗尽期间改用 `scheduled_jobs.usage_import.exhaustion_every`（默认 `"15m"`，最小 `"1m"`）。复查不回退到外部采集器；原生查询失败不会解锁。额度恢复后回到正常采集间隔。
- **模型核对**默认每 168 小时一次；开启或手动运行会向定位表中的已登记模型发送极短探测，**可能消耗额度**。仅写报告，不修改渠道模型、定位、健康或红线。已知列表命令支持 Grok、OpenCode；其余 runner 仍可在 macOS 对普通 CLI 渠道探测。绑定了 engine profile、不支持的 runner 或无沙箱的平台会在报告中标明跳过。报告保存在数据目录 `schedule-reports/`。
- `cardex schedule list` 显示已开启任务；`cardex schedule run usage_import` 手动执行一次；`cardex schedule report usage_import --json`、`cardex schedule report model_check --json` 只读最后一份报告。
- **迁移 LaunchAgent**：先备份配置并开启内置导入，验证 `serve` 生成报告且快照时间推进后，再在 Mac 上手动停用原 `local.cardex.subscription-shadow`（`launchctl bootout "gui/$UID/local.cardex.subscription-shadow"`）。CardeX 不会替你停用或删除该任务。不要长期并行运行两个采集器。

##### MiniMax 原生额度采集（默认关闭）

需要一个已确认的 MiniMax 订阅映射和对应的 Token Plan / Coding Plan API key。把以下字段合并到现有 `scheduled_jobs.usage_import` 对象：

```json
{"native":{"minimax":{"enabled":true,"region":"global","api_key_file":"/absolute/private/minimax.key"}}}
```

使用仅当前用户可读的 key 文件（例如权限 `0600`）；也可省略 `api_key_file`，通过 CardeX 进程的 `CARDEX_API_MINIMAX_USAGE_KEY` 环境变量提供。该变量不传给执行器或项目验收测试，与执行器使用的 `MINIMAX_API_KEY` 分开。不要把 key 写入 `config.json`、命令行参数或共享日志。默认使用 `global`；中国大陆账号显式设置 `"region":"cn"`。原生采集只查询用量，不发模型请求，不读取 Cookie，不在快照或报告中保留 key、账号信息或原始响应。

可先用 `cardex schedule run usage_import --json` 验证，不需要启用周期任务；若要周期运行，再打开 `usage_import.enabled`。原生 key 缺失时，JSON 报告记录 `fallback_reason: collector_missing`，并使用原有的命令采集器（默认 CodexBar，若已配置 JSON 文件则用该文件）；401/403、429 和异常响应只报告状态，不触发外部回退。

##### Kimi Code 原生额度采集（默认关闭）

需要已确认的 Kimi 订阅映射和对应账号的 **Kimi Code API key**。把以下字段合并到现有 `scheduled_jobs.usage_import` 对象：

```json
{"native":{"kimi":{"enabled":true,"region":"cn","api_key_file":"/absolute/private/kimi.key"}}}
```

默认用中国区 `api.kimi.com`，国际版 key 设置 `"region":"global"`（`api.kimi.ai`）。用仅当前用户可读的 key 文件（例如权限 `0600`），或省略 `api_key_file`，通过 CardeX 进程的 `CARDEX_API_KIMI_USAGE_KEY` 环境变量提供。不要把 key 写进配置或命令行。原生路径只发送用量 GET，不发模型请求、不读 Cookie 或 CLI 登录文件、不刷新 token、不记录 key 或原始响应。窗口沿用 CodexBar：`primary` 为周额度、`secondary` 为短周期（通常 5 小时），`kimi-monthly` 为 API 返回的共享月池；Code 月度分项不是独立额度。

使用 `cardex schedule run usage_import --json` 手动验证；周期导入另需开启 `usage_import.enabled`。缺 key 时以 `fallback_reason: collector_missing` 记录并回退至已配置的命令或文件采集器；401/403、429 或异常响应不回退。

##### Codex CLI 原生额度采集（默认关闭）

需要已确认的 Codex 订阅映射，且 CardeX 进程的 PATH 中有已登录对应 ChatGPT 账号的 `codex`。把以下字段合并到现有 `scheduled_jobs.usage_import` 对象：

```json
{"native":{"codex":{"enabled":true}}}
```

CardeX 通过本地 `codex app-server` 调用 `account/rateLimits/read`，不读取登录文件、Cookie 或主动刷新 token，也不发送推理请求。Codex CLI 仍可按其正常机制自行续期；如使用自定义 `CODEX_HOME`，应设置在 CardeX 进程环境中并确认它对应同一映射账号。沿用 CodexBar CLI 的 `primary`（短周期，通常 5 小时）和 `secondary`（周）窗口；credits 余额按独立采集时间保存。

使用 `cardex schedule run usage_import --json` 手动验证；周期导入另需开启 `usage_import.enabled`。找不到 `codex` 时报告 `fallback_reason: collector_missing`，使用已配置的外部采集器；未登录、协议异常或超时只记录状态，不触发回退。

##### Grok Build CLI 原生额度采集（默认关闭）

需要已确认的 Grok 订阅映射，且 CardeX 进程的 PATH 中有已登录对应账号的 Grok Build CLI。把以下字段合并到现有 `scheduled_jobs.usage_import` 对象：

```json
{"native":{"grok":{"enabled":true}}}
```

CardeX 启动 `grok agent stdio`，只调用初始化和 `_x.ai/billing`，由 CLI 使用自己的登录状态。CardeX 不读取 `auth.json` 或 Cookie，不传 xAI 平台 API key，不发推理请求。若使用自定义 `GROK_HOME`，应设置在 CardeX 进程环境中并确认它对应已绑定的订阅账号。

订阅额度沿用 CodexBar 的 `primary` 窗口。只有预付余额时，订阅额度仍为未知；如果账单明确返回预付余额为零，且没有报告可用的订阅额度，则接入现有 Grok 402 锁存，不改渠道健康或不可用计数。和原来的 402 锁存一样，需要比锁存更新的可用订阅额度快照才能自动恢复，单有正的预付余额不会自动恢复。

使用 `cardex schedule run usage_import --json` 手动验证；周期导入另需开启 `usage_import.enabled`。找不到 `grok` 时报告 `fallback_reason: collector_missing`，使用已配置的外部采集器；默认 CodexBar 命令限定 `--source cli`，不启用网页回退。自定义外部采集器也应配置为不读 Cookie。未登录、协议异常或超时不回退。

##### Antigravity CLI 原生额度采集（默认关闭）

需要已确认的 Antigravity 订阅映射，以及 CardeX 进程的 PATH 中有已登录对应账号的 `agy`。把以下字段合并到现有 `scheduled_jobs.usage_import` 对象：

```json
{"native":{"antigravity":{"enabled":true}}}
```

CardeX 先运行 `agy --version`；只有能确认版本达到 `1.1.11` 才调用结构化 `/usage`。旧版或无法识别的版本不调用 `/usage`，记录 `fallback_reason: unsupported_cli_version`，与缺少 CLI（`collector_missing`）一样回退至外部采集器。默认 CodexBar 回退限定 `--source cli`；自定义采集器也应避免读 Cookie 和 OAuth 文件。CLI 未登录、异常输出和超时不回退。

CardeX 复用 agy 自己的登录状态，不读 Cookie 或 OAuth 文件，不发推理请求。Gemini 和 Claude/GPT 各额度池分别记录，保留 CodexBar 的 `antigravity-quota-summary-<bucketId>`（包括 ID 内的空格）；周期来自报告的窗口元数据，不从距重置的剩余时间推算。手动验证用 `cardex schedule run usage_import --json`；周期导入另需开启 `usage_import.enabled`。

原有六家来源审计基于 [CodexBar `1f6da9b`](https://github.com/steipete/CodexBar/tree/1f6da9bec44455288ddee5ef6f3617a803d8eb2a)，Antigravity 与 MiniMax 按 [CodexBar 0.86.0](https://github.com/steipete/CodexBar/tree/v0.86.0) 的源码与脱敏夹具验证，未用真实账号探测：

| 供应商 | 已有可靠采集路径 / 本次接受的 JSON `source` | 用户决定授权后如何取得 | 不混淆的边界 |
|---|---|---|---|
| [Codex / ChatGPT](https://github.com/steipete/CodexBar/blob/1f6da9bec44455288ddee5ef6f3617a803d8eb2a/docs/codex.md) | 官方 Codex app-server `account/rateLimits/read`：`codex-cli`；wham usage：`oauth` | 已登录 Codex CLI，或授权 CodexBar 复用 OAuth；CLI 模式 `--source cli` | 订阅窗口并非每模型独立余额；额外 `credits` 只按 credits 标记，不换算美元 |
| [Claude](https://github.com/steipete/CodexBar/blob/1f6da9bec44455288ddee5ef6f3617a803d8eb2a/docs/claude.md) | `/api/oauth/usage`：`oauth` | Claude Code OAuth 需 `user:profile`；CodexBar `--source oauth`；普通推理 key 不够 | 不接受 Admin API 组织 spend；本次不接受 PTY/web 兜底 |
| [Cursor](https://github.com/steipete/CodexBar/blob/1f6da9bec44455288ddee5ef6f3617a803d8eb2a/docs/cursor.md) | 已登录应用/网站的 usage-summary、usage-status：`web`；私有接口可能变动 | 用户选择是否让 CodexBar 复用 Cursor 会话；CardeX 不读 Cookie | 保留统一周池与窗口名，不拆给各模型；不导入按需 spend 为订阅余额 |
| [Grok](https://github.com/steipete/CodexBar/blob/1f6da9bec44455288ddee5ef6f3617a803d8eb2a/docs/grok.md) | 官方 CLI ACP `_x.ai/billing`：`grok-cli`；CLI-proxy billing：`grok-cli-proxy` | 已登录 Grok CLI，优先 `--source cli`；代理路径由 CodexBar 管理授权 | 团队账号若只有 identity 则 unknown；不接受浏览器/gRPC-web 兜底 |
| [Gemini](https://github.com/steipete/CodexBar/blob/1f6da9bec44455288ddee5ef6f3617a803d8eb2a/docs/gemini.md) | Code Assist `retrieveUserQuota`：`oauth-api` | Gemini CLI Google OAuth + quota project；CodexBar `--source api`；部分消费者订阅不支持 | 仅 CLI/Code Assist 池，不混入 Gemini app 网页或 Antigravity |
| [Kimi Code](https://github.com/steipete/CodexBar/blob/1f6da9bec44455288ddee5ef6f3617a803d8eb2a/docs/kimi.md) | `/coding/v1/usages`：`Kimi Code API key` / `Kimi Code CLI` | 用户可在 [Code Console](https://www.kimi.com/code/console) 创建专用 key，仅交给 CodexBar；或复用已登录 Code CLI | 不是 Moonshot API 余额；本次不接受 `Kimi web cookie`；若不授权 Cookie enrichment，应在 CodexBar 中关掉 Cookie source |
| [Antigravity](https://github.com/steipete/CodexBar/blob/v0.86.0/docs/antigravity.md) | `cli` | `codexbar usage --provider antigravity --source cli --format json` | Gemini 与 Claude/GPT 的额度桶分别保留；不当作 Gemini CLI 的 Code Assist 额度 |
| [MiniMax](https://github.com/steipete/CodexBar/blob/v0.86.0/docs/minimax.md) | Coding Plan API：`api` | 在 CodexBar 完成授权后用 `codexbar usage --provider minimax --source api --format json` | 不接受 Web 会话或账单金额；执行器是 Claude 时也用 `--provider minimax` |

窗口保留 CodexBar 的 extra 窗口 ID；`primary`、`secondary`、`tertiary` 用自身的槽位名作 ID，不代表固定的额度周期。周期仅按已知的窗口时长标记为 `5h`、`daily`、`weekly` 或 `monthly`，不从显示标题猜测。旧快照仍可读取；重新导入后才有新增元数据。

本次不接入浏览器抓取、API 账单金额、本地 token 估算或 CodexBar `cost`。不具备上述来源、未授权、响应不可读或字段不足时继续 unknown。验证适配器而不访问任何真实账号：`go test -v ./internal/quota ./internal/board ./cmd/cardex -run 'Subscription|CodexBar|ChannelImportUsage'`。


> ⚠️ 看板**没有鉴权**，只绑定本机或 Tailscale 等私有地址，不要用 `0.0.0.0` 暴露到公网。

<details>
<summary>初始模型定位示例</summary>

升级旧库会换算已存档位以保持实际路由，旧记录保留出处。参见[档位迁移与回滚](docs/v2/tier-migration.md)。

模型 ID 要和渠道登记的一致。T3 事实核对，T2 常规开发，T1 设计与复核。

```json
{
  "positioning": [
    {"id": "starter-dev", "model": "YOUR_AUTHOR_MODEL_ID", "family": "gpt",
     "tiers": ["T3", "T2"], "capabilities": [], "preference": 1},
    {"id": "starter-review", "model": "YOUR_REVIEW_MODEL_ID", "family": "claude",
     "tiers": ["T1"], "capabilities": [], "preference": 1}
  ]
}
```

之后用 `positioning proposals` / `positioning approve` 更新。

</details>

**文档**：[使用指南](docs/v2/guide.md) · [Agent 派发指引](docs/v2/agent-guide.md) · [设计说明](docs/v2/design.md) · [派发 Skill](skills/cardex-dispatch/SKILL.md) · [从 V1 升级](docs/v2/upgrade-from-v1.md)

## 许可

[PolyForm Noncommercial 1.0.0](LICENSE)：个人、学习研究和非营利机构可直接使用；商业使用请[开 issue](https://github.com/OttoPrua/Cardex/issues) 说明用途获取授权。不是 OSI 开源许可；2026-08-03 前的版本（截至 `b1ed92b`）仍为 MIT。

## 致谢

本项目在 [LINUX DO](https://linux.do) 社区分享，感谢佬友们的反馈。
