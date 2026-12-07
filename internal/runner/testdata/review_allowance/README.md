# Review allowance fixtures

These stderr tails are **synthetic**: they exercise the classifier's structure
and are not live captures. AC1's first live exhausted-allowance capture, with
its provider and date, is still pending. The classifier now reads the harness's
structured error event, so these files are evidence of what stderr carried, and
each test supplies the event stream separately.

- `reported.stderr` — an adapter `omp error:` line naming a marker.
- `quoted-diff.stderr` — a marker inside quoted diff text.
- `quoted-prompt.stderr` — a marker inside quoted prompt text.
- `quoted-prefix.stderr` — a diff line that carries the adapter's prefix after
  its own `+`.
- `quoted-prefix-prompt.stderr` — a prompt quote that carries the adapter's
  prefix after its own `>`.
- `raw-echo.stderr` — a raw `omp error: <marker>` echoed at column zero with no
  adapter report.
- `earlier.stderr` — a marker before the final line.
