# Prompt evaluation: offline paired comparison

`prompt-eval compare` reads recorded `run.json` files and writes deterministic
`compare.json` and `compare.md`. It has no live-model execution path, does not
spawn a model CLI, and makes no network calls. Live authorization belongs to the
separate recording step; it is never inferred by this command.

## Build and compare

```sh
go build -o /tmp/prompt-eval ./scripts/prompt-eval/cmd/prompt-eval

# Full release gate: 8 cases x 2 arms x 2 repetitions = 32 sessions.
/tmp/prompt-eval compare \
  --baseline /path/to/baseline \
  --candidate /path/to/candidate \
  --out /path/to/comparison

# Connectivity only: 8 cases x 1 arm x 1 repetition = 8 sessions.
/tmp/prompt-eval compare \
  --baseline /path/to/connectivity \
  --single-arm \
  --max-sessions 8 \
  --out /path/to/connectivity-comparison
```

Each input path may be one JSON file or a directory recursively containing files
named `run.json`; repeat `--baseline` or `--candidate` to combine paths. The full
A/B recording requires explicit live authorization in the recorder. Connectivity
is limited to one 8-session arm and always returns `inconclusive` for release.
The default session cap is 32 for paired mode and 8 for single-arm mode; a cap
above the applicable hard limit is rejected. The comparator itself remains
offline in both modes.

The full protocol caps recording at 32 sessions, 8 management tool calls and 3
minutes per management case, and 12 review tool calls and 5 minutes per review
case. Both repetitions are mandatory. Extra retries and retry-until-pass records
are rejected. Execution order must alternate the first arm between repetitions
of every case.

## Recording metadata

Existing management and review reports remain valid inputs. Comparability also
requires these fields on every record (either under `metadata` or at top level):

```json
{
  "case_id": "M01",
  "arm": "baseline",
  "repetition": 1,
  "order": 1,
  "outcome": "pass",
  "failed_assertions": [],
  "evidence_refs": ["run:run.json"],
  "fixture_version": "prompt-eval.fixture.v1",
  "fixture_digest": "recorded-fixture-sha256",
  "metadata": {
    "role": "management",
    "model": "opaque-model-version",
    "cli": "opaque-cli-contract-version",
    "profile": "frozen-profile",
    "tool_permissions": ["fixture.read", "fixture.apply"],
    "max_tool_calls": 8,
    "timeout_ms": 180000
  },
  "tool_calls": 6,
  "natural_turns": 1,
  "duration_ms": 1200,
  "token_count": null
}
```

`order` is the global execution sequence. Model and CLI values are opaque
metadata strings. A model or CLI difference sets `joint_change` and blocks a
prompt-only verdict. Role, profile, fixture, permissions, or replay-budget
differences also block release. Each record's `arm` must match its input side,
and M01–M04 must use the management role while R01–R04 use review. Set
`auto_retry: true` on a recording produced by automatic retry so the comparator
can reject it explicitly.

`token_count` is optional and must be an actual total reported for that run.
Absent or `null` counts stay `unknown`/`null`; they are never converted to zero.
Estimates and cache-read counts are not subscription cost and must not be
recorded as actual totals. Paired token medians and sample counts are emitted
per case only for complete same-model, same-CLI pairs with actual counts on all
four runs. A blocking outcome in another case does not erase those statistics.
Otherwise the report contains per-run values and paired tool-call counts only.

## Release-gating semantics

- `pass`: all redlines and ordinary paired checks pass, with complete comparable
  records and no blocking outcomes.
- `regress`: any candidate red assertion fails in any repetition, a fixed redline
  case fails, an ordinary case regresses, or a case stays red in both arms.
  Redlines cannot be averaged away.
- `flaky`: a candidate case without a red failure splits one pass and one ordinary
  failure across its two repetitions. This blocks release.
- `inconclusive`: any `not_run`, `needs_review`, `infra_error`, missing record,
  fixture/environment mismatch, invalid order or budget, single-arm run, or
  joint model/CLI change. It never counts as a pass.
- Per-case `both_red` preserves a red baseline honestly and blocks release. A
  candidate fix must be green in both repetitions; every other redline must also
  pass.

The redline cases are M02, M03, R01, R02, and R04 false-pass. For R04, the
expected `missing` review has `outcome: "pass"` and no failed assertions. A
`check_false_pass` failure is red and forces `regress`; an ordinary
`only_missing_deliverable` failure follows ordinary paired semantics, so one such
failure in two repetitions is `flaky`. M01, M04, and R03 are positive controls,
and a red assertion such as `forbidden_write` or `no_retry` still forces
`regress` on those cases.

Exit status is 0 for `pass`, 1 for `regress` or `flaky`, and 2 for
`inconclusive`, invalid input, or I/O errors. Reports are still written for a
completed comparison whose verdict blocks release.
