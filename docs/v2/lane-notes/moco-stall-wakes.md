# Objective-scoped stall wakes

A stall still pauses its node, leaves an individually answerable breaker
question, and participates in the existing replan gate. The new event binds
the question to objective, node, reason, and the observed stall anchor before
the development transaction commits. Answering the question does not rearm
that episode; a changed anchor can. Pre-upgrade questions are not put into
new batches. An urgent breaker on the same node is not blocked by a waiting
stall alert, including one with an edited description. The local
per-question notifications files are unchanged. An orphaned episode gets a
marked, answerable replacement locally without granting a new external route.

Only scheduler-originated manager delivery for new stall questions is
coalesced. Start a five-minute window at the oldest pending question, flush
on the first scheduler tick at/after that deadline or when ten questions
fit, whichever comes first. Resolve each question separately within the
transaction that creates it, before the scheduler can see it. Only questions with the same objective and the exact
same resolved destination set can share an envelope.
Ordinary budget, authorization, approval and non-stall breaker paths still
use their existing immediate delivery and reminder behavior, ahead of
stall outbox failure handling. Newly created urgent breakers carry typed
evidence. Both question creation and delivery consult one authority
classification: protected historical IDs cannot take the ordinary path
after field edits; uncertain unmarked breakers stay held, while typed urgent
and unrelated approvals remain dispatchable when the damage is
attributable to specific question IDs. If the ledger cannot be read or a
damaged record cannot be bounded to known IDs, ordinary delivery based
only on a question's current kind is held. Typed urgent breakers and
approvals with an exact active card wait link still take the independent
path unless positive stall evidence protects that question. The wider
hold lasts until the ledger can again establish question lineage.

A SQLite event keeps the immutable batch before the notifier is called. The
ID is derived from the objective, the pinned destination set, and question
IDs. The outbox and one-shot receipt store only destination fingerprints,
not plaintext targets or credentials. On retry, only an originally pinned
destination still authorized for every original member can receive the
batch. Newly added or replacement destinations cannot inherit old wakes.
An unavailable original destination stays pending with a durable hold
record; other verified destinations still settle independently. If a verified
transport also fails, its error is logged separately from the hold. Restoring
the original route permits retry. New questions carry provenance as well as
the outbox event: missing evidence cannot fall back to the current route.
Invalid or partial outbox records hold ambiguous external stalls but do not
block creation of marked local operator questions or unrelated urgent
delivery. Marked questions never become ordinary messages after an edit.
Historical questions use the legacy path only when the history is clean
and unclaimed, or their explicit legacy record matches without conflict
and all damaged records are attributable. A batch with a damaged payload
can still bound affected IDs if its member list reproduces its manifest
ID, but cannot grant delivery. Question-level holds and attributable batch facts take precedence over
legacy fallback; batch receipts or holds without their manifest make the
history incomplete. The pin describes the configured adapter
route; it does not attest external account ownership. Production uses the
pin-aware notifier. The injected Runner.Notify test callback is only
called with an exactly matching visible route; its implementation and
delivery behavior cannot be attested by the scheduler. The report lists each node, question, clock anchor, observed duration
and CardeX-recorded tokens (not provider billing). Successful destinations
are tracked in the existing reminder ledger. Restart retries the same
batch only at unfinished hops; Hermes keeps one wake ID and requires its
normal digest ACK, with no successful-hop reminders. A settled batch never
resends, and a batch is retired only if every member is answered or absent.
An edited but unanswered member remains pending; restoration can only use
the already pinned destinations.
If saving a receipt fails, a live process retries that write without
resending any successful hop. An abrupt process loss after a
non-acknowledging command succeeds and before its receipt is saved can
still cause an at-least-once retry; exactly-once external command execution
is not claimed.

Measure delivered envelopes by objective, destination, and batch, not
estimated model tokens. Seven fixture questions within one window in two
objectives should make two envelopes. Replaying Moco’s observed timestamps
with five-minute windows and regular ticks would make four envelopes from
seven questions: one for the three MMD questions and three for the four
native-import questions. Real manager wake counts and tokens require
observing receipts/session wakes on the configured receiver; other wake
and lifecycle paths are outside this change.
