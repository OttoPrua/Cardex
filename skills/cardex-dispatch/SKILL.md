---
name: cardex-dispatch
description: Manage Cardex objectives and cards from Codex or Hermes.
---

# Cardex dispatch

Use `--home` or `CARDEX_HOME`. One thread per objective.

- **Resume:** `cardex objective brief <id>`. At ~80k context or phase end, hand off the brief and pending actions to a new thread. [Migrate notifications](../../docs/v2/agent-guide.md#会话轮换); remove only fully replaced subscriptions.
- **Check:** `cardex card list --objective <id> --fields id,status --changed-since <RFC3339-cutoff>` (overlap the previous scan); `cardex card show <id> --summary` for results; `cardex wait <id> --until <status> --timeout <duration>` for one condition. Avoid routine `doctor`, `route explain`, and bulk `--json`.
- If merge cleanup fails after acceptance and the same candidate can run again, pause the affected objective and check for an in-flight process. Use the [v2.4.0 manager prompt](../../docs/v2/agent-guide.md#合并收尾失败后的重复验收).
- **Investigate:** No source reads (`cat/sed/rg`), Git (`diff/log`), or direct SQLite. Dispatch a `--kind research` card; read only its `card show --summary` and the result's `## 事实` section.
- **Decide:** [Read options](../../docs/v2/guide.md#回答问题) with `cardex --json question show <id>` before answering. Approving a positioning proposal uses `positioning approve <id>` only with owner approval.

## Dispatching parallel work

Add every card of the batch in one go ([batch import](../../docs/v2/guide.md#批量导入卡)). Use precise `--claim`, real `--dep`, and current `--origin`. If staged paused, `objective resume` once. Check `cardex blockers` for stalls; see [review policy](../../docs/review-policy.md) for review mode.

## Handing a decision to 使用者（owner）

Handing a decision to 使用者（owner） is required for a direction freeze, a safe-mode module freeze, a reopen of an already frozen node, a budget exhaustion, a breaker, and an objective-done question. Do not pick those options in this session. A fast-mode module freeze and a detail-layer freeze stay automatic.
