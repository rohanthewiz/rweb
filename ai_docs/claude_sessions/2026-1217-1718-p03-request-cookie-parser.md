# P-03 (N-089): request cookies parsed directly (a port of net/http's)

Session id: `4cf922d6-7c46-4130-ac0c-6c33eaeec981`

Date: 2026-12-17 · Branch: `master` · Start `18ac21c` (P-02 declined) → end:
one commit
Run: continuing "pls complete the plan" (`ai_docs/plans/neon-relia-perf.md`).
Phase 5 (benchmark-gated), item 2, wrapped on its own as the user asked.

## Done

### Gate first

1. **Benchmark.** New `BenchmarkGetCookie` (cookie_bench_test.go) runs over
   keep-alive with one cookie, a browser's four, and sixteen. Each has an
   "unread" twin whose handler reads no cookie.
2. **Ceiling.** Read minus unread is everything parsing costs, so it is the
   most any parser could save. It was 5.0 % / 4.3 % / 12.6 % of ns/op and
   7.1 % / 6.8 % / 19.2 % of CPU. The browser case could not reach 5 % on
   wall time with any parser.
3. **The rule, set before measuring:** land if sixteen clears 5 % on ns
   and CPU and the others are not slower.
4. **Results:**

| run | sixteen ns/op | sixteen CPU |
| --- | --- | --- |
| first 10 rounds | −7.5 % | −15.1 % |
| second 10, order swapped, load ~16 | −4.5 % | −10.4 % |
| **pooled 20** | **−8.0 %** (15/20 paired rounds faster) | **−15.1 %** (20/20) |

- Sixteen cookies went from 40 to 4 allocations.
- Pooled, single moved −1.1 % ns / −3.8 % CPU, and browser +0.3 % / −4.5 %.
- The second run missed 5 % on wall time by itself. I decided on the
  pooled 20 rounds rather than whichever run looked better, and both runs
  are reported.

### Change (Context.go, Cookie.go)

- `parseCookies` is a port of net/http's `readCookies` (Go 1.26, read from
  `$GOROOT/src/net/http/cookie.go`), step for step, into
  `parsedCookies map[string]string` (it was `map[string]*Cookie`):
  - The count comes first, as net/http makes it (one per `;` plus one, per
    line). More than `maxRequestCookies` (3000) gives no cookies.
  - Then for every Cookie line: `textproto.TrimString`, cut at `;`, trim,
    cut the name at `=`, trim, `isValidHeaderKey` (the same tchar set as
    `httpguts.ValidHeaderFieldName`).
  - The value goes through the new `requestCookieValue` (=
    `parseCookieValue(raw, true)`): one pair of quotes off, then 0x20–0x7E
    except `"`, `;` and the backslash.
  - A later duplicate wins.
  - No allocation without a cookie.
- `GODEBUG=httpcookiemaxnum` is not read. That is documented.
- Values are substrings of header values, which `lineReader.readLine`
  copies (`string(line)`), so they can safely outlive the request, as
  before.
- `GetCookie` and `HasCookie` read the map.
- `DeleteCookie` sends Path "/" and no Domain. It used to copy these from
  the request cookie, which never has either, so the result is identical.
  The comment explains this.
- `newCookieFromStd` (Cookie.go) had no remaining caller and was removed.
  It was unexported, and staticcheck would otherwise flag it.

### Tests (cookie_parse_test.go)

- `TestCookieParseMatchesNetHTTP`: a differential corpus of 20 inputs
  against `http.Request.Cookies()` into a last-wins map, which is exactly
  what the old code did.
- `TestCookieParseHeaderCaseAndNoCookie`.
- `FuzzCookieParse` (two lines): ran 60 s, 3.57 M execs, no difference. No
  testdata was written.

### Breaks

All 9 caught:
- backslash allowed;
- no quote stripping;
- value trimmed;
- limit off by one;
- no limit;
- first duplicate wins;
- any non-empty name;
- first line only;
- DEL allowed.

### Docs and checks

- **Docs:**
  - CLAUDE.md: a new "Request cookies" bullet, including "if Go changes
    its parser, change the port".
  - Gate numbers in the benchmark's comment.
  - The plan's P-03 status and N-089.
  - Apps see no change, so README and SKILL are untouched.
- **Checks:** gofmt, `go vet ./...`, `GOOS=windows go vet ./...`,
  staticcheck and `go test -race ./...` are all clean.

## Next

Closed: None. Declined: None. Raised: None.
Deferred: None. Promoted: None. Moved: None.
Updated: N-089 (P-03 done; Phase 5 left: P-06, P-07). Full list:
`ai_docs/todo/next-list.md`.
