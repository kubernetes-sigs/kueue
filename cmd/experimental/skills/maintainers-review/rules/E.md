# E. Logging, errors, events

### MR-E1 [simple] Pick log verbosity from the Logging Policy table

Follow [wrong-log-verbosity][wrong-log-verbosity] and the [intended use table][lp-table].
Use the table also where older code logs routine lines at V(2). In addition, when a
branch "should never happen", log it in place of a comment.

### MR-E2 [simple] Use the propagated logger and context

Log as the [Logging section][cg-logging] of the Coding Guidelines says, with the logger
that the reconcile propagates, and don't re-add keys that it already carries. Pass the
caller's `ctx` down in place of `context.Background()`; in tests, use
`utiltesting.ContextWithLog(t)` or `t.Context()`. For a silenced `ctx`, see
[ctx-structured-logging][ctx-logging].

### MR-E3 Handle every error exactly once

Return the error up the stack, or log it and say why it is skipped. Log it once: wrap
with `%w` and context in place of a second log line.

### MR-E4 Panic only on a broken internal contract

When a bad value can come only from a Kueue programming error at an internal call site,
`panic` with a message that names the contract, in place of a skip that hides the error.
Log anomalies from cluster state at V(0)–V(1), and validate user input and return an
error.

### MR-E5 [simple] Events, conditions and metrics change only on a real change

Emit an Event, update a condition or count a state-change metric only when the status,
reason or message changes, so a repeated reconcile or a restart stays silent. Make
user-visible messages name the cause, so users know what to do, and wrap user-influenced
text with `api.TruncateEventMessage` or `api.TruncateConditionMessage`.

[wrong-log-verbosity]: ../../reviewer/code-style/wrong-log-verbosity/SKILL.md
[ctx-logging]: ../../reviewer/ctx-structured-logging/SKILL.md
[cg-logging]: ../../../../../site/content/en/community/contribution_guidelines/coding_guidelines.md#logging
[lp-table]: ../../../../../site/content/en/community/contribution_guidelines/logging_policy.md#intended-use-table
