# Cardex 使用说明

这份说明给 使用者（owner）。命令以 `cardex` 的 `usage` 为准。数据目录用 `--home` 或环境变量 `CARDEX_HOME` 指向你选的一个目录。

## 安装

> **给部署 Agent：** 如果发现已有 V1 数据目录，先读[从 V1 升级到 V2](upgrade-from-v1.md)。首次安装直接从下方开始。

在仓库里构建 `cardex` 二进制，放到 `PATH` 上。第一次使用先选定数据目录，再跑 `doctor`。`doctor` 会检查渠道、窗口和定位表是否能派发。

```
cardex --home /path/to/cardex-home doctor
```

`project add` 绑定仓库：`--repo` 是主 checkout，`--test-cmd` 是合并时追加的项目级检查命令，`--design-dir` 是设计文档目录。未填写 `--test-cmd` 时，存下来的仍是 `go test ./...`。它不是未填写的卡级验收：收割只跑卡上的 `acceptance`，留空则这次收割不跑项目命令。

## 配置渠道

渠道用 `channel list`、`channel show` 和 `channel set` 维护。新建时带 `--id` 和 `--runner`。已经存在的渠道可以只改其中几项。

窗口用 `--window`，形式是 `name:rule[:tokens]`。`doctor` 接受的窗口名是 `5h`、`daily`、`weekly`、`monthly`。例如日窗口固定 100 个 token：

```
cardex channel set --id ch1 --runner grok --redline 0.25 --model lumen-model --window daily:fixed:100
```

红线是 `--redline`，取值从 0 到 1，含两端。剩余比例小于或等于红线时，自动路由不再选这条渠道；目标或卡上显式写的渠道不受这道过滤。`channel check` 看当前健康和窗口。`doctor` 会指出红线越界或窗口名不在上面四个之中。

定位表决定哪个模型能做哪个等级。`positioning show` 看当前表，`positioning proposals` 列出提案，`positioning approve <id>` 让一份提案成为当前表。`positioning reject <id>` 目前返回错误，不改当前表。派发之后用 `route explain <card>` 看这次选了谁、候选等级和被过滤的原因。

接入一个新的 CLI 渠道，或者检查已有渠道时，按 [channel-setup.md](channel-setup.md) 一步步做。

## 写库前的备份

在 CardeX 数据目录的 `config.json` 设置 `"backups_dir": "backups"`，为已有数据库启用自动备份。路径可以是绝对路径，或相对于该数据目录。Windows 请在启用前手工建好备份目录，缺失时命令不会写库。新建空库时没有旧数据可备份；未设置 `backups_dir` 时沿用 opt-in 原行为（仅显式 `migrate tiers` 与 `backup --pre-upgrade` 会回退到 `<home>/backups`）。配置文件损坏或目录字段类型非法时，写入与 `serve` 启动都会拒绝继续。

自动备份按单个数据库（文件名中的 8 位 `db-key`）每小时节流一次，并在 `backups_dir` 之外使用 `<cardex.db>.backup.lock` 协调并发进程。每次成功发布后仅轮转当前数据库且时间戳不晚于当前时间的自动备份，保留最新 10 份。`serve` 运行期间后台每 10 分钟检查一次是否到期；若周期备份失败，服务保持运行并在日志中记录 `degraded`，10 分钟后重试。

迁移前强制备份（`pre-v*-to-v*-`、`pre-tier-`）、升级前备份（`pre-upgrade-`）、手工备份、无前缀历史备份以及其他数据库的备份默认全部受保护，永不自动删除。同 schema 二进制升级前可执行：

```
cardex --home /path/to/cardex-home backup --pre-upgrade
```

每份快照用独立名称保存，不覆盖历史备份。快照的只读 `PRAGMA integrity_check` 必须恰好返回一条 `ok`。之后，只有快照内容及其目录项都完成落盘，命令才继续写库或升级；无法校验、独占发布或同步备份时，命令会拒绝写库或升级。不另外依赖 `sqlite3` 可执行文件。迁移需要备份时，同一命令只保留迁移前的那一份。

在线快照是当时已提交状态的副本，不等同于撤销单条命令。恢复前先停用写入，并核对快照之后是否还有应该保留的修改。

## 创建目标

`objective add` 至少要 `--project`。常用的还有 `--title`、`--mode`、`--freeze-mode`、`--origin`。`--mode` 默认 `auto`，`--freeze-mode` 默认 `safe`。标题空着时目标会暂停。

显式指定有效的 `--origin` 时，新目标默认开启卡片 lifecycle 推送；可用 `--events off` 关闭，或用 `--events inherit` 沿用项目设置。不指定 `--origin` 时沿用项目设置，项目默认关闭。推送包含 `card_id`、`attempt_id`、`question_id` 和只读的 `next_command`。

`auto` 会自己做仓库盘点、方向和模块设计、事实研究和拆卡。`manual` 不自动生成卡，你用 `card add` 放入的卡仍会派发和合并。

`safe` 下，方向和模块冻结都来问你；细节层先走复核。`fast` 下，模块和细节在设计写明可冻结后直接冻结；方向层仍然来问你。方向层不论 `safe` 还是 `fast` 都不会自己冻结。

```
cardex objective add --project p --title 账单 --mode auto --freeze-mode fast --origin codex:<thread>
```

`objective list` 和 `objective show` 看状态。上下文压缩后用 `cardex objective brief <id>` 看当前阶段、已冻结范围、待批准事项和最近记录的决定（各显示最多三条，保留总数）。升级之前未记录时间的决定不冒充最近决定，可用 `question list` 查阅。`objective pause`、`objective resume`、`objective cancel` 改目标状态。

项目和目标可通过 `add` 或 `set` 的可重复 `--hard-rule "规则"` 写入卡片提示词共用的文本规则。每次派发和续跑都先继承项目规则，再追加目标规则；相同文本只出现一次。更新时传入整组规则，`--hard-rule=` 清除当前层；不传该参数则保留现有设置。这是提示词约束，不替代沙箱或禁改路径。

## 批量导入卡

`card import` 向一个已有目标批量建卡。默认只预览，不建目录或数据库，不记读数，不迁移库。

```
cardex --json card import --objective obj --file cards.json
cardex --json card import --objective obj --file cards.json --apply
```

`cards.json` 支持 `version: 1`，用 `cardex card import --help` 查看示例。每张卡填写 `id`、`kind`、`title`，并在 `body` 和 `body_file` 之间二选一。正文文件必须是清单所在目录里的 UTF-8 普通文件，路径按清单目录计算。另可指定 `deps`、`claims` 和 `acceptance`。`acceptance` 可以省略，导入不会补上项目命令。有明确影响范围的实施卡应写能覆盖改动模块和受影响调用方的命令，不要默认填项目级全量测试。人工明确要求的全量、集成或跨模块检查要保留。一批最多 256 张；清单上限 2 MiB、单张正文 512 KiB、整批正文 8 MiB。目标、卡和依赖 ID 上限为 128 UTF-8 字节；每卡最多 256 条唯一依赖，可达图最多 16,384 条唯一依赖边。同一张卡内重复依赖会移除，保留首次出现的顺序。不认识或重复的字段报错。

预览检查目标、重复的卡 ID、直接或间接依赖是否存在及是否成环。若冲突很多，只显示前几项。运行 `cardex serve` 时也可以预览。普通预览和 `--dispatch-preview` 都在一次只读事务中读取已提交的数据，包括尚未写回主库的 WAL 记录。预览不获取 CardeX 写锁，不改写主库或 WAL。SQLite 可能更新 SHM 中的读取标记。

没有 SQLite 旁文件时，预览按不可变方式读取主库。活动 WAL 模式下，`cardex.db-wal` 和 `cardex.db-shm` 必须同时存在，SHM 至少为 32 KiB。主库、WAL 和 SHM 必须是三个不同的普通文件，不能使用符号链接或互为硬链接。若存在 `cardex.db-journal`、旁文件不符合上述条件、主库并非 WAL 模式却有 WAL 和 SHM，或预览期间主库被替换，预览会报错退出。不要手工删除旁文件来绕过检查。

预览不预留卡 ID。`--apply` 在现有数据库的写入事务中按最新数据重新校验，整批同时成功或回滚，不覆盖已有卡。

导入命令不会执行正文或验收命令。成功导入的卡状态为 `ready`，运行中的调度器随后可能按正常流程派发，所以只对可信清单使用 `--apply`。受管执行器可以预览，不能用这个命令写卡。

## 设计时的事实研究

设计结果里的开放问题用标签区分。`[fact]` 是查一下就知道的，Cardex 派一张研究卡去查，不来问你。研究卡默认走便宜的 T3。`[experiment]` 做原型。`[decision]` 由设计卡自己权衡：问题留在设计节点上，不因此生成 使用者（owner） 的待办。`[owner]` 需要 使用者（owner） 决定。

研究卡写回 `## 事实`，按 `### Q<id>` 给结论、证据和把握。证据要能指向文件和行号。下一张设计卡的正文里会带 `## 事实摘要`。

怎样要求复查：在开放问题里写 `[fact] Q<id> 复查：` 加上原因。第一次复查会再派一张研究卡，等级从 T3 升到 T2。再写一次复查后，这题变成 decision，由设计卡自己核实，不再派研究卡。

## 回答问题

读选项用 `cardex --json question show <id>`。它给出 text、options 和 answer。普通 `question show` 只有 id 和答案，读不到选项。`question list` 包含已经回答的问题，不会自动排除。`question answer <id> <option>` 把一个已经列在该问题上的选项存下来。冻结题的选项是 `同意` 和 `拒绝`，第一个是同意。空答案不会被收下。

方向冻结、预算用尽、熔断和目标完成，都交给 使用者（owner）。管理会话只在 使用者（owner） 已经选好选项时替他提交。

使用者已批准重试时，`cardex question answer <id> approve --retry` 可在同一次写入中保存答案并将开发卡送回调度队列。它只接受调度器针对当前失败尝试发出的、明确绑定到这张卡的无输出或临时渠道故障问题，不用于预算、权限、登录、评审或设计决策。条件不满足时答案和卡都不变；旧数据没有调度器重试记录时也不自动重试。如只需记录答案，仍用不带 `--retry` 的命令；如果选项文字本身是 `--retry`，使用 `question answer -- <id> --retry`。重试由下一轮调度处理，不会在答题时启动执行器。

## 配置通知

管理会话先给自己登记一个接收者，再发一条测试。id 自己取。在这个会话里执行：

```
cardex notify add --id <自取 id> --from-origin
cardex notify test <id>
```

`--from-origin` 使用 `--origin`，没有该旗标时使用 `CARDEX_ORIGIN`。`codex:<thread>` 记成 codex 接收者，`hermes:<profile>/<session>` 记成 hermes 接收者。

Hermes 接收者读取 `<root>/control/manager-wake/hermes-inbox/<id>/*.json`。入站字段是 `schema`、`subscription_id`、`provider`、`session_type`、`session_id`、`profile`、`wake_event_ids`、`message`、`inbound_digest`、`ts`。读完后在同一目录写 `<wake>.ack.json`。确认字段是 `schema`、`wake_event_ids`、`inbound_digest`、`received_at`。`notify test` 要等这个确认文件出现才报告已经收到。

`config.json` 里一条完整的 `notify` 配置如下。`scope` 全空时这条只用来解析 origin，不主动订阅。接收者的 `events` 只接受问题种类，不接受 `merged`、`failed` 等卡片状态。非空时，主动订阅只接收匹配的问题，不接收卡片生命周期通知；留空时，范围匹配的接收者可收到所有问题种类和已启用的生命周期通知。此过滤不改变 origin 或 fallback 的路由。`root` 省略时 Hermes 收件目录落在本次数据目录。

```json
{
  "notify": {
    "fallback": "codex:thread-0001",
    "receivers": [
      {
        "id": "example-manager",
        "adapter": "hermes",
        "target": "profile-a/example-manager",
        "root": "/path/to/hermes-root",
        "scope": {
          "projects": ["p"],
          "objectives": ["obj"],
          "dir_prefixes": ["/path/to/repo"],
          "all": false
        },
        "events": ["freeze", "reopen", "breaker", "budget", "refusal", "done", "custom"],
        "enabled": true
      }
    ]
  }
}
```

`cardex notify list` 列出每个接收者以及 enabled 或 disabled。`cardex notify remove <id>` 删除一条。重复的 id 不会覆盖已有条目。

默认逐条发送已启用的卡片生命周期通知。可先对一个目标和一个可信管理落点试用 `cardex objective set --id <目标> --lifecycle-digest 30m`：从首条普通合并起等 30 分钟，按当前有权接收的地址发送汇总（含卡片 ID 和 SHA）；没有合并则不发。同类失败首报立即发送，距该地址上次成功投递满 15 分钟且还有未处理的成员才提醒；证据不足的失败单独通知。审批和问题沿用原路径。`--events off` 仍停止生命周期投递；用 `--lifecycle-digest off` 回滚，尚未送达的事件在后续调度时恢复逐条发送。

## 看板

`serve` 同时跑调度循环和只读看板。它在标准输出打印实际监听地址，用浏览器打开那个地址即可。不要自行指定被拒绝的保留端口。看板只展示，不改卡、不回答问题。

## 常见问题

- `doctor` 说某个等级没有健康渠道：给渠道补模型，并用 `positioning approve` 把该等级写进定位表。
- 目标一直暂停：`objective show` 看是不是缺标题、模式写错，或冻结模式不是 `safe`/`fast`。
- 卡停在 `needs_input`：`question list` 里有一张挂在这张卡上的问题。选好选项后用 `question answer` 提交。
- 想知道为什么没派到某条渠道：`route explain <card>` 看红线、定位和模型族过滤。若启用了均匀消耗，同一命令还会显示 `BalanceRecord`（模式、所选池、boost 优先或加权选择、reserve 与过滤原因）。
- 均匀消耗默认关闭。先 `route simulate <card> --policy balanced` 预览，再用 `route shadow` 观察影子分歧；细节见[渠道设置](channel-setup.md#均匀消耗模式balanced-consumption)。
- 复核必须换模型族。作者族和复核族相同是路由结果，不是看板显示错误。

### 恢复自动换渠道后的卡

对当前这次失败，调度器必须先发出明确的重试选择。直接用 `cardex question answer --retry <id> approve` 回答并入队，或在选择已批准后显式执行 `cardex card recover <id>`。恢复优先使用原来明确指定的卡渠道；若没有卡渠道，则使用目标渠道和型号。目标不能使用时不换其他渠道；旧的批准也不能替新的失败解锁。这个限制不改变正常的自动换渠道。

修复和变基卡的原始诊断保留在本地；发送给执行器的卡正文只有错误类别及计数。可另外用 `cardex card recover --note <code> <id>` 附加一个固定提示：`boundary-check` 检查边界、`rerun-checks` 重跑验收、`resolve-conflicts` 解决冲突。该命令不接受自由文本，不会修改状态、渠道或等待原因。较旧、没有结构化重试记录的失败不会被自动重试；暂停后也不能绕过原有阻塞。
## 只读状态快照

`cardex --home <home> snapshot --json [--card <id>]` 用一次调用返回
版本、schema、卡片状态、最新尝试及渠道/模型、最多八条已知事件的类型和时间。
不读取 prompt、卡片正文、事件 payload、完整配置或原始错误。它不探测服务，
所以 `serve` 始终为 `unknown`。

检查原数据目录需要 Linux，并且 home 的路径各层都不能是符号链接；数据库与锁等
文件也不能是硬链接。严格读取仅支持已校验的本地文件系统（ext4 系列、XFS、btrfs、
tmpfs、F2FS、overlayfs），需要 procfs 和 `O_NOATIME`。普通路径读取已完成
checkpoint 的数据库，并监视读取期间的数据文件、锁及侧文件的命名和 inode 变化。
它覆盖正常 SQLite 并发及本地路径替换并还原的竞态，不保证抵御绕过 SQLite 锁
直接修改底层文件的任意进程。Linux x86-64 在内核支持 seccomp、
可用 procfs 和 `O_NOATIME` 的情况下，还能使用现有 SQLite WAL 锁读取活动数据库。
同一次快照只包含一次事务内已提交的记录，不初始化、修复或创建 WAL/SHM，
也不迁移 schema。检测到日志文件不匹配、文件替换或保护条件不满足时，
会返回不可用，不把可能过时的主文件当作实时状态。

macOS、Windows 等其他平台或缺少必要内核保护时，应先由正常流程准备不再写入的
备份，确认已完成 checkpoint，再用
`cardex --home <备份目录> snapshot --json --checkpointed-copy [--card <id>]`。
备份要包含数据库和原有锁文件，且读取时不能被替换或写入。此路径不要求
`O_NOATIME`，备份自身的访问时间可能变化。不要单独复制使用中的主文件，也不要手工删除 WAL/SHM 绕过检查。

## 主机和浏览器验收

需要浏览器的卡用 `cardex card add … --require browser`。在 macOS 上，主机会在 Seatbelt 外启动 Chrome，保留 Chrome 自身的沙箱。测试通过 `CARDEX_BROWSER_CDP` 连接。需要人工确认的主机或浏览器行为写入 `cardex objective add … --check "检查项"`，可执行命令用 `--acceptance`。

用 `cardex card show <id> --summary` 查看验收详情。`go test -json` 或 `-v` 输出单项测试结果时，摘要显示 `passed`、`failed`、`skipped`。只有包级 `ok` 时不推断测试数。

以下情况保留候选提交，卡进入 `needs_input`，不消耗返工次数。

- `baseline_env_blocked` 表示每条失败命令在基线上也失败，失败用例完全一致。先检查基线和主机环境。失败的基线缓存会重新验证。
- `acceptance_all_skipped` 表示某条 Go 测试命令退出码为零，但只观察到跳过、没有通过的用例。检查跳过条件和所需资源后再验收。

多条命令一起验收时，若还有非零退出的命令，只有这些失败都与基线完全一致时才同时标记全跳过。否则保留原始失败诊断，按原有规则处理返工或无效命令。

## 查验卡片的运行记录

`cardex verify <card-id> [--json]` 核对最新一次尝试与其摘要、当前卡面声明的完整验收命令顺序及结果。如果是复核卡，也要求明确记录的复核结论和 P0/P1 列表，并额外输出 `review_state`（`current` / `stale` / `unknown`）区分「历史存档证据可核」与「该结论相对当前候选是否已过期」（不改变退出码）。它核对已有记录，不是防篡改证明。命令不重新跑测试、不启动执行器、不用旧尝试顶替最新一次；缺证据会说未核实并返回非零状态。普通卡没有验收命令时结果是未完成，不能当成已经跑过项目测试。

**为什么运行 `serve` 时可能看到 `incomplete`？** 只要数据目录中存在 `cardex.db-wal`、`cardex.db-shm` 或 `cardex.db-journal` 中的任一文件，`cardex verify` 和增强回执都不能给出 `verified`。`serve` 持有 WAL 时，主文件可能还没有最新提交。为避免误报，`verify` 在打开数据库前就会报错并以非零状态退出，增强回执会把原本的 `verified` 降为 `incomplete`，并在 `attention` 中标记 `snapshot_unavailable`。等数据库正常完成检查点且这些文件消失后再核验，不要手工删除它们。

## 固定运行环境的 PATH

可在 CardeX 数据目录的 `config.json` 写入 `"runtime_path": ["/absolute/tools/bin", "/absolute/other/bin"]`。顺序就是普通可执行文件的查找优先顺序；配置后用它替换 CardeX 进程的继承 PATH。Windows 的验收 shell 如显式设置 `CARDEX_SH` 会优先采用它，未找到 shell 或 Git 时，旧版兼容逻辑仍可能检查启动时的 PATH；工具自身也可以指定绝对路径。请填写本机真实、可信的绝对目录，Windows 使用绝对盘符路径。Unix 会在末尾补齐标准系统目录；不配置时，仍沿用父进程 PATH 并按原有方式补齐系统目录。新启动的命令和调度器 worker 生效，已经运行的进程不受影响。整个配置文件失效而无法解析时，沿用原有默认查找；已读到的 `runtime_path` 若类型或路径无效会报错。纯只读取证的 `verify` 和 `snapshot` 不读取此配置。 如果已有数据库，单独执行 `cardex channel set --id <id> --health degraded` 或 `--health auth_failed` 仍可停用渠道，不会调用外部工具或绕过重新启用及其它修改的配置检查。

grok 渠道无人值守时，可在 `config.json` 的 `grok_approval` 里按渠道或目标选择命令白名单（`allowlist`）或全部自动批准（`always`），不写则保持原行为。写法、生效顺序和两种模式的风险差异见 [grok 渠道的无人值守授权模式](../grok-approval.md)。

### 取消目标及其未完成卡片

`cardex objective cancel <id>` 只改变目标状态。需要同时取消目标内尚未完成的卡时，先停止同一数据目录的调度器并等待在途工作结束，再用 `cardex objective cancel <id> --cascade --json`。有未结束的尝试、正在执行或收割的卡、或未处理的合并队列时会拒绝，不会中止任何进程。命令不会替操作者停派；不要与仍在运行或即将启动的调度器并用。

目标与卡片改动及审计记录在一个事务里。已完成、已合并、已失败、已取消的卡和只读历史不变，其它目标、Git 工作树、尝试记录及决策记录也不变。相同范围重跑不会再生成空审计。
