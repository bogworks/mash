---
status: proposed
date: 2026-12-09
decision-makers: mash maintainer (standing practice: SAP signing and verifying go through the SAP Go SDK)
---

# mash keeps no old Agent-Sender parser or verifier as a test oracle, and the SDK verdicts for ADR 0173's differences are asserted directly

Amends: ADR-0173

## Context and Problem Statement

[ADR 0173](0173-mash-adopts-the-sap-sdks-strict-agent-sender-parser-outright-and-ten-shapes-it-read-before-are-now-malformed.md)
adopts the SAP SDK's strict `Agent-Sender` parser and says "mash's old parser and verifier stay in the tree as a test
oracle only", with an oracle test that holds an old column (the lenient parser's verdict) and a strict column for every
fixture. The last production signing and verifying now goes through the SDK, and the pull request that does this removes
mash's own `Sign`, `IDSig`, `VerifyIDSig` and the exported `VerifyStored`, and the tests that ran the old verifier. Once
the old verifier is gone, the old column (`expectMash`) is data nothing asserts. Does mash keep the old code only to
check that column?

## Decision Drivers

* Standing practice: mash signs and verifies through the SAP Go SDK and does not keep a second implementation.
* A second verifier is code mash does not run in production; it must still be built, read and kept correct.
* No recorded verdict should be data that no test asserts.
* ADR 0173's accepted differences (the ten shapes and the listed extra inputs) must stay checked.

## Considered Options

* Keep the old parser and verifier in the tree as a test oracle (ADR 0173 as written).
* Remove them, keep `expectMash` as unasserted data.
* Remove them and the `expectMash` field; assert the SDK's verdict for each difference directly (chosen).

## Decision Outcome

Chosen option: the third. The old lenient parser and verifier are removed and are no longer kept as a test oracle; the
sentence of ADR 0173 that keeps them is replaced by this record.

What replaces the oracle:

* The `expectMash` field is removed from the compat corpus in `internal/sap` and from its copy in `internal/sapsdk`.
  Nothing is left as unasserted data.
* The documented verdict differences of ADR 0173 become explicit SDK-verdict expectations. Every case that mash's old
  parser read differently carries `expectSDK` (asserted against the SDK in `TestCompatCorpusSDKVerdicts` and against
  the adapter, with its class, in `TestStrictColumn`), a `why` that says what the old parser read it as, and one of the
  ten shapes. A case with a `why` and no shape, or a shape and no `why`, fails; so does a shape no case covers, and an
  eleventh differing case.
* The signing side is held by a known-answer test, `TestSignKnownAnswer` in `internal/sapsdk`: the adapter must write
  the exact SAP Appendix B.13 header and a fixed `id_sig`, both captured from mash's own signer before it was removed,
  and the SDK must read that header as verified. `TestSignAndIDSigThroughTheAdapter` does the same for the edge cases
  (a name that is not ASCII, an empty name, a time with fractions of a second).
* One verdict changes: the SDK refuses an `id_sig` with a carriage return or a line feed in it, which mash's old check
  accepted. mash never writes one.

### Consequences

* Good, because there is one verifier, the SDK's, and mash keeps no code it does not run.
* Good, because every difference ADR 0173 lists is still asserted, against the SDK itself.
* Bad, because the old verdicts are kept only as words in each case's `why`; a regression in the SDK that moved a verdict
  toward the old reading is caught by `expectSDK`, not by a comparison with the old code.

### Confirmation

`TestCompatCorpusSDKVerdicts` and `TestStrictColumn` (every differing case has a `why` and a shape, every shape is
covered), `TestSignKnownAnswer`.

## Pros and Cons of the Options

### Keep the old parser and verifier as a test oracle

* Good, because the old column is checked live.
* Bad, because it keeps a second verifier that production never calls.

### Remove them, keep `expectMash` as unasserted data

* Bad, because data nothing asserts goes stale without notice.

### Remove them and the field, assert the SDK verdicts

* Good, because everything recorded is asserted and the ten shapes stay tied to explicit expectations.

## More Information

Amends ADR 0173 (its oracle sentence and the first Confirmation item's "mash's verifier" side). Related: ADR 0173.
