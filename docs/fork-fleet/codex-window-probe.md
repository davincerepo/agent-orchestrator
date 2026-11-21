# Codex window hello

`POST /api/v1/agents/codex/window-hello` is a synchronous native-local control
operation. Its only input is `expectedActiveAccountId`. Unknown, duplicate and
case-variant fields are rejected. LAN listeners cannot reach this route.

The operation uses the active account's existing private saved home and AO's
managed native Codex binary. It never selects an account, creates an AO session,
or accepts prompts, models, commands or flags. Config/rules and environment
overrides are isolated for both the direct account RPC and fixed ephemeral
`hello`. Private scratch directories are removed after each attempt. Existing
credential and directory safety policies remain prerequisites on every platform.

Admission requires a new complete canonical default quota read: one 300-minute
window at exactly zero usage with a positive reset strictly before the read
started, and one future 10080-minute window below 100 percent usage. This means
no currently unexpired five-hour window; it does not establish historical
inactivity. Ambiguous groups, incomplete observations, clock reversal, expired
weekly evidence or evidence older than five seconds cannot send. Extra model
buckets and credits never substitute for the weekly window.

The shared account operation lease and an in-memory guard span admission and
cleanup. Identity is checked before admission, before process Start, during the
turn and before success. A successful Start changes `dispatchState` to
`may_have_dispatched`; only a successful native terminal event plus exit zero
changes it to `completed`. A failed or lost response cannot establish that no
request occurred. No native output, credentials or provider error text reaches
the response or operation logs.

Console owns serialization, the daily checking policy, cooldown and suppression
after uncertain attempts. It must not retry the POST automatically or fall back
to a CLI/session when the route is missing or unwired. A completed hello alone
does not prove that a new quota window opened. Work is bounded to 45 seconds
(quota RPC at most 10 seconds, hello at most 30), followed by at most five seconds
for process cleanup; clients should allow 60 seconds.

When upgrading Codex, retain the offline checks for both isolated CLI surfaces,
managed-release pinning, full native quota evidence and successful terminal
event parsing. Verification uses injected processes, RPC, identity and scratch
admission; passing those tests does not establish a real account's runtime
readiness or change the host's filesystem permissions.
