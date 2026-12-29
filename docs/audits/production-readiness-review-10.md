# fix2 production readiness review — tenth audit

**Hold production sign-off for deployments that rewind FIX inbound sequence numbers, rely on FIXP recovery across a retention boundary, or retire FIXP sessions during establishment or from message callbacks.** A clean SQLite restart can restore the wrong sequence number. Two fix2 peers can agree to skip messages that the sender still holds. The original diagnostics for both audit-nine findings now pass.

Reviewed on 26 December 2026 at `33181b385d3d77b487915208e58ce1fa3a15eedf` (`master`), 25 commits after [audit nine](production-readiness-review-9.md) at `f6ab411`. The review covered the 62 changed files and followed session, recovery, store and transport behavior beyond the diff. Runtime observations are from Linux amd64 with Go 1.27.4. The local root module tag `v0.1.0` points to `ae9cad2`, 33 commits earlier. The contrib tests used the checkout through their local module replacements.

## New operational findings

### A10-01 · P2 · A successful FIX target rewind can leave the wrong restart position

After Logon 1 and order 2, the store expected 3. In each case `SetNextTargetSeqNum(2)` succeeded. The peer closed without sending a Logout that could consume another number. The session drained, stopped and signaled `Done`. Reopening its SQLite file gave the following results. A separate in-memory test found the same discrepancies after delivery went idle.

| Traffic around the rewind | Live next target | SQLite after reopen |
|---|---:|---:|
| Idle, no further message | 2 | 2 |
| Old order 3 in `FromApp` during the rewind, callback then released | 2 | 4 |
| Idle at rewind, replacement order 2 then processed | 3 | 2 |

The first failure can make a restart treat the agreed replay as too low. The second can cause repeat processing. The [setter](../../fix/session/lifecycle.go#L517) moves the store and resets `committed` within the same generation. [Callback completion](../../fix/session/delivery.go#L332) still advances that counter for old deliveries in the generation. Separately, the delivery worker still remembers 3 as the last value written. When the replacement brings the target back to 3, even a [forced flush](../../fix/session/delivery.go#L434) skips the write.

**Acceptance criterion.** Deliver already accepted messages as promised, while preventing their completion from advancing the replacement sequence. Update the worker's checkpoint and retry state together with a successful manual move. Require agreement after idle, callback drain and clean reopen in all three cases. [Memory diagnostic](audit-evidence/production-readiness-10/audit10_target_test.go.txt) · [SQLite diagnostic](audit-evidence/production-readiness-10/audit10_sqlite_test.go.txt)

### A10-02 · P2 · FIXP recovery can report retained messages as lost

A Recoverable sender had sent 1 through 3 and evicted only 1. A client resuming at inbound 0 with the [default request limit](../../fixp/session/config.go#L67) of 1,000 received `OnLost(1,3)`. When its handler consented, the engine recorded and synced inbound 3 without delivering 2 or 3. The sender's store still returned both. With `RetransmitBatch=1`, the same peers reported only 1 lost and delivered 2 and 3 in order. This violates the [delivery guarantee](../fixp.md#L462).

This requires a gap crossing an eviction boundary. [The sender keeps every message by default](../../fixp/session/config.go#L75), and [BaseHandler refuses loss](../../fixp/session/handler.go#L89). A handler that declines the skip ends the connection and can retry. The diagnostic seeded two previously established memory stores and ran the client and server over memory transport.

[Range](../../fixp/store/store.go#L144) fails before returning any message if even one is gone. The [sender](../../fixp/session/recovery.go#L586) answers the whole request with one `OutOfRange`. The [receiver](../../fixp/session/recovery.go#L381) treats the unresolved part up to the request end or first held message as lost. The rejection conveys no eviction boundary.

**Acceptance criterion.** Narrow rejected requests until the unavailable prefix is known. Report only that prefix, advance past it only with consent and deliver the retained suffix in sequence. Cover partial and late replies, bounded retries and refusal to skip. [Diagnostic](audit-evidence/production-readiness-10/audit10_retention_test.go.txt)

### A10-03 · P2 · A FIXP server can acknowledge establishment after retirement completes

The peer received an `EstablishmentAck` for a session after `Server.Retire` returned success, the session disappeared from the registry, the store reported it retired and `OnFinalized` ran. A store wrapper held the return of the first successful establishment `Sync` while allowing retirement to sync. Only then did the test release establishment. The server subsequently closed the connection before binding it. The test exercised establishment only.

[Manual retirement](../../fixp/session/server.go#L224) can claim a session in `StateEstablishing`. Only automatic retirement defers there. With no bound connection yet, retirement bypasses the wait for connection shutdown. [Establishment](../../fixp/session/server.go#L648) still [writes the acknowledgment](../../fixp/session/server.go#L695) before [run](../../fixp/session/session.go#L568) sees the final state. The [existing race test](../../fixp/session/review_test.go#L165) accepts [either reply](../../fixp/session/helpers_test.go#L362) without checking its order relative to retirement.

**Acceptance criterion.** Serialize manual retirement with the establishment store operations and acknowledgment. If retirement wins, suppress the acknowledgment. If establishment wins, retire the bound connection safely. Check the peer's reply, store lifetime and single finalization in both orders. [Diagnostic](audit-evidence/production-readiness-10/audit10_establish_test.go.txt)

### A10-04 · P2 · Synchronous FIXP retirement from OnMessage waits for itself

When `OnMessage` calls `Server.Retire(ctx, s.ID())` synchronously on its own bound session and wins the retirement claim, it cannot return. [Retire](../../fixp/session/server.go#L204) claims and removes the session, then [waits for the reader to finish](../../fixp/session/server.go#L254) before recording retirement. That reader is [executing OnMessage](../../fixp/session/conn.go#L948). Neither the callback context nor the write and store timeouts break the cycle. The [handler contract](../../fixp/session/handler.go#L26) requires prompt returns and gives no warning about this call.

The diagnostic ran retirement in a helper goroutine with the callback context so the handler could escape after five simulated seconds. With both timeouts at 100 ms the session was then absent from the registry and `Retired=false` in the store. Once the callback returned, retirement completed. The audit-nine repair releases the waiter before `OnUnbound`, which is [after the read loop](../../fixp/session/session.go#L594). Until this is resolved, hand retirement to a separate worker and return from the callback without waiting.

**Acceptance criterion.** Refuse a synchronous call from the session's active reader callback before claiming the session, or provide a safe asynchronous request with explicit completion semantics. Document the callback rules and retain successful retirement from and during `OnUnbound`. [Diagnostic](audit-evidence/production-readiness-10/audit10_callback_test.go.txt)

### A10-05 · P3 · The first Builder.AppendTo now allocates with sufficient buffer space

For a ten-field order with no groups, a 512-byte destination and a 131-byte message, the first append went from zero allocations at `f6ab411` to two at `33181b3`. Reuse took zero at both revisions. The test excluded construction and gave each of 100 measured calls and the warm-up its own populated builder. Both the [API](../../fix/builder.go#L283) and [README](../../README.md#L26) promise allocation-free encoding under these conditions.

The field-section changes in `5c2b45b` and `31255e0` left a [slice that grows during serialization](../../fix/builder.go#L394). The [many-field test](../../fix/builder_test.go#L597) serializes before measuring, so it only covers reuse.

**Acceptance criterion.** Restore the stated guarantee or explicitly document the preparation and capacity required. Measure first use, reuse and growth beyond the previous field count separately. [Diagnostic](audit-evidence/production-readiness-10/audit10_append_test.go.txt)

### Release packaging observation

The tracked `fixpecho` executable from audit nine is gone and the [local output name is ignored](../../contribs/fixpecho/.gitignore#L2). The local `contribs/fixpecho/v0.1.0` tag still contains the 10,053,666-byte file. All six [distribution builds](../../contribs/fixpecho/Makefile#L26) for Linux, Darwin and Windows on amd64 and arm64 passed checksum verification.

The unpacked root Go module ZIP built successfully. Its test suite failed in [real dictionary validation](../../fix/dictionary/checks_test.go#L787) and [FIX 4.4 malformed headers](../../fix/session/malformed_tag_test.go#L563). Four XML fixtures live under nested modules that Go excludes from the ZIP. Both tests also failed in a ZIP of `f6ab411`. The [group validation benchmark](../../fix/dictionary/validate_bench_test.go#L44) uses the same missing FIX44.xml. Keep required fixtures in the root module or separate checkout-only integration cases, then test the unpacked module before release. [Local ZIP reproducer](audit-evidence/production-readiness-10/module-zip.go.txt)

## Earlier findings

| Finding | Disposition at this revision |
|---|---|
| A9-01 · Retirement during cleanup | Fixed in the original scenario. [Connection completion and callback completion](../../fixp/session/session.go#L604) now have separate signals. The original bound-session diagnostic passed eight ordinary and three race runs with cleanup held. |
| A9-02 · Shutdown during Logon | Fixed in the original scenario. [After ToAdmin](../../fix/session/acceptor.go#L564) and [during admission](../../fix/session/logon.go#L157) the session checks for shutdown. The original diagnostic passed eight ordinary and three race runs. The [gated listener test](../../fix/session/shutdown_test.go#L111) also covers authentication. |
| A8-01 to A8-03 · Callback order, SBE retention and memory deadlines | Re-establishment, retirement during and from unbind, both decoder release cases and expired deadlines passed three race runs each. |
| A7-01 · Replay after final Logout | Open in 3/3 race runs. When the [queued range](../../fix/session/replay.go#L298) included Logout, the wire showed order 1, replay 1, Logout 2, replay 1 and GapFill 2. Both [controls](audit-evidence/production-readiness-8/fix-session/queued-replay-logout_test.go.txt) passed. |
| A7-02 · Concurrent TCP Accept cancellation | Open in 3/3 race runs on private loopback. The second caller waited for the first to cancel before it could acquire the [mutex](../../transport/tcp/tcp.go#L120). The [sole caller](audit-evidence/production-readiness-8/fix-session/tcp-concurrent-accept_test.go.txt) returned on time. |
| A7-03 · Missing Binance trade JSON | Open in 3/3 race runs. The [fake exchange](audit-evidence/production-readiness-8/clients/sbe-trade-timestamp_test.go.txt) produced IDs 1 and 3, omitting 2 without a command error for both unsupported timestamps. Ordinary and year-9999 controls passed. The [encoder error](../../contribs/binancemd/output.go#L221) is still discarded. |
| A7-04 · Jepsen provisioning dependency | Open by dependency version. The infrastructure module still selects [x/net v0.59.0](../../jepsen/infra/go.mod#L110). The separate [benchmark module](../../fix/tests/benchmarks/go.mod#L19) moved from v0.24.0 to v0.65.0. Checked both with `go list -m`. The [earlier scan](production-readiness-review-8.md) remains historical evidence about tooling. |

The disposition tables through [audit seven](production-readiness-review-7.md#prior-remediation-and-new-functionality) record the original audit-one through audit-six cases as addressed. This pass used the current regression suites for those cases. A7-01 concerns outbound replay already queued when the final Logout is released.

## Verification

All six new diagnostic tests assert the expected behavior. Each failed **8/8** ordinary and **3/3** race runs, with no data race reported. The memory-store rewind and three FIXP cases also failed **3/3** ordinary runs at `f6ab411`. The first-append assertion passed **8/8** ordinary and **3/3** race runs there. Only the current revision was tested for the SQLite rewind.

| Check | Result |
|---|---|
| Stock suites | Root ordinary, race and `GOEXPERIMENT=simd` race suites passed. All five contrib modules, Jepsen node and infrastructure Go tests, and the benchmark module passed under race. TCP and node tests used private loopback, the infrastructure archive test used a Git checkout and benchmarks required `make generate`. |
| Protocol and recovery | All 505 QuickFIX-Go v0.9.13 acceptance scripts passed in ordinary and race runs with the [compatibility settings](../../fix/session/conformance_test.go#L93). FIX store timeouts, retention, shutdown, SQLite checkpoint, range, replay cancellation, restart and close cases, and FIXP crash-model tests passed three race repetitions. |
| Changes since audit nine | The [recorded Logout reason](../../fix/session/conn.go#L324) survived an early answer. [Binance partial answers](../../contribs/binancefix/receipt.go#L204) now mark a queued request written. Cancel-replace, list-cancel and timeout cases passed ten race repetitions, receipt tests five. Integral float formatting, reserved fields, repeated tags, wide groups and concurrent first use passed focused checks. |
| Benchmarks and CI | [Agent exit status and Linux peak RSS](../../fix/tests/benchmarks/cmd/fixbench/run_test.go#L51) passed. All 16 local fix2 and QuickFIX-Go combinations completed with both RSS fields, covering orders and market data at windows 1 and 32. [CI](../../.github/workflows/go.yaml#L32) runs ordinary and SIMD builds on Linux amd64 and arm64, with weekly extended fuzzing. The [action lockfile](../../.github/workflows/actions.lock#L5) lists all five direct references. Darwin timer assembly now needs separate execution. |
| Generation and tooling | Root and three venue modules regenerated without tracked differences. Vet and `go mod tidy -diff` passed across nine modules after populating the dependency cache. Five six-second fuzz runs passed. FIXP server coverage was particularly limited at 11 executions. |

In eight alternating benchmark pairs on the same two logical CPUs, median NewOrderSingle validation fell from 1,142.5 to 802.3 ns and FIX 4.4 group validation from 3,213 to 2,501 ns. Both went from three allocations to zero. Warm `AppendTo` went from 596.3 to 568.9 ns. Ten groups of 16 fields improved by 36%, while the smaller four-field cases with 1, 2 and 10 instances were 6–8% slower. Those cases warrant longer runs given the spread of these short samples. Session send and receive medians moved by −4.4% and +0.7%. These local measurements do not establish sustained throughput.

The [verification summary](audit-evidence/production-readiness-10/verification-summary.json) includes package results, diagnostic counts, fixture paths, ZIP instructions and benchmark settings. Audit assertions ran separately from stock tests in disposable trees. This review did not run live venues, Silverflash, non-Go benchmark agents, a Jepsen deployment or Clojure checker, physical crash tests, cross-platform execution, sustained load or a fresh advisory scan.

### Repeating the new checks

From the repository root, set `e` to the evidence directory before entering a disposable source archive of `33181b3`. Run both test commands in each module even though the assertions fail at this revision.

```sh
e="$PWD/docs/audits/audit-evidence/production-readiness-10"
work=$(mktemp -d)
git archive 33181b385d3d77b487915208e58ce1fa3a15eedf | tar -x -C "$work"
cd "$work"
cp "$e/audit10_target_test.go.txt" fix/session/audit10_target_test.go
cp "$e/audit10_sqlite_test.go.txt" contribs/store/sqlite3/audit10_sqlite_test.go
cp "$e/audit10_append_test.go.txt" fix/audit10_append_test.go
for name in retention establish callback
do
  cp "$e/audit10_${name}_test.go.txt" "fixp/session/audit10_${name}_test.go"
done
go test -count=8 -run '^TestAudit10' ./fix ./fix/session ./fixp/session
go test -race -count=3 -run '^TestAudit10' ./fix ./fix/session ./fixp/session
cd contribs/store/sqlite3
go test -count=8 -run '^TestAudit10' .
go test -race -count=3 -run '^TestAudit10' .
```
