# P-05 (N-089): SSEHub.Broadcast fast path and struct payload

Session id: `4cf922d6-7c46-4130-ac0c-6c33eaeec981`

Date: 2026-12-17 · Branch: `master` · Start `73b631d` (P-04) → end: one commit
Run: continuing "pls complete the plan" (`ai_docs/plans/neon-relia-perf.md`).
This is the last item of Phase 4, wrapped on its own as the user asked.

## Done

### Changes in sse_hub.go

- `Broadcast` checks `len(h.clients)` under `RLock` and returns when the
  hub is empty, before any JSON is built.
- It marshals `sseBroadcastPayload{Data any; Type string}` instead of a
  `map[string]any`, with `Data` declared first.
  - `json.Marshal` writes a map's keys sorted and a struct's fields in
    declaration order, so the bytes stay `{"data":…,"type":…}`.
  - The struct's comment says this.

### Behavior change, documented

With nobody registered, a `Data` that JSON cannot encode is no longer
logged, because nothing is encoded.

- `TestSSEHubLogger` (logging_test.go) depended on that.
- It now asserts that an empty hub logs nothing, then registers a client
  and still finds the error line.
- Noted on `Broadcast` and in SKILL.md.

### Tests (sse_hub_test.go)

- `TestSSEHubBroadcastPayloadBytes` (guard): exact bytes against the old
  map encoding for 12 kinds of Data, including HTML escaping, U+2028,
  `json.RawMessage`, and a Type with quotes and `<`.
- `TestSSEHubBroadcastNoClientsNoWork`: 0 allocations for an empty hub. It
  measured 17 before.

### Breaks

All 4 caught: Type declared first, no fast path, the fast path inverted,
the tag case.

### Benchmark

New `BenchmarkSSEHubBroadcast`, with each client's channel drained after
every Broadcast. Medians of 8 interleaved rounds against `73b631d`, load
average about 7–9:

| clients | ns/op | B/op | allocs |
| --- | --- | --- | --- |
| 0 | 891 → 14 (−98.4 %) | 960 → 0 | 19 → 0 |
| 1 | 941 → 643 (−31.7 %) | 960 → 496 | 19 → 12 |
| 10 | 1243 → 946 (−23.9 %) | 960 → 496 | 19 → 12 |
| 100 | 3832 → 3508 (−8.5 %) | 960 → 496 | 19 → 12 |

### Docs and checks

- **Docs:** SKILL.md (SSE Hub), CLAUDE.md (SSE bullet), the plan's P-05
  status, N-089 (Phase 4 done).
- **Checks:** gofmt, `go vet ./...`, `GOOS=windows go vet ./...`,
  staticcheck and `go test -race ./...` are all clean.

## Next

Closed: None. Declined: None. Raised: None.
Deferred: None. Promoted: None. Moved: None.
Updated: N-089 (P-05 done; Phase 4 done; Phase 5 left: P-02, P-03, P-06,
P-07). Full list: `ai_docs/todo/next-list.md`.
