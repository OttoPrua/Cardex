# Cardex 派发指引（给管理 Agent）

这是管理 Agent 的按需参考，不必通读。日常派发从 [派发 Skill](../../skills/cardex-dispatch/SKILL.md) 进入。

已验证该目标的通知能送达当前线程时，不做例行巡检，只处理需要行动的通知。主动巡检次数为 0。不要新增定时巡检。没有可靠通知且眼下有明确等待事项时，只执行一次 `cardex wait <id> --until <status> --timeout 5m`，超时就停，不续跑短等待。确实需要查进度时，先用 `cardex card list --objective <id> --fields id,status --changed-since <RFC3339-cutoff>`；与上次查询的时间窗略有重叠，按卡 ID 去重，且只在这个重叠窗口内去重。同一 card ID 重派后的下一轮仍在范围内，不能跨轮次永久去重。读到增强回执之后，不能只按 card ID 去重；`card_id`、`attempt_id` 或状态不同就是新结果，`verify_result`、`review_state` 或 `attention` 变化同样是新结果。没有变化就停，不读取 summary。

本轮收到卡结果时，收集这些 card ID，执行一次 `cardex --json card show <ids...> --receipt --evidence`。常规核验默认读这份增强回执，一次取回最新 attempt（`attempt_id`、`attempt_index`、`attempt_state`、`outcome`）、候选（`base_commit`、`attempt_head`、`candidate_head`）、验收状态（`acceptance_state`、`acceptance_total`、`acceptance_failed`、`acceptance_missing`）、`verify_result`、复核新鲜度（`review_verdict`、`review_head`、`review_state`）和 `attention` 原因。增强回执只陈述已核实事实：不授予批准，不是 `safe_to_merge`，不要把一行摘要当成验收证明。`verify_result` 为 `verified` 与 `cardex verify` 同一判定要求，不降低 verified，也不改变合并门禁。正常结果记录并结束，不读逐卡 `--summary`，也不逐卡 verify。正常卡指 `attention` 为空、证据齐全、复核未过期、状态可以确认。10 张已有结果的正常卡，结果分流最多一次 receipt 查询，且没有逐卡 verify。正常卡的逐卡 summary 查询从每张一次降到零，下降至少 70%。普通 `cardex --json card show <ids...> --receipt` 仍可用，并保持旧的八字段（`id`、`status`、`outcome`、`review_verdict`、`review_head`、`merged`、`summary_first_line`、`pending_question_id`）；不要要求改变旧的八字段格式。`review_state` 为 `unknown` 不是已批准的跳过；已批准的跳过只表示为 `review_required` 为 false 且 `review_phase` 为 `skipped`。只有 `attention` 非空、证据缺失、复核过期或状态无法确认时，才逐卡展开 verify 或详情，漏报数为 0：owner-only、失败、待决问题、复核过期。owner-only（首行是 `owner-only`，或 Hermes 唤醒头包含 `owner-only=true`）转交 使用者（owner），不调查；转交时带上已经拿到的 receipt，不另开 summary。失败（状态 `failed`、非空 outcome 不是 `passed`，或复核结论不是 `pass` 也不是 `unknown`；空的复核结论视为 `unknown`）用 `cardex card show <id> --summary` 展开。待决问题（`pending_question_id` 非空，或状态 `needs_input`）用 `cardex --json question show <id>` 展开，这不代替 使用者（owner） 拍板。复核过期（复核结论不是 `unknown` 且 `review_head` 为 `unknown`，或 `review_state` 为 `stale`）用 `cardex card show <id> --summary` 和 `cardex verify <id>` 展开。证据缺失或状态无法确认（`verify_result` 为 `incomplete`、`acceptance_state` 为 `unknown`，或含 `snapshot_unavailable`）用 `cardex verify <id>` 展开。其余非空 `attention` 只对那一张卡展开 summary 或 verify。例行 receipt 分流不代替调查：为回答事实而派出的 research 卡，仍只读它的 `card show --summary` 和结果里的 `## 事实`。

当 `serve` 持有 WAL，或 `cardex.db` 旁仍有 `-wal`、`-shm`、`-journal` 任一文件时，`cardex verify` 和增强回执都不能报告 `verified`。此时 `verify` 可能直接报错，增强回执会把原本的 `verified` 降为 `incomplete` 并标记 `snapshot_unavailable`。这表示无法确认最新快照，不能据此判定验收失败。详见[查验卡片的运行记录](guide.md#查验卡片的运行记录)。

用 `--home <数据目录>` 或 `CARDEX_HOME` 指定数据目录。命令细节见 `cardex <命令> --help`。

## 会话轮换

一线程一目标。上下文约 8 万 token 或阶段结束时，用 `cardex objective brief <id>` 和待办交接，新线程从 brief 恢复，不重读整份文档。先用 `cardex --json notify list` 核对旧订阅的范围和事件。用新线程的 origin 执行 `cardex notify add --id <新订阅> --from-origin --objective <目标>`；如需沿用事件过滤或 Hermes 收件根目录，保留相应的 `--events` 和 `--root`。重复 id 不覆盖。

用 `cardex notify test <新订阅>` 确认收得到。只有旧订阅的全部范围和事件都已有接收者接替时，才执行 `cardex notify remove <旧订阅>`；单目标订阅不能替代项目级或多目标订阅，其他目标尚未迁移时保留旧订阅。

迁移只替换注册接收者；不会改已存的 origin 或配置里的 fallback，旧 Codex 线程仍可能收到这些路由的消息。新派发使用新 origin，并在新线程用 `question list` 和 `blockers` 对账未结事项。

可建议 Otto 将管理用 Codex profile 的 `model_auto_compact_token_limit` 设为约 `80000`；由他本人确认并配置。

## 一、为什么有 Cardex

Cardex 是一个目标驱动的编程派发器，跑在本机上，目的是把 使用者（owner） 手里的多家订阅和 API 额度高效地用起来。

- **质量第一，省 token 第二。** 宁可多派一张复核卡，也不要把没验证过的改动合进去。
- **能并行就并行。** 锁只锁卡声明要改的符号，不锁整个 worktree，也不锁整个功能。
- **约束能少就少。** 只有少数几条硬底线会阻断流程：写域冲突、预算硬上限、不泄露密钥、不越权 push/安装/删除、冻结的路由，以及测试必须通过。格式不对、字段缺失这类问题，Cardex 会自己补全或者修正，不会因此判卡失败。
- **按结果验收。** 只看测试有没有过、复核有没有过、改动是不是落在写域里，不检查执行过程是否每一步都合规。回执和证据由事件日志自动记下来，不需要执行者手写。
- **机械的事交给 Go，需要判断的事交给卡。** 派发、合并、预算和门禁都是确定性逻辑。设计、拆卡、复核和重规划本身也是卡，会路由给合适的模型去做。除了入队时分级，Cardex 自己不调用模型。

所以你在派活时：

1. 卡要写清楚做什么、怎么算完成。至于流程细节，交给 Cardex。
2. 别为了“保险”额外加门禁。想加约束，先说清楚它防的是哪一类真实发生过的失败；说不出来就不加。
3. 普通卡失败时，继续推进没有依赖它的卡。若合并收尾错误会让同一候选反复运行昂贵验收，按[重复验收处理指引](#合并收尾失败后的重复验收)暂停受影响的目标。

## 二、基本对象

| 对象 | 是什么 | 常用命令 |
| --- | --- | --- |
| project | 一个仓库，带主 checkout、默认测试命令和设计目录 | `project add\|list\|show\|set` |
| objective | 一个目标，带验收、预算、优先级和模式；所有卡都挂在某个目标下 | `objective add\|list\|show\|set\|pause\|resume\|cancel` |
| node | 设计树上的一个节点（方向、模块、细节），带开放问题和冻结状态 | `node list\|show\|freeze\|reopen` |
| card | 一个工作单元 | `card add\|list\|show\|cancel\|retry\|pause\|resume\|revive` |
| attempt | 一张卡的一次执行，用独立的 worktree 和分支 | 在 `card show` 里查看 |
| question | 需要拍板的问题 | `question list\|show\|answer` |
| channel | 一条执行渠道，对应 runner、模型、并发、额度窗口和红线 | `channel list\|show\|set\|check` |

## 三、怎么选目标模式

| `--mode` | 会自动生成的工作 | 适合 |
| --- | --- | --- |
| `auto`（默认） | 自己做仓库盘点、方向和模块设计、事实研究、拆卡和重规划。只在需要拍板时来问。 | 需求还模糊，或规模比较大 |
| `manual` | 不自动生成卡：不做盘点，也不生成设计卡、拆卡卡或重规划卡。`card add` 放入的卡仍会派发和合并；派发、收割、复核和合并队列照常运行。 | 需求明确的小改动和修 bug |

`manual` 不阻止已有卡的派发和合并。加卡后要先读回再跑时，用 `objective pause <id>`，读完再 `objective resume <id>`。这不是 `manual`。

- **`--freeze-mode safe`**（默认）：方向和模块冻结都交给 使用者（owner）；细节层先走复核。**`fast`**：模块和细节在设计写明可冻结后直接冻结；方向层仍然交给 使用者（owner）。方向层不论 `safe` 还是 `fast` 都不会自己冻结。

设计按层冻结，设计和开发交替推进，不要求一开始就把设计全部定下来。这样既不会卡在“设计没定完就不能开工”，也不会出现“开发跑偏却没人知道”的情况。

## 四、怎么写一张卡

```sh
cardex --home ~/.cardex card add --objective <目标> --kind dev --tier T2 \
  --title '一句话说清做什么' \
  --body '背景、要改什么、不要动什么、怎样算完成' \
  --claim internal/foo/bar.go=Parse --claim internal/foo/bar_test.go \
  --acceptance 'go test ./internal/foo/...' \
  --dep <前置卡> --origin codex:<thread>
```

| 参数 | 用途 | 为什么 |
| --- | --- | --- |
| `--kind` | 卡的种类，见下表；默认 `dev` | 不同种类有不同的默认等级和收尾方式，例如研究卡不合并 |
| `--tier` | T3 查事实，T2 常规开发，T1 设计和复核；留空时入队自动分级 | 按难度用合适档位的模型，省下强模型的额度 |
| `--claim` | 声明要改的文件，或者 `文件=符号` | 写域只锁这些符号，同一个文件里互不相干的改动可以并行。声明之外的顺带改动会在合并队列里检测冲突，有冲突时自动派变基卡，不会事先拒绝派发 |
| `--acceptance` | 卡级验收命令，可以写多条 | 收割只跑写下的命令。留空不会改跑项目 `--test-cmd`，也不表示候选已经跑过项目测试 |
| `--dep` | 依赖的卡 | 依赖关系构成 DAG，前置卡完成后这张卡才派 |
| `--require` | 能力要求，例如 `web`（要能联网搜索）、`goal_mode`（走 Grok 原生 `/goal`）、`browser`（要跑浏览器测试，见第六节） | 路由只选具备这些能力的模型；`browser` 由 host 提供，不影响路由 |
| `--base` | 起点 commit；默认是集成分支的 HEAD | 需要基于某个特定版本做的时候才填；填了不存在的 commit 会直接失败，不会静默改用别的起点 |
| `--sandbox` | `on`、`off`，空表示沿用项目设置（`project set --sandbox`），见第六节 | 正式收尾任务需要在沙箱外跑 |
| `--review` | `auto`、`off`、`check`、`review`，空表示沿用目标和项目，见 [复核策略](../review-policy.md) | 文档类交付物用 `check` 省额度；高风险改动用 `review`；降低复核要先问使用者 |
| `--origin` | 派卡会话，形式是 `kind:id` | 需要拍板的问题和熔断通知会推回这个会话 |

常用卡的种类：`dev` 实现，`research` 带证据回答事实问题（不合并），`spike` 实做验证（不合并），`design` 推进一个设计节点，`skeleton` 先定接口和桩，`backlog` 低风险的积压活，用来填渠道剩余额度。`review`、`repair`、`rebase`、`replan` 通常由 Cardex 自动派出，不需要手动建。

写卡的原则：

- 一张卡做一件能独立验收的事。可以并行的部分拆成多张卡，并分别声明写域。
- 有明确影响范围的实施卡，验收覆盖改动模块和实际受影响的调用方，不要默认写成项目级全量测试。人工明确要求的全量、集成或跨模块检查必须保留，不要跳过。不要给每张局部卡重复填写同一条项目级全量命令，除非这张卡的风险或验收要求确实需要。
- [批量派发](guide.md#批量导入卡)时只声明真实依赖。需要先读回再开跑时，先 `objective pause <id>`，全部读回后再 `objective resume <id>`。
- 正文要写清楚“不要动什么”。这比写清楚“要做什么”更能防止改动越界。
- 卡建好以后，可以 `cancel`、`retry`、`pause`、`resume`、`revive`，但卡本身的字段不能改。想换个做法，就取消旧卡再建一张新卡。

## 五、Cardex 会自动做的事

- **路由**：按等级、能力和定位表，在同一档里优先选离额度刷新最近、而且还有余量的渠道。剩余额度低于红线的渠道不会被自动选中。路由只在派发前决定，运行中不会改道。想知道为什么选了某条渠道，用 `route explain <card>` 查。
- **复核**：每张开发卡完成后按复核模式处理（规则见 [docs/review-policy.md](../review-policy.md)）：`off` 直接合并，`check` 派一张 T3 完成度检查卡，`review` 按改动大小和风险选 T3 到 T1 的复核卡。优先换模型族，没有别族时同族也可以。复核要求返工时，复核意见会带进下一次执行；复核方无法核实（`blocked`）转使用者，没把握（`escalate`）升一档重审，这两种不计返工。返工超过上限就升级处理。
- **合并队列**：所有卡串行合并。合并时先跑卡上写下的验收命令，再追加项目的 `--test-cmd`（`project add` 未填写时仍是 `go test ./...`）。卡级验收留空不会取消这次追加，收割也不会因此改跑它。遇到冲突或者测试变红，会自动派修复卡或变基卡。
- **熔断**：连续失败、同一个错误反复出现、测试变红或者没有进展时，停掉这条分支并上报。其他分支照常推进。
- **额度和认证问题**：从这张卡自己的分支接着做。没有合适的渠道就等待或提问，不会悄悄换别的工具。
- **代理**：在 `config.json` 里配一条 `proxy`，serve 和所有渠道的执行器就都走它；也可以给单个渠道设成直连或者单独覆盖。用 `cardex proxy show` 和 `cardex proxy check` 查看当前设置。

## 六、沙箱开关（`--sandbox`）

**默认在沙箱里跑。** 在 macOS 上，每次执行都包在 Cardex 的 seatbelt 沙箱里，只能写自己的 worktree 和这个执行器自身需要的目录。原因是开发、复核和返工都是在模型自主操作的情况下进行的，沙箱是防止它误删、误写工作区以外文件的最后一道边界。codex、claude、agy、grok 自带的沙箱或权限确认已经关掉，统一由这一层把关；macOS 本来也不允许在受限沙箱里再套一层沙箱。

**`--sandbox off` 让整张卡在沙箱外跑。** 适用于在沙箱里根本做不成的正式任务，通常出现在最后阶段：

- 签名、打包、发布、安装到本机路径；
- 需要读写钥匙串、系统配置，或者工作区以外的项目目录；
- 需要访问真实设备、本机服务，或者其他被沙箱拦住的资源。

使用规则：

1. 只在 使用者（owner） 明确要求，或者已经批准了这张卡要在沙箱外跑的时候，才设 `off`。不要因为“沙箱里报错了”就自己关掉沙箱，先确认失败原因确实就是沙箱。
2. 只给真正需要的那一张收尾卡设 `off`。前面的开发、复核和测试卡继续留在沙箱里。
3. 这个开关只能在 `card add` 时设定，之后不能修改。Cardex 自动派出的复核、修复、变基卡一律在沙箱内运行。所以要在沙箱外跑，必须由你显式新建一张卡。
4. 在沙箱外跑的每次执行，都会在事件里记一条 `sandbox_skipped`（内容是 `sandbox off`），用 `card show` 能查到。
5. 写这种卡时，正文要比平时更具体：写清楚会动到哪些路径和资源，以及哪些操作不能做，例如“不推远端、不删目录”。

### 浏览器卡（`--require browser`）

macOS 的 seatbelt 不能套两层，所以 Chrome 在卡的沙箱里起不来自己的沙箱，会直接崩（`target_crashed`）。要在卡里跑浏览器测试，就给卡加 `--require browser`，**不要**为此把沙箱关掉，也不要给 Chrome 加 `--no-sandbox`。

带这个标记的卡，每次执行前 host 会在沙箱外替它启动一个无头 Chrome，Chrome 自己的沙箱照开：

- 只监听 `127.0.0.1`，端口每次随机；
- 用这次执行自己的临时用户目录 `attempts/<id>/browser/profile`；
- 执行结束（正常结束、取消、超时，或者 host 挂掉后由 reconcile 清理）时，Chrome 的整个进程组被杀掉，临时目录删除。`attempts/<id>/browser/chrome.log` 保留，排查用。

执行器拿到两个环境变量，测试里连过去，不要自己启动浏览器：

```js
// Playwright
const browser = await chromium.connectOverCDP(process.env.CARDEX_BROWSER_CDP);
const context = browser.contexts()[0] ?? await browser.newContext();
// Puppeteer: puppeteer.connect({ browserURL: process.env.CARDEX_BROWSER_CDP })
```

- `CARDEX_BROWSER_CDP`：`http://127.0.0.1:<port>`
- `CARDEX_BROWSER_CDP_WS`：浏览器级的 `ws://` 地址
- `NO_PROXY` 里会自动加上 `127.0.0.1,localhost`，渠道代理不会拦住这条连接。

Chrome 的位置按顺序找：环境变量 `CARDEX_CHROME`、`config.json` 里的 `browser.chrome`、系统默认安装位置。找不到或者 30 秒内没起来，这次执行直接失败（事件 `browser_start` 里有原因），执行器不会启动。

注意：

- Cardex 自动派出的复核、修复、变基卡不继承 `browser`。
- 第一版是裸 CDP 端口：卡运行期间，本机任何进程（包括并发的其他卡）找到这个端口都能操控这个 Chrome。不要在浏览器卡里登录真实账号或放敏感数据。以后会升级成带随机路径的 launchServer。
- Chrome 只拿到基本环境变量（`PATH`、`HOME`、语言、代理等），拿不到各渠道的 key。
- 事件 `browser_start` 带 `error` 表示没起来，这次执行到此结束，不会再有 `browser_stop`。

## 七、哪些事必须交给 使用者（owner）

以下情况由 使用者（owner） 拍板，管理 Agent 不能自己代选：方向层冻结、safe 模式下的模块冻结、重开已冻结的节点、预算用尽、熔断、目标完成，以及 `positioning approve`（采纳模型定位提案）。

只有在 使用者（owner） 已经明确选好之后，你才能用 `question answer <id> <选项>` 替他提交。先用 `cardex --json question show <id>` 读出选项。对方没回复不等于同意。

另外这些操作也要先问：推远端、开 PR 或合并到 main、发 Release，替换本机正在用的 `cardex` 二进制或者修改 launchd 配置，以及花钱的真实模型测试。

## 八、排查

- 卡住时先看 `cardex blockers --objective <id>`；`needs_input` 再看 `question list`。
- 只在有具体路由或渠道问题时用 `route explain <card>`、`channel check`、`doctor` 或 `proxy check`。

更完整的说明见 [使用指南](guide.md)、[设计说明](design.md)、[本轮目标](goals.md)，以及 [派发 Skill](../../skills/cardex-dispatch/SKILL.md)。

### 合并收尾失败后的重复验收

v2.4.0 的合并队列先运行验收，再移除卡的工作树，最后记录合并完成。验收已通过而工作树清理失败时，下一轮调度可能对同一候选重新运行验收。单次命令的超时只约束本轮；手动模式的目标也会进入合并队列。

以下提示可复制到使用 v2.4.0 的项目开发管理会话：

```text
你负责本项目的 Cardex 开发管理。普通卡沿用项目流程；对于批量克隆文件、全量构建等高成本验收，请给每次运行分配独立临时目录，并核对清理结果。

派工时要求执行器保留 Cardex 创建的工作树登记。遇到 Git 权限错误或分支占用，保留改动和候选提交，回报卡号、attempt、路径和原始错误，交由宿主管理者处理。不要改写工作树的 .git 指针、迁移 Git 管理目录或修改钩子来完成交付。

验收已通过、工作树清理失败且卡仍在合并队列，或同一候选和基线已意外重复启动高成本验收时，执行 cardex objective pause <objective-id>。用 cardex objective show <objective-id> --json 回读目标状态，并检查已启动的验收子进程。暂停影响该目标的后续合并调度，在途命令可能仍在运行。

恢复前，请有权限的宿主维护者核对主仓库的 git worktree list --porcelain、工作树 .git 所指的管理目录、该目录指回的工作树，以及分支和候选提交。保全未提交成果与验收输出，修复失败的收尾步骤。不要盲目 retry、强删工作树、手改数据库或直接标记已合并。若登记或成果仍无法核实，保留现场并报告阻塞原因。

确认候选可恢复、故障已排除，并看清同目标内哪些卡会随之恢复后，执行 cardex objective resume <objective-id>，观察第一轮直至收尾完成。若相同错误再现，重新暂停该目标，报告卡号、attempt、工作树、错误、重跑次数及在途进程。其他目标照常推进。
```
