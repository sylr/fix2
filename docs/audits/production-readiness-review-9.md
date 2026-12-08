# fix2 production readiness review — ninth audit

**Hold production sign-off for venues that depend on the FIX acceptor to stop admitting Logons during maintenance, and for FIXP operators that require bounded, durable retirement of a connected session.** Both failures were observed through the public APIs. The callback serialization, generated SBE retention, and in-memory deadline repairs from audit eight passed their focused regression tests.

Reviewed on 8 December 2026 at `f6ab411b6e8543e315f39a9fe2fa642cca772cf8` (`master`), relative to [audit eight](production-readiness-review-8.md) at `c7e5579`. This was a change-focused review of FIX shutdown and store monitoring, FIXP lifecycle, generated codecs, transport deadlines, module packaging, and earlier open findings. Runtime observations below are from Linux amd64 with Go 1.27.4. The local root module tag `v0.1.0` points to `ae9cad2`, eight commits earlier. It shares the reviewed FIXP retirement implementation. The classic FIX shutdown API was introduced after that tag.

## New operational findings

### A9-01 · P2 · FIXP retirement can wait indefinitely for application cleanup

An operator retiring a connected session can lose the ability to look it up or retry retirement before the store records the decision. With both write and store timeouts set to 100 ms, retirement was still pending five seconds into a gated `OnUnbound` callback. Opening the session in the test store at that point returned `Retired=false`. A process exit inside that interval would leave startup without the retirement marker. The diagnostic inspected store state in memory and used a simulated clock.

The server claims the session as finalized, removes it from the registry, initiates connection closure and waits on `c.unbound` before calling `Retire` and `Sync` on the store. The reader closes that channel **after** the application returns from `OnUnbound`. The write timeout can close the transport, but it cannot release this wait. Calling the same public API after the callback has already started takes the separate path covered by the audit-eight repair and completes the store operation while the callback is running. [Retirement contract and implementation](../../fixp/session/server.go#L204) · [Callback and channel close](../../fixp/session/session.go#L613)

**Acceptance criterion.** Give retirement a signal that connection I/O and store activity have quiesced, independent of application cleanup. Persist and sync the retirement once it is safe, and continue to serialize `OnFinalized` behind `OnUnbound`. With the callback held, an external retire started on a bound session should complete within the documented bounds and the store should report retired. Releasing the callback should then deliver exactly one finalization. [Diagnostic](audit-evidence/production-readiness-9/retire-starting-bound_test.go.txt)

### A9-02 · P2 · A FIX acceptor can acknowledge a pending Logon after shutdown begins

During a maintenance shutdown, a counterparty can receive a successful Logon after the venue has asked the acceptor to close pending connections. A handler called `Acceptor.Shutdown` from the `ToAdmin` callback preparing the Logon answer. The peer received a FIX 4.4 Logon acknowledgment with sequence number 1. The test exercised session admission only. It sent no business message. [Documented restart behavior](../operations.md#L337)

The acceptor stops watching the pending transport for cancellation before calling `ToAdmin`. Shutdown marks the acceptor as closing and returns immediately to its own callback. On return from the callback, the serving goroutine can attach the transport and process the Logon before the shutdown worker marks the individual session as stopping. The existing removed-session test takes a different path because `Remove` sets that session's stop flag synchronously. [Shutdown decision](../../fix/session/acceptor.go#L357) · [Pending connection handoff](../../fix/session/acceptor.go#L545) · [Attach guard](../../fix/session/conn.go#L168)

A handler initiating maintenance from its own Logon callback can also return an error from that callback to refuse the current connection. [Handler contract](../../fix/session/handler.go#L75)

**Acceptance criterion.** Order the decision to stop admitting sessions with the pending-to-attached handoff. A shutdown requested during `ToAdmin` must produce a silent close for that peer. An already established peer should still receive the requested maintenance Logout. Exercise callback-initiated shutdown without first removing the session, and retain the existing tests for callback return and established-session draining. [Diagnostic](audit-evidence/production-readiness-9/shutdown-during-toadmin_test.go.txt)

### Release packaging observation

The tree and the local `contribs/fixpecho/v0.1.0` tag both contain a 10,053,666-byte executable at `contribs/fixpecho/fixpecho`. Its Go metadata identifies a Darwin arm64 build of `ae9cad2` with `vcs.modified=true`. The supported Makefile builds into `dist/`. The tracked executable gives someone working from the checkout a second, platform-specific binary whose exact inputs are unknown. Remove it from future source releases and ignore that package-local output name. The binary was inspected with `file`, `git ls-tree` and `go version -m`. [Build targets](../../contribs/fixpecho/Makefile#L26)

## Earlier findings

| Finding | Disposition at this revision |
|---|---|
| A8-01 · Overlapping FIXP callbacks | Re-establishment now waits for the preceding unbind callback, and retirement can defer finalization behind it. The reconnect, retire-during-unbind and retire-from-unbind controls passed three race runs. A9-01 concerns the durability wait when retirement **starts while bound**. |
| A8-02 · SBE decoder retention | The shrink and older-version paths now release dropped entries. Both generated-decoder regression tests passed three race runs. |
| A8-03 · In-memory deadlines | The expired-deadline regression passed three race runs. The full in-memory transport package also passed. |
| A7-01 · Replay after final Logout | Reproduced three times under the race detector. When the queued range included Logout, the wire showed an order replay and GapFill following the final Logout. [Retained diagnostic](audit-evidence/production-readiness-8/fix-session/queued-replay-logout_test.go.txt) |
| A7-02 · Concurrent TCP Accept cancellation | Reproduced three times under the race detector on isolated loopback. The second caller returned only after cancellation of the first accept. The sole-caller control passed. [Listener implementation](../../transport/tcp/tcp.go#L120) |
| A7-03 · Missing Binance trade JSON | Open by source comparison. The timestamp conversion and discarded encoder error are unchanged. The earlier fake-exchange diagnostic was not rerun. [Output path](../../contribs/binancemd/output.go#L221) |
| A7-04 · Jepsen provisioning dependency | The infrastructure module still pins the previously flagged version of x/net. The audit-eight scan applies to provisioning tooling. This pass did not refresh the advisory database or establish runtime exposure. [Module pin](../../jepsen/infra/go.mod) · [Previous scan and scope](production-readiness-review-8.md) |

## Verification

The diagnostic assertions encode the expected API behavior. The two new assertions both failed in **8/8** ordinary test runs. Under `-race -count=3`, retirement failed **3/3** and shutdown failed **2/3**, consistent with the scheduling window in the shutdown path. The race detector reported no data race in those runs.

| Check | Result |
|---|---|
| Root Linux amd64 race suite | Classic FIX and FIXP engines, dictionaries, SBE generation and decoder tests, SOFH, TCP, memory transport, and local end-to-end tests passed. The root command exited with a setup failure for `cmd/fix2gen` and `internal/gen/tagvalue` because Jennifer v1.7.1 was absent from the offline dependency cache. |
| Contrib and Jepsen race suites | Binance FIX SBE and FIXP echo passed with their local fixtures. Binance and Coinbase market-data commands lacked zerolog v1.35.1. SQLite and the Jepsen node lacked go-sqlite3 v1.14.52. The Jepsen inventory tests passed. The provisioning packages lacked their pinned Pulumi dependencies. |
| Linux amd64 SIMD race suites | Passed for the FIX parser, both session engines, transports and SOFH with `GOEXPERIMENT=simd`. |
| Store and recovery controls | All three FIX store watchdog tests passed 20 repetitions. The FIXP crash-model tests passed three race repetitions. Non-race allocation tests passed in the FIX parser, classic FIX session and rich SBE decoder packages. |
| Focused Linux vet | Passed for `./fix/...`, `./fixp/...`, `./transport/...` and `./sofh`. |
| Prior diagnostics | Final-Logout replay and concurrent TCP accept both reproduced in 3/3 race runs. The separate audit-eight benchmark dependency observation is still historical evidence. Its module pin was unchanged. |

The [verification summary](audit-evidence/production-readiness-9/verification-summary.json) lists package outcomes and diagnostic counts.

The tests ran in disposable namespaces using the host Go toolchain and a read-only offline dependency cache. Networked tests used private loopback. The race suites excluded the two audit-only assertions, which were run separately. External QuickFIX conformance, Silverflash interoperability, live venues, a Jepsen deployment, filesystem crash testing, cross-platform CI, sustained load, and a fresh dependency scan remain outside this run.

### Repeating the two new checks

Use a disposable checkout of the reviewed revision. Copy the [FIX diagnostic](audit-evidence/production-readiness-9/shutdown-during-toadmin_test.go.txt) to `fix/session/audit9_test.go` and the [FIXP diagnostic](audit-evidence/production-readiness-9/retire-starting-bound_test.go.txt) to `fixp/session/audit9_test.go`. Both use in-memory transport.

```sh
go test -count=8 -run '^TestAudit9' ./fix/session ./fixp/session
go test -race -count=3 -run '^TestAudit9' ./fix/session ./fixp/session
```
