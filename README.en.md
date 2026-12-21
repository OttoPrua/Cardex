<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/brand/readme-header-dark.png">
  <img src="docs/brand/readme-header-light.png" alt="Cardex" width="1280">
</picture>

# Cardex

**Cardex is a local, card-based scheduler for AI coding tools.** It coordinates development, verification, review, and merging across the channels you set up, including Claude Code, Codex, Grok Build, Kimi, and Antigravity. You set the goal and make the key decisions.

[中文](README.md) · **English** · [Install](#install) · [Supported tools](#supported-tools) · [Upgrade from V1](docs/v2/upgrade-from-v1.md) · [Download](https://github.com/OttoPrua/Cardex/releases/latest)

![Cardex: a Codex or Hermes management session hands work to local Cardex, which dispatches to configured coding tools.](docs/images/cardex-v2-overview.en.svg)

## What it fixes

![What it fixes: unused quota, one window at a time, "done" but not really, progress lost on restart; Cardex runs tools in parallel, works in the background, tests and cross-reviews, and saves state locally.](docs/assets/cardex-problems.en.svg)

Cardex dispatches cards in the background. Open the local board to see what’s running and what’s waiting for your decision. Development and review use the subscriptions or APIs you configure.

## Highlights

![Seven highlights: mix your tools, it breaks work down, parallel without clashes, test then review, no wasted quota, asks when it matters, stays local.](docs/assets/cardex-intro-highlights.en.svg)

- **Route each card to a channel.** Cardex considers task difficulty, tool capabilities, and available quota. Run `route explain` to see why it picked a channel. Balanced-consumption mode stays off until you opt in; preview it with `cardex route simulate --policy balanced` and `cardex route shadow`. See [channel setup](docs/v2/channel-setup.md#均匀消耗模式balanced-consumption).
- **Write your own cards or let Cardex break down the work.** Manual objectives run the cards you add. For automatic objectives, Cardex examines the repository and proposes a design. Once you approve the direction, it breaks the work into development cards.
- **Work in parallel in separate worktrees.** Each attempt gets its own Git worktree. Cards queue up when their declared changes overlap.
- **Verify, review, and merge.** Cardex runs your configured checks. By default, it then sends development cards that pass to a different model family for review. Approved changes enter the merge queue for the objective branch.
- **Keep some quota in reserve.** Set a threshold for a channel. Automatic dispatch skips it when the estimated remaining quota reaches that threshold.
- **Approve key steps.** Cardex waits for your approval on the direction of an automatic objective and before merging into the project’s main branch. It also asks what to do when a card runs out of rework attempts.
- **Keep progress on your machine.** Card status and execution records are stored locally, and Git tracks changes. On macOS, the system sandbox limits where executors can write by default.

## How it works

![How a card moves: queue, pick a tool, test, cross-review, merge; failures go back for rework up to twice, then it asks you.](docs/assets/cardex-intro-card-flow.en.svg)

`cardex serve` loops in the background: reconcile → settle finished work → advance objectives → merge → dispatch → send open questions.

- **A card**: pick a tool → verify → review → merge queue; failures go back with notes.
- **Automatic objectives**: add a design loop first; cards are split after you confirm the direction.
- **Merging**: one card at a time per objective, retested before merging; conflicts or red tests get a fix card. The main branch waits for your OK, and nothing is pushed for you.
- **Resilience**: one failing card doesn't block others; restarting the scheduler doesn't interrupt running executors.

<details>
<summary>More: browser testing, goal mode</summary>

- **Browser testing**: when needed, Cardex starts a localhost-only Chrome for the executor and cleans up afterwards.
- **Goal mode**: the native `/goal` of Grok Build, Kimi Code, and Cursor can drive a card for a long stretch; results still go through verify, review, and merge.

</details>

## Install

Start with one project and one card. Install Cardex first, then connect the coding tools you want to use.

**Recommended**: paste this into a Codex or Hermes session that can operate your computer.

```text
Help me install and configure Cardex in this conversation. Download it from
https://github.com/OttoPrua/Cardex/releases/latest (or continue in the extracted folder with go.mod).
Read docs/v2/guide.md and skills/cardex-dispatch/SKILL.md. If this machine already has Cardex V1 data,
read docs/v2/upgrade-from-v1.md first. Then guide me step by step:
1. Confirm the management session, host, and data directory; install and run doctor.
2. List the execution CLIs you find, ask which subscriptions or APIs I want, and set up auth inside
   each tool (no keys pasted into chat).
3. Recommend T1–T3 models, a different model family for review, and quota reserves; save only after
   I confirm, then rerun doctor.
4. Recommend a manual or automatic objective, show the first card and its acceptance check, and ask
   before starting the scheduler.
```

**Manual**: download the package for your platform from [Releases](https://github.com/OttoPrua/Cardex/releases/latest), or build from source (Git + Go 1.24+):

```sh
git clone https://github.com/OttoPrua/Cardex.git && cd Cardex
go build -o ./cardex ./cmd/cardex && ./cardex --home "$HOME/.cardex-demo" setup
```

`setup` finds installed CLIs, checks that they are signed in, and shows recommended channels. Run `setup --yes` to add them and propose a recommended placement, then approve it with `positioning approve`. For manual configuration, continue with [the first objective](#run-a-first-objective).

| Platform | Support |
| --- | --- |
| macOS | Full, executors run in a seatbelt sandbox |
| Linux | Runs, no sandbox |
| Windows (amd64 / arm64) | Runs, no sandbox; needs `sh` from Git for Windows |

## Supported tools

| Coding tool | runner | How it connects |
| --- | --- | --- |
| Claude Code | `claude` | CLI login, or an Anthropic Messages compatible service |
| Codex CLI | `codex` | Signed-in account, or a Responses compatible provider |
| Grok Build | `grok` | Grok CLI account |
| Cursor Agent | `cursor` | Models available to your Cursor account |
| OpenCode | `opencode` | A configured `provider/model` |
| Kimi CLI | `kimi` | Kimi CLI account |
| Antigravity | `agy` | Antigravity CLI |

Cardex only passes the model ID to a signed-in tool; it does not translate protocols.

## Run a first objective

![An automatic objective: design, owner approval, parallel cards, review and tests, then merge into the objective branch; rejected work retries with review notes.](docs/images/cardex-v2-objective.en.svg)

Run your first card under a manual objective. Codex makes the change, Claude Code reviews it, and Cardex runs the project tests to verify it.

```sh
export CARDEX_HOME="$HOME/.cardex-demo"
./cardex project add --id demo --repo /path/to/repo --test-cmd 'go test ./...'
./cardex channel set --id my-codex --runner codex --model 'YOUR_AUTHOR_MODEL_ID' --concurrency 1
./cardex channel set --id my-claude --runner claude --model 'YOUR_REVIEW_MODEL_ID' --concurrency 1
./cardex channel check
```

Propose and approve a placement: `./cardex positioning propose`, then `./cardex positioning approve <id>` as it prints (or submit your own table with `--file`; format below). Then:

```sh
./cardex objective add --id first-change --project demo --mode manual \
  --title 'Fix export notes' --origin 'codex:YOUR_THREAD_ID'
./cardex card add --objective first-change --kind dev --tier T2 \
  --title 'Add export examples' --body 'Update the export docs, keep behavior, and run the project tests'
./cardex serve --addr 127.0.0.1:0
```

Open the printed address to follow progress; debug with `card show ID` and `route explain ID`.

> ⚠️ The board has **no authentication**. Bind it to localhost or a private address such as Tailscale; never expose `0.0.0.0` to the internet.

<details>
<summary>Initial model placement example</summary>

Model IDs must match the channels. T3 fact checks, T2 routine development, T1 design and review.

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

Update it later with `positioning proposals` / `positioning approve`.

</details>

**Docs**: [Guide](docs/v2/guide.md) · [Agent dispatch guide](docs/v2/agent-guide.md) · [Design](docs/v2/design.md) · [Dispatch skill](skills/cardex-dispatch/SKILL.md) · [Upgrade from V1](docs/v2/upgrade-from-v1.md)

## License

[PolyForm Noncommercial 1.0.0](LICENSE): free for personal use, study, research, and nonprofits; for commercial use, [open an issue](https://github.com/OttoPrua/Cardex/issues) describing it. Not an OSI open-source license; releases before 2026-08-03 (up to `b1ed92b`) remain MIT.

## Thanks

Cardex is shared in the [LINUX DO](https://linux.do) community. Thanks for all the feedback.
