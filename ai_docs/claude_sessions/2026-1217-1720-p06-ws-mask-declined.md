# P-06 (N-089): batched crypto/rand for client masks, declined on its ceiling

Session id: `4cf922d6-7c46-4130-ac0c-6c33eaeec981`

Date: 2026-12-17 · Branch: `master` · Start `afcbb3b` (P-03) → end: one
commit (benchmarks + plan status + next-list + this doc; no code change)
Run: continuing "pls complete the plan" (`ai_docs/plans/neon-relia-perf.md`).
Phase 5 (benchmark-gated), item 3, wrapped on its own as the user asked.

## Done

- **The gate benchmark the plan names did not exist.** `BenchmarkWSEcho`'s
  client writes raw, pre-built frames, so it has no client-role variant.
  Added in websocket_client_bench_test.go:
  - `BenchmarkWSEchoClient`: a `DialWebSocket` client against an rweb
    `echoServer`, served with `Serve`/`Shutdown`. `text16` is one round
    trip per message; `text16x64` is 64 writes, then 64 reads. It reports
    cpu-ns/op.
  - `BenchmarkWSMaskKey`: one 4-byte `crypto/rand.Read`, which is the
    whole per-frame cost P-06 could remove.
- **Ceiling, from 5 runs:**
  - The mask key costs 68 ns.
  - A message costs 20–29 µs for `text16` and 6.5–8.5 µs for `text16x64`.
  - So the most any batching could save is about 0.3 % and 1 %, far under
    the 5 % gate and inside the run-to-run noise (±13 % on `text16x64`).
- **Declined without building.** No implementation could clear the gate,
  and the plan's review said to drop the item in that case. That avoids
  adding mask-buffer state under `writeMutex` for nothing.
  - The benchmarks are kept. The client-role echo is a useful yardstick of
    its own, and the mask-key benchmark's comment records the numbers.
- **Docs:** the plan's P-06 status and N-089. Nothing visible to an app
  changed.
- **Checks:** gofmt, `go vet ./...`, `GOOS=windows go vet ./...`,
  staticcheck and `go test -race ./...` are all clean.

## Next

Closed: None. Raised: None.
Declined: P-06 (plan item; measured ceiling ≤ 1 %, not built).
Deferred: None. Promoted: None. Moved: None.
Updated: N-089 (P-06 declined; Phase 5 left: P-07). Full list:
`ai_docs/todo/next-list.md`.
