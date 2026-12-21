---
name: cardex-dispatch
description: Manage Cardex objectives and cards from Codex or Hermes.
---

# Cardex dispatch

Use `--home` or `CARDEX_HOME`. One thread per objective.

- **Resume:** `cardex objective brief <id>`. At ~80k context or phase end, hand off the brief and pending actions to a new thread. [Migrate notifications](../../docs/v2/agent-guide.md#会话轮换); remove only fully replaced subscriptions.
- **Management polling:** Default to the existing low-token summary and incremental commands. Fetch full details only on demand.
  - `cardex changes [--objective <id>] [--since <RFC3339-cutoff>] [--cursor <cursor>]` (compact status changes, new blockers, pending decisions, and counts; pass the returned `cursor` on the next poll; paused objectives and paused cards are omitted by default)
  - `cardex objective brief <id> --pending`
  - `cardex card list --objective <id> --fields id,status --changed-since <RFC3339-cutoff>`
  - `cardex question list --pending --status active --limit <n> --since <RFC3339-cutoff>`
  - `cardex objective list --status active`
  - `cardex blockers` (paused objectives and paused cards are omitted by default and counted; pass `--include-paused` only when those items are in scope)
  - `cardex card show <id> --brief`
  - Do not dump full `card list --json`, `question list --json`, or `objective list --json` on a routine poll.
- **Check:** If notifications for this objective are verified to reach this thread, do not poll. Act on notifications that need attention. Proactive inspections stay at 0. Do not add a scheduled inspection.
  - Without reliable notifications, only if waiting for a specific condition now, run `cardex wait <id> --until <status> --timeout 5m` once. On timeout, stop; do not loop or chain shorter waits.
  - When a check is needed, use `cardex card list --objective <id> --fields id,status --changed-since <RFC3339-cutoff>`. Overlap the last cutoff and deduplicate by card ID inside that window only. The same card ID dispatched again in a later round is in scope again; do not deduplicate it permanently across rounds. After the enhanced receipt is read, do not deduplicate a later result by card ID alone; it is new when `card_id`, `attempt_id`, or status differs, including a change in `verify_result`, `review_state`, or `attention`. If nothing changed, stop; do not read summary.
  - When this round has card results, collect those card IDs and run one `cardex --json card show <ids...> --receipt --evidence`. Routine verification reads this enhanced receipt for the latest attempt (`attempt_id`, `attempt_index`, `attempt_state`, `outcome`), the candidate (`base_commit`, `attempt_head`, `candidate_head`), acceptance (`acceptance_state`, `acceptance_total`, `acceptance_failed`, `acceptance_missing`), `verify_result`, review freshness (`review_verdict`, `review_head`, `review_state`), and `attention`. The enhanced receipt states verified facts only: it does not grant approval, it is not `safe_to_merge`, and its one-line summary is not acceptance proof. `verify_result` `verified` uses the same bar as `cardex verify`; do not lower that bar, and do not change the merge gate. Record a normal result and stop. A normal card has empty `attention`, evidence present, a review that is not expired, and a status that can be confirmed. Ten normal cards that already have results take at most one receipt query, no per-card summary, and no per-card verify. A normal card's per-card summary query goes from one to zero, a drop of at least 70%. Plain `cardex --json card show <ids...> --receipt` stays available and keeps the old eight fields (`id`, `status`, `outcome`, `review_verdict`, `review_head`, `merged`, `summary_first_line`, `pending_question_id`); do not require that format to change. `review_state` `unknown` is not an approved skip; an approved skip is only `review_required` false with `review_phase` `skipped`.
  - Expand per-card verify or detail only when `attention` is non-empty, evidence is missing, the review is expired, or the status cannot be confirmed. Surface every owner-only wake, failure, pending question, and expired review; the miss count is 0. owner-only (first line `owner-only`, or a Hermes wake header containing `owner-only=true`) is relayed to 使用者（owner） and is not investigated; relay the receipt already in hand and do not open summary. A failure is status `failed`, a non-empty outcome other than `passed`, or a review verdict other than `pass` or `unknown` (an empty review verdict counts as `unknown`), and is expanded with `cardex card show <id> --summary`. A pending question (`pending_question_id` set, or status `needs_input`) is expanded with `cardex --json question show <id>` and does not answer an owner decision. An expired review (a review verdict other than `unknown` with `review_head` `unknown`, or `review_state` `stale`) is expanded with `cardex card show <id> --summary` and `cardex verify <id>`. Evidence missing or a status that cannot be confirmed (`verify_result` `incomplete`, `acceptance_state` `unknown`, or `snapshot_unavailable`) is expanded with `cardex verify <id>`. Any other non-empty `attention` is expanded with summary or verify for that card only. Avoid routine `doctor`, `route explain`, and bulk `--json` other than this one receipt call.
- If merge cleanup fails after acceptance and the same candidate can run again, pause the affected objective and check for an in-flight process. Use the [v2.4.0 manager prompt](../../docs/v2/agent-guide.md#合并收尾失败后的重复验收).
- **Investigate:** No source reads (`cat/sed/rg`), Git (`diff/log`), or direct SQLite. Dispatch a `--kind research` card; read only its `card show --summary` and the result's `## 事实` section. Routine receipt triage does not replace this read.
- **Balanced consumption:** `subscription_routing.balance.mode` defaults to `off`. `manual_only_models` stay operator-pinned. `pools[].match` is the allowlist; unmatched routes stay `unmanaged`. Boost stays above balanced weights; hard excludes and family reserve stay the floor. Preview with `cardex route simulate --policy balanced`, observe with `cardex route shadow`, and read a stored choice with `cardex route explain`. Roll out only after shadow-first criteria in [channel setup](../../docs/v2/channel-setup.md#均匀消耗模式balanced-consumption).
- **Decide:** [Read options](../../docs/v2/guide.md#回答问题) with `cardex --json question show <id>` before answering. Approving a positioning proposal uses `positioning approve <id>` only with owner approval.

## Choosing a mode

| `--mode` | What Cardex generates | Use when |
| --- | --- | --- |
| `auto` (default) | Repo inventory, direction and module design, fact research, splits, and replans. | The request is still fuzzy, or the change is large. |
| `manual` | No inventory, design, split, or replan cards. `card add` cards are still dispatched and merged. Dispatch, harvest, review, and the merge queue keep running. | A clear, small change or bugfix. |

`manual` does not stop dispatch or merge of cards already on the objective. To read cards back before they run, `objective pause <id>` before adding them, then `objective resume <id>` once. That pause is not `manual`. See [creating an objective](../../docs/v2/guide.md#创建目标) and [the scheduler loop](../../docs/v2/design.md#61-调度循环).

## Writing a card

One card is one independently acceptable change. `--title` is one sentence. `--body` states the background, what to change, what not to touch, and how done is judged. Fields stay fixed after `card add`; cancel the card and add another to change the approach. Full field table: [how to write a card](../../docs/v2/agent-guide.md#四怎么写一张卡).

| Piece | Norm |
| --- | --- |
| `--objective`, `--title`, `--body` | On every card. `--kind` defaults to `dev`. |
| `--claim` | `path` or `path=Symbol` for code this card changes. The lock is those symbols. |
| `--dep` | Only a real predecessor. The card waits until it finishes. |
| `--acceptance` | Card-level result command. Repeat the flag for several. Harvest runs only these commands. Empty does not run the project `--test-cmd`, and does not mean that test already passed. |
| `--origin` | This session as `kind:id` (`codex:<thread>` or `hermes:<profile>/<session>`), or `CARDEX_ORIGIN`. Questions and breakers return here. |

An implementation card with a clear impact lists acceptance for the modules that changed and the callers they affect, not the project-wide suite by default. Keep a full, integration, or cross-module check when someone explicitly required it; do not drop those. Do not copy the same project-wide command onto every local card unless that card's risk or the required check needs it. Leaving acceptance empty does not make harvest run the project command. Merge still appends the project `--test-cmd` after the card commands.

Use [batch import](../../docs/v2/guide.md#批量导入卡) when adding more than one card: `card import` previews a manifest, and `--apply` writes it. Each entry needs `id`, `kind`, `title`, and `body` or `body_file`. `claims`, `deps`, and `acceptance` are optional. Omitting `acceptance` does not fill in the project command. Applied cards are `ready`, so a running scheduler can dispatch them.

## Dispatching parallel work

Add every card of the batch in one go ([batch import](../../docs/v2/guide.md#批量导入卡)). Use precise `--claim`, real `--dep`, and current `--origin`. If staged paused, `objective resume` once. Check `cardex blockers` for stalls; see [review policy](../../docs/review-policy.md) for review mode. Routine stall checks use the default `blockers` view, which omits paused items.

## Handing a decision to 使用者（owner）

Handing a decision to 使用者（owner） is required for a direction freeze, a safe-mode module freeze, a reopen of an already frozen node, a budget exhaustion, a breaker, and an objective-done question. Do not pick those options in this session. A fast-mode module freeze and a detail-layer freeze stay automatic.

If the first line is `owner-only` (or a Hermes wake header contains `owner-only=true`), relay the question to 使用者（owner） at most once, or take no action. Do not investigate or answer it.

## Classifying a stuck card

When a dev card fails, a review is `blocked`, or the same work is reworked again, classify the cause before the next dispatch. Record four facts and stop: what already landed, where it is stuck, who does what next, and whether 使用者（owner） must decide. Do not write a separate report for the exception. An owner-only wake is relayed and is not classified in this session.

Do not satisfy the classification by reading the repo. Use the expanded receipt, summary, or question that **Check** already allows. A missing fact goes out as `--kind research`. Read that card the way **Investigate** says.

| Class | Next step |
| --- | --- |
| Execution fault（执行故障）. Channel drop, timeout, `no_output`, or an interrupt. | `retry`, or switch channel, on the path that already exists. |
| Implementation defect（实现缺陷）. A reproducible code or test failure, including one failed assertion, or a review that asks for a concrete fix. | Rework the original card, or `repair`. |
| Missing evidence（证据缺失）. A review is `blocked`, or a frozen diff, acceptance proof, or candidate binding cannot be checked. | Restore the evidence, then review again. |
| Plan problem（方案问题）. The approach itself cannot meet a confirmed constraint. A missing fact is not yet a plan problem. | `--kind research` when a fact is missing. A separate read-only `--kind design` evaluation when the plan itself is in question. |
| 使用者（owner） must decide（需要使用者（owner）决定）. Direction or scope, a direction freeze, a safe-mode module freeze, reopening a frozen node, budget exhaustion, a breaker, objective done, a lower acceptance bar, or new spend or permission. | Hand it to 使用者（owner）. This session does not pick the option. |

A temporary fault, a single assertion failure, and one ordinary conflict do not open a design card. One ordinary conflict stays on the existing rebase path. The same problem still open after two rounds of substantially different fixes forces another judgment. Two repeats of the same retry are not those two rounds. The new judgment does not require a design card.

Enter that judgment when any of the following is true. Entering it still does not open a design card unless the plan itself is in question:

1. The current plan cannot satisfy two confirmed constraints at once.
2. The fix would change a public interface, a state model, data ownership, recovery semantics, or a module boundary.
3. The same root cause already affects two or more independent dev cards.
4. The same problem is still unsolved after two rounds of substantially different fixes. This item is the forced judgment above.
5. The agent provides verifiable evidence of a clearly lower-cost or lower-risk alternative.
6. Continuing the current plan would spend significant resources, and an alternative needs a comparison first.

`replan` does not replace that comparison. A design conclusion does not authorize implementation.

The design evaluation only compares. It does not change product code, it does not change a frozen direction, it does not lower acceptance, and it does not start implementation. Add it with `card add --kind design`. Do not pass `--node`, even when the objective already has a design node. Harvest of a design card that names a node applies that node's design work: `## 子节点` can create child nodes, `## 开放问题` can add or drop questions and open spikes, and a short freeze answer can record a freezable event. While it runs, that card also occupies the node's own design progress. With no `--node`, harvest does not apply those writes and does not occupy a design node. The body names the objective, the original card, the attempt, the candidate, and the evidence already checked, then compares continuing, the smallest fix, and any real alternative. The result stays a comparison under `## 结论`. Do not write `## 子节点`, `## 开放问题`, or `## 可冻结`, and do not make `## 结论` a one-word freeze answer. Do not `--dep` it on an original card that is still `needs_input`. Put that card's id in the body. `--dep` only a predecessor that must finish first. Leave the original card and its candidate in place while the evaluation runs.

Until the evaluation is confirmed, leave the frozen direction as it is and do not start implementation. After confirmation, continue the original card when the plan still holds. Use `repair` or a new dev card for a local fix. A change to a frozen direction waits for 使用者（owner）.

Notifications that already reach this thread stay the only wake-up. Do not add a scheduled inspection. Normal results stay on the one enhanced receipt in **Check**; expand only exceptions. Do not change receipt fields or the merge gate.

When the original card is suspended and a candidate still exists, keep the candidate. Write the resume precondition beside the card: the attempt, `base_commit`, `candidate_head`, and the evidence or acceptance that must be restored before resume. Do not clear the card and do not drop the candidate. Do not reuse an approval or an acceptance proof that no longer matches this candidate.

A blocked review stays blocked. `approve` records the answer and does not turn `blocked` into `pass`. A temporary rebase that applies cleanly does not turn it into `pass`. A partial test pass does not turn it into `pass`. The next review has to check the restored evidence against the current candidate.

Apply the split to the situation, not to a fresh design card. An acceptance timeout that still has its candidate, including two timeouts of the same command, is an execution fault: keep the candidate and `retry` on it, with no design card. A rebase review `blocked` on a missing frozen diff is missing evidence: restore the evidence and review again; `approve`, a clean temporary rebase, and partial tests leave it `blocked`. A `no_output` inventory card left in `needs_input` is an execution fault: `retry`, or switch channel, and do not `--dep` a design card on it.
