# Codex subscription credits

The default native rate-limit bucket can report an independent credits balance.
It follows the existing account capacity read and update path into the safe
account response. Additional buckets never supply or contribute to this balance.

Decimal strings, optional boolean flags, and the credits receive time are kept
without conversion. Full reads replace the value; sparse omitted fields retain
the previous value and time, while explicit null clears it. Account invalidation
clears the snapshot. Credits do not affect admission, recovery, or window policy.

When upgrading the native protocol, preserve field presence and snapshot ownership.
Regenerate the OpenAPI and frontend schema together after contract changes.

The account capacity response includes `creditsReported` as an evidence marker,
not a claim that a numeric balance is available. `true` with no `credits` object
clears a previous value. `false`, or omission from older servers, supplies no new
credits evidence. A present object carries its own unchanged receive time.
Completed full reads establish evidence even when credits are absent; sparse
omission retains existing evidence. A cold failed read does not establish it.
Explicit account invalidation clears the value and establishes clear evidence,
which survives later failures and unrelated window updates.
