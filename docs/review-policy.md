# 复核策略（review policy）

这份文档是 Cardex 复核规则的唯一出处。代码默认值、plan 卡提示词、`cardex-dispatch` skill 和管理会话都按这里执行。

## 一、三层开关

复核模式可以设在三层，按 **卡 → 目标 → 项目** 的顺序取第一个非空值。三层都空时按 `auto` 处理。

```
cardex project set   --id <p> --review check
cardex objective set --id <o> --review review
cardex card add ...  --review off
```

| 值 | 含义 |
| --- | --- |
| 空 / `inherit` | 沿用上一层 |
| `auto` | 由 Cardex 决定：开发类卡走 `review`，档位按改动风险定 |
| `off` | 不复核，验收通过后直接进合并队列，事件里记 `review_skipped` |
| `check` | 完成度检查：T3，只对照目标和交付物检查有没有做完，不审代码 |
| `review` | 正常复核：档位按改动风险定（见第三节） |
| `batch` | 仅目标可设。设计在冻结前复核，开发改动合并后按批次复核 |

开发类卡指 `dev`、`skeleton`、`repair`、`rebase`、`backlog`。`research`、`spike` 等卡种本来就不合并，也不进复核。

### 批次复核

用 `cardex objective set --id <o> --review batch` 启用。方向、模块、细节节点在自动冻结前都要通过一次独立复核。原有的负责人批准步骤仍然保留。手动 `cardex node freeze` 仍可直接冻结。

冻结前复核给出 `rework`、`blocked` 或 `escalate` 时，负责人会收到节点重开问题。同意后，重规划卡提出的新冻结方案也要独立复核。这条规则也适用于其他复核模式下采用 `safe` 冻结策略的细节节点。设计卡和重规划卡都不会因这次复核进入开发合并队列。

手动创建的设计复核如果没有绑定冻结提案，Cardex 会在设计卡上记录 `review_verdict`，保留设计卡的状态和返工次数。手动复核不能代替冻结前复核。

开发类卡通过验收后记录 `batch_review_deferred` 并进入合并队列。单卡显式指定 `--review check` 或 `--review review` 可增加合并前复核，返工保留原有复核要求。单卡 `off` 和 `auto` 仍参加批次复核。

自动和手动目标的开发队列清空后，Cardex 都会创建一张 T1 复核卡，对比上次通过的提交与当前集成提交。首批从第一次非空合并前的提交开始。选路排除各成员的作者模型族，只有可配置的评审渠道都来自作者模型族时才按常规排序回退。仅当前提交通过复核后，目标才能进入完成候选。没有代码变化的目标无需等待。

`cardex objective review-batch <o>` 可提前发起复核，重复执行会复用进行中的复核卡。`rework` 或 `blocked` 会提出目标问题，原范围暂停自动重试。合并修复后会复核更新的范围，也可用同一命令手动重试。

没有新差异时，命令成功退出并提示 `no batch review queued`。集成分支缺失或无法确认复核起点是当前提交的祖先时，命令会记录目标问题、报告原因并以非零状态退出。恢复分支历史后可重试。

## 二、按任务类型的推荐

| 任务 | 推荐 | 说明 |
| --- | --- | --- |
| 复杂设计（design 节点、架构方案） | 强模型出稿、强模型复核，推荐换厂商 | 由管理会话另建 T1 的 review 卡补充视角 |
| 普通开发 | `auto`（默认） | 小改动用 T3 查，高风险的用 T1 |
| 通用任务（文档、资料、截图、报告） | `check` | 只核对交付物是否齐全；缺了就补缺的部分 |
| 一次性的研究、实验 | `off` 或不设 | 卡种本身不合并 |

降低复核（改成 `off`，或者把 `review` 改成 `check`）需要先问使用者。提高复核可以直接改，事后告诉使用者。plan 卡只能写 `check` 或 `review`，写 `off` 会被忽略。

## 三、review 模式的档位

Cardex 读这次执行起点和终点之间的 `git diff --numstat`：

1. 读不到 diff：T1。
2. 改到高风险路径：T1。高风险路径包括 sandbox、permission、auth、secret、credential、token、password、migrat、schema、security、crypto、`.github/workflows/`、Dockerfile、`.plist`、launchd，以及项目的 `--forbidden` 路径。
3. 大改动（超过 600 行或 20 个文件）：T1。
4. 小改动（不超过 60 行且不超过 3 个文件）：T3。
5. 其余：和作者同档（卡上的 tier，没有就用卡种默认档）。

复核卡的事件 `review_planned` 记录模式、档位和原因。

## 四、按类目选择复核模型

在 Cardex 主目录的 `config.json` 中可按**被复核卡的种类**配置模型选择。这与第一节的复核开关独立，不改变是否复核或复核档位。示例：

```json
{
  "review_model_selection": {
    "default": "prefer_different",
    "by_kind": {
      "dev": "require_different",
      "design": "allow_same"
    }
  }
}
```

| 值 | 行为 |
| --- | --- |
| `prefer_different`（默认） | 自动路由优先选复核所需档位可用的不同模型（多个不同模型中继续优先选别族）；如果本档只有原模型可用，允许用原模型开启新的复核会话，不为换模型而升档。 |
| `require_different` | 自动选路排除原模型和已知的作者模型族。即使已知原模型，其他同族模型也不符合要求。本档没有候选时按普通路由规则尝试借用上一档，仍无候选则等待。 |
| `allow_same` | 不考虑作者模型，按普通路由规则选模型；可以选原模型，但不会优先指定它。 |

`by_kind` 可用 `dev`（开发）、`design`（设计）、`skeleton`、`repair`、`rebase` 等卡种；无被复核卡的独立复核用 `review`。未设置的类目继承 `default`，省略整段配置也可使用默认行为。作者模型取自被复核卡最近成功的尝试；同一模型通过其他渠道提供仍算同一模型。如果仅有旧记录中的作者模型族，则退回同族判断，默认保留旧的跨族选路；两者都未知时不额外限制。显式指定在默认模式下继续生效；返工复核仍保留原复核的档位和显式指定，若与强制换模型冲突则不启动。

## 五、复核结论

写在 `.cardex-result.md` 的 `## 复核结论`，第一个词是结论：

| 结论 | 处理 | 计返工 |
| --- | --- | --- |
| `pass` | 进合并队列 | 否 |
| `rework` / `missing` | 意见带回开发卡重做；`missing` 是 check 模式的写法，只补缺的部分 | 是 |
| `blocked` | 复核方无法核实（环境、权限、缺资料），开发卡转 needs_input，向使用者提问 | 否 |
| `escalate` | 复核方没把握，升一档再建一张复核卡；T1 还没把握就向使用者提问 | 否 |

review 模式的提示词借用 Codex 本地 review 的结构：只报这次改动引入的问题，按 P0–P3 标优先级，不提风格偏好；只有 P0、P1 才给 `rework`；结论后写置信度。能用脚本验证的项放进验收命令，不留给复核。


### 查看当前复核

`cardex card show <id> --review-progress` 只输出该卡的当前复核记录，可加 `--json`。普通 `card show --json` 和看板卡片也带有同一份投影；既有单行文本、`--brief` 和 `--summary` 不变。投影区分排队、暂停、等待、无路由、已启动和已吸收，并按实际尝试显示模型和复核提交。仅显示能归属于当前尝试的结论；归属冲突或缺少证据时不会猜测已通过。此信息不作为合并许可，也不改变调度或复核资格。

投影在读时比对复核结论绑定的 `reviewed_head` 与被审卡当前候选分支（`refs/heads/cardex/<obj>/c/<card>`）提交，给出 `verdict_state`：

- `current`：复核提交与当前候选一致，`verdict` 为当前有效结论。
- `stale`：候选分支已推进到新提交，旧结论不再出现在 `verdict`，而是记入 `previous`（最多保留 3 条历史结论）；看板显示灰色「已过期 · 审的是 `<短 SHA>`」。
- `unknown`：旧格式事件缺少 `verdict_coordinate` / `reviewed_head`，或候选分支已不存在，不猜测、不倒推历史。

`cardex verify <card-id> [--json]` 保持核对最新存档证据的原语义和退出码规则，额外输出 `review_state`（`current` / `stale` / `unknown`），将「历史存档证据可验证」与「当前复核结论是否仍有效」分开展示。

### 旧 head 上的 pass 不放行

自动依赖复核在收割 `pass` 时，如果已记录的复核起点（或绑定坐标的 `head`）与当前候选分支不一致，不吸收为 `pass`，写入 `review_candidate_mismatch` 并按既有路径重新排队；`rework`、`blocked`、`escalate` 保持原行为。合并队列对凭绑定 `pass` 入队的卡，在合并前比对分支当前 SHA 与该 `pass` 绑定的 `reviewed_head`：一致则按该固定 SHA 合并，不一致则拒绝合并、写入 `review_stale_at_merge` 并将卡退回 `reviewing` 重新复核。显式免审、修复/变基链与无绑定坐标的历史 `pass` 走原路径。
