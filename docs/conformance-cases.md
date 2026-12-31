# FIX session test cases

Where fix2's tests cover the "FIX Session-level Test Cases and Expected
Behaviors" of FIXT 1.1 (edition pinned in
[conformance.md](conformance.md#pinned-editions)), condition by condition.

The strict tests, `TestOfficialCase*` in `fix/session/official_cases*_test.go`,
run each condition with nothing tolerated, by an initiator and by an acceptor
where the case is for all systems. Their subtests are named after the cases.
"Other tests" names tests written before them that check the same condition,
`fix/session`'s unless a package is given; "none found" is not proof there
is none. QuickFIX's scripts (`TestConformance`) are left out: they run with
`QuickFIXTolerations`, against an acceptor only.

- **covered**: the strict test requires what the case expects on the wire, of
  the sequence numbers and of what is delivered. The warnings and errors a case
  has the test output or a log show are mostly not checked.
- **choice**: fix2 does otherwise on purpose; the test requires what it does.
- **gap**: fix2 does not do what the case expects; the strict test, for the
  cases it covers, calls `gap`, which fails once it does.

## Logon

| Case | Condition | Status | Other tests |
|---|---|---|---|
| 1B a, b | connect, send Logon | covered | `TestInitiator_ResendsOnRequest` |
| 1B c | valid answer; MsgSeqNum too high | covered | `TestInitiator_RecoversGapFromLogon` |
| 1B d | invalid answer | gap: disconnects without a Logout | `TestLogonWithoutEncryptMethod` |
| 1B e | answer not a Logon | gap: as 1B d | `TestInitiator_LogonRejected` (a Reject) |
| 1S a | valid Logon; MsgSeqNum too high | covered | `TestEncrypter_Negotiation` (valid only) |
| 1S b | second connection | covered | `TestDynamicSessionRace` |
| 1S c | unknown CompIDs, Logon refused by the handler | covered | `TestDynamicSessionRefused` |
| 1S d | invalid Logon | choice: no Logout, SL §4.3.1; HeartBtInt out of range, covered: with a Logout, SL §4.3.5.2 | `TestFirstLogonValidated`, `TestLogonWithoutEncryptMethod` |
| 1S | first message not a Logon | covered | none found |

## Standard header and trailer

| Case | Condition | Status | Other tests |
|---|---|---|---|
| 2 a, h, j, l, n, p, s | as expected | covered | many |
| 2 b | MsgSeqNum too high | covered | `TestInitiator_RecoversGapFromLogon` |
| 2 c | MsgSeqNum too low | covered | `TestLogoutSessionStatus` |
| 2 d | garbled | covered | `TestLogRedaction` |
| 2 e | PossDup, received or not | covered; too low but never received, gap: ignored | `TestResetPastHeld_NoDuplicates` (received) |
| 2 f | OrigSendingTime after SendingTime | covered but for the Logout's Text: gap | `TestHeldArrival_LogoutStopsHeld` |
| 2 g | OrigSendingTime missing | covered | `TestPossDupInSequenceWithoutOrigSendingTime` |
| 2 i | wrong BeginString | covered | `TestMalformedTagBeginString` |
| 2 k | wrong CompIDs | covered but for the Logout's Text: gap | `TestHeaderProblemCountsTheMessage` |
| 2 m | wrong BodyLength | covered; too large, the next message is lost too, and asked for | `fix`: `TestFramer_Garbled`, `TestFramer_BodyLengthTooLong` |
| 2 o | inaccurate SendingTime | covered but for the Logout's Text: gap | `TestHeaderProblemCountsTheMessage` |
| 2 q | invalid MsgType | covered | `fix/dictionary`: `TestValidate_UnknownMsgType` |
| 2 r | unsupported MsgType | covered, by the handler or the dictionary; not its Reject before FIX 4.2 | `TestUnsupportedMessageType` |
| 2 t | first three fields out of order | covered | `fix`: `TestParseInvalidBeginTag`, `TestParseMissingMsgType`, `TestFramer_Garbled` |
| 3 a, d | valid CheckSum | covered | many |
| 3 b | wrong CheckSum | covered | `TestLogRedaction` |
| 3 c | garbled | covered | `TestMalformedHeaderGarbled` |
| 3 e | CheckSum malformed or not last | covered; bytes after CheckSum are garbage between messages, TV §4.3.4 | `fix`: `TestParseBytesAfterCheckSum` |

## Session messages

| Case | Condition | Status | Other tests |
|---|---|---|---|
| 4 a | Heartbeat when idle | covered | `TestInitiator_Liveness` |
| 4 b | Heartbeat answering a TestRequest | covered | `established`, a helper |
| 5 | Heartbeat received | covered | many |
| 6 | TestRequest after silence, its answer tracked | covered; unanswered, gap: disconnects without a Logout, SL §4.5.5 | `TestInitiator_Liveness` |
| 7 | Reject received | covered | `TestReceipt_Rejection` |
| 8 | ResendRequest received | covered | `TestInitiator_ResendsOnRequest` |
| 9 | sequence numbers set by hand (optional) | in part: `SetNextTargetSeqNum` goes back to 1, `SetNextSenderSeqNum` only forward; a reset of both is `ResetOnLogon`'s | `TestResetOnLogon_StrictAnnouncedWhenSequenceMoved` |
| 10 a to d | GapFill: too high, expected, too low | covered | `TestHeldArrival_GapFill`, `TestInitiator_RecoversGapFromLogon` (b) |
| 10 e | GapFill lowering | covered | none found |
| 11 a, b | Reset forward, or to the same | covered; b logged at Info, not as a warning | `TestResetPastHeld_SeveralGaps`, `TestResetPastHeld_ToExpected` |
| 11 c | Reset lowering | covered | none found |
| 12, 13 a | our Logout, answered or not | covered; choice: waits twice HeartBtInt, SL §4.6, not 10s | `TestLogoutReasonIsOurs`, `TestLogoutTimeoutDefault` |
| 12 | silent after our Logout | gap: Heartbeats and a TestRequest go on | none found |
| 13 b | Logout received | covered: 10s, less with a shorter `LogoutTimeout`; still connected after, a warning logged where the case has an error | `TestLogoutAnswerWait`, `TestAfterLogoutAnswer` |

## Messages and applications

| Case | Condition | Status | Other tests |
|---|---|---|---|
| 14 a | undefined tag | choice: reason 3 ([Contradictions](conformance.md#contradictions)) | `TestRejectUndefinedTagAsInvalidTagNumber` |
| 14 b | required tag missing | covered | `TestRejectingRejects` |
| 14 c | tag of another message | covered | `TestSessionMessagesValidated` |
| 14 d, e, f, h, i | no value, wrong value, format, repeated tag, group count | covered | `fix/dictionary`: `TestValidateWith`, `TestValidate_InvalidEnumValue` (e) |
| 14 g | header, body, trailer order | covered | `fix/dictionary`: `TestValidateWith` (header only) |
| 14 j | group fields out of order | covered | `TestGroupEntryOutOfOrder` |
| 14 k | SOH within a value | gap: rejected with reason 0, not 17 | none found |
| 14 l, m | application not available, conditionally required field | covered, by the handler; not the Reject before FIX 4.2 | none found |
| 14 n | clear and encrypted values differ | outside the strict tests; RefTagID is 91, SecureData, not the field | `TestEncrypter_DecryptionProblem` |
| 15 | fields in another order | covered | none found |
| 16 a | queue while disconnected | covered, the queue being the application's: `Send` returns `ErrNotLoggedOn` and takes no MsgSeqNum | `TestSend_Errors` (before logon) |
| 16 b | reconnect with messages queued | covered, as 16 a: sent once recovered, with new MsgSeqNums and SendingTimes | none found |
| 17 a, b | EncryptMethod (optional) | covered, outside the strict tests; b is a choice, no Reject or Logout | `TestEncrypter_Negotiation` |
| 17 c, e | Signature (optional) | signatures are carried, not verified: e is the application's | `TestEncrypter_SignatureInClear` |
| 17 d | invalid SignatureLength (optional) | outside the strict tests, untested; gap: ignored as garbled, not rejected with reason 8 | none found |
| 17 f, h | SecureData that opens, or not (optional) | outside the strict tests | `TestEncrypter_OpensOnRead`, `TestEncrypter_DecryptionProblem` |
| 17 i | field that must be in clear missing (optional) | outside the strict tests; gap: a CompID is rejected with reason 1, not 7 | `TestEncrypter_UndecryptableHidesHeader` |
| 17 g | invalid SecureDataLen (optional) | outside the strict tests: garbled | `TestMalformedHeaderGarbled` |
| 17 j | left over characters (optional) | the `Encrypter`'s | none |
| 18 a, b | third party addressing (optional) | covered; b by the handler | none found |
| 19 a, b | PossResend | covered as far as the session goes: both delivered, the flag told; dropping duplicates is the handler's | none found |
| 20 | simultaneous ResendRequests | covered; gap: ours, outstanding, is not sent again after the replay | none found |
