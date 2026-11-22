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
