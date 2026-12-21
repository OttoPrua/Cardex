# Strict attempt budgets

Strict budgeting is opt-in when creating a new objective. Set both
`--strict-attempt-tokens` and `--strict-objective-tokens` to positive values.
Neither has a default. Existing objectives and historical data retain their
legacy token accounting and quotas; this ledger does not restate bills or
subscription usage. An existing objective cannot silently opt in after spending.
Use a new objective for different strict limits.

`cardex objective budget <id> --json` reports known settled non-cache spend,
in-flight reservations, and the balance held for unsettled or interrupted
attempts. The effective attempt maximum is the smaller of the configured
attempt limit and the available objective balance. A missing receipt is not zero;
a possibly spent reservation remains unavailable. A verified no-start releases
its reservation. A stopped attempt keeps its worktree and numeric diagnostic
receipts but cannot become a candidate or continue automatically.

`cardex card usage <id> --json` shows the old recorded total and the current
usage receipt per attempt, including a separate unknown count. Non-cache
amounts come from that receipt and stay null when the receipt cannot prove them.
Null means unmeasured or unverified, not zero. Cache reads do not count towards the new metric. Inclusion for cache
writes and reasoning depends on the verified schema; arithmetic consistency
alone cannot prove what a provider field includes.

## Availability

No paid route is certified for strict budgets in this build. Cursor print's
streamed text and terminal usage do not guarantee a token limit or allow
CardeX to reserve capacity before the next request. It is held before sending
any model request. Its budget amount remains unknown even when its raw counts
are available. The former total is still computed with the old parser. An
unambiguous terminal stdout result can recover that total if mixed diagnostics
make the historical log unreadable; it does not replace a readable legacy
total. Do not substitute a paid API or a different subscription route.

The only executable strict route is the built-in offline Fake fixture. For a
prepared Fake attempt, its synthetic script accepts a JSON array named
`strict_budget_requests`, with each request specifying `tokens` and optionally
a new product `file` and `text`. The parent verifies the bound before each
request and checks a typed receipt from the local child before sending another.
For example, a six-token cap with two four-token requests admits only the
first. Reaching the cap cancels the current executor, including on the last
configured request. To run the offline host and receipt tests:

```sh
go test -count=1 -run 'TestStrictAttempt|TestBudgetFake' ./internal/host ./internal/runner
```

Budget storage is schema v20, applied after the v19 single-shot spike migration. Schema 16 stays reserved for the strong-reasoning prototype. Existing schema 18 databases migrate 18 → 19 → 20. The schema upgrade prevents old binaries from opening a newly upgraded store.
Stop and upgrade existing schedulers and hosts together before configuring a
strict objective; do not run a mixed-version fleet. The normal pre-migration
backup is used when configured.
