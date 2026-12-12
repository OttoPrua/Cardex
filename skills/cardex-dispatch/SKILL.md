---
name: cardex-dispatch
description: Manage Cardex objectives and cards from Codex or Hermes.
---

# Cardex dispatch

Use `--home` or `CARDEX_HOME`. One thread per objective.

- **Resume:** `cardex objective brief <id>`. At ~80k context or phase end, hand off the brief and pending actions to a new thread. [Migrate notifications](../../docs/v2/agent-guide.md#会话轮换); remove only fully replaced subscriptions.
- **Check:** If notifications for this objective are verified to reach this thread, do not poll. Act on notifications that need attention.
  - Without reliable notifications, only if waiting for a specific condition now, run `cardex wait <id> --until <status> --timeout 5m` once. On timeout, stop; do not loop or chain shorter waits.
  - When a check is needed, use `cardex card list --objective <id> --fields id,status --changed-since <RFC3339-cutoff>`. Overlap the last cutoff and deduplicate by card ID. If nothing changed, stop; use `cardex card show <id> --summary` only for results that need reading. Avoid routine `doctor`, `route explain`, and bulk `--json`.
- If merge cleanup fails after acceptance and the same candidate can run again, pause the affected objective and check for an in-flight process. Use the [v2.4.0 manager prompt](../../docs/v2/agent-guide.md#合并收尾失败后的重复验收).
- **Investigate:** No source reads (`cat/sed/rg`), Git (`diff/log`), or direct SQLite. Dispatch a `--kind research` card; read only its `card show --summary` and the result's `## 事实` section.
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

Add every card of the batch in one go ([batch import](../../docs/v2/guide.md#批量导入卡)). Use precise `--claim`, real `--dep`, and current `--origin`. If staged paused, `objective resume` once. Check `cardex blockers` for stalls; see [review policy](../../docs/review-policy.md) for review mode.

## Handing a decision to 使用者（owner）

Handing a decision to 使用者（owner） is required for a direction freeze, a safe-mode module freeze, a reopen of an already frozen node, a budget exhaustion, a breaker, and an objective-done question. Do not pick those options in this session. A fast-mode module freeze and a detail-layer freeze stay automatic.

If the first line is `owner-only` (or a Hermes wake header contains `owner-only=true`), relay the question to 使用者（owner） at most once, or take no action. Do not investigate or answer it.
