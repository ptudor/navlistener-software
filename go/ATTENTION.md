# Station lamp policy

A station starts with no exceptions. The observer records all warnings, including
periodic ones. Review its private timing samples for the learned signature,
period, crossing count, lamp and causes. A recurring pattern alone cannot
identify a transmitter. MON-RF provides no frequency and uses signature 1.
SEC-SIG signatures describe the ordered set of flagged centers.

For an individual reviewed pattern, add an entry like this to the collector
configuration and validate before restarting. The values below are illustrative.

```toml
[[attention]]
organization = "example-owner"
observer = "example-receiver"
signature = 305419896
period_ms = 12000
mode = "three_seconds"
reason = "Reviewed recurring single-report warning"
until = 2026-01-01T00:00:00Z
```

Choose a future UTC expiry. Up to eight entries per station are allowed.
A signature must match exactly and the learned period must be within 500 ms.
Only predicted brief warnings with a fresh fix qualify. Use `three_seconds`
or `one_second` for a minimum duration from onset, or `record_only` to omit
the matched indication. Unknown patterns, sustained interference and other
causes retain normal handling. A coincident warning on the same frequencies
can resemble a learned pulse. The event history remains available for review.

The collector renews the authenticated lease every 15 seconds. Removing the
entry and restarting restores ordinary indications within 60 seconds. A reboot
forgets all rules. Timing tag 28 reports active and displayed masks. Bits 0
through 5 represent receiver silence, antenna short, antenna open, warning,
critical interference and authenticity respectively. Bits 8 and 9 represent
reception and rail alarms. A lamp command is independent of PPS.
