# Federation release verification: v0.12.1 matrix

This page is for the people who verify an Artist Alley release
candidate before it is tagged. It lists the checks that show v0.12.1
federation works between two v0.12.1 instances and with a v0.12.0
peer, what each check asserts, and the refusal and recovery paths it
covers. Run it again for every candidate; a result counts only for the
exact build it ran on.

It changes no protocol rule. The contract is
[the federation spec](../spec/federation/v1.md); the upgrade steps are
in [Upgrading federation peers](federation-upgrade.md).

## What a pass covers

- **Both instances on the candidate.** Every check below except the
  two cross-release checks pairs two instances of the same build.
- **The candidate with v0.12.0.** The mixed-release check pairs the
  candidate with the published v0.12.0 image, from each side, and
  shares through sharing policies from the candidate to v0.12.0. Its
  pass is the support evidence for that one pair of releases.
- **v0.11.1 is refused in both directions.** It is outside support; the
  cross-release refusal check below confirms the refusals, never a
  pairing.
- **Other pairs of releases.** A pass here says nothing about any other
  pairing between two different releases at or above v0.12.0. Such a
  pair is supported only with evidence for that pair.

## How to run it

1. **The Go suite.** `./scripts/test.sh` against the local compose
   stack runs every Go package, including the two-instance gate
   `app/internal/federation/twostack`. That package runs two production
   servers, each on its own database (`AA_DB_NAME_A`, `AA_DB_NAME_B`,
   created and migrated by the script) and storage root, over TLS,
   paired through the real handshake and driven through the real APIs.
   The hosted CI check "Integration tests (full compose stack)" runs
   the same script.
   - A twostack test skips when `AA_DB_PASSWORD` is unset. A skip is not
     a pass: the script sets it, and the run must report the package as
     passed.
   - The script allows each package 30 minutes, and the twostack
     package needs most of that. A run that stops at the bound is a
     failure, whatever passed before it, and a twostack time within 120
     seconds of the bound is a blocker to report, not a pass.
2. **The named received-post browser gate (#1608).**
   `./scripts/dogfood/run-received-post-actions.sh` builds the
   committed HEAD in a disposable stack and runs
   `scripts/dogfood/ui/tests/received-post-actions/named-actions.spec.ts`
   in a real browser.
3. **The received preservation and custom-value browser gate (#1776).**
   `./scripts/dogfood/run-received-preservation-fields.sh` builds the
   committed HEAD in a disposable stack (its database and storage in
   tmpfs, so teardown deletes no volume) and runs
   `scripts/dogfood/ui/tests/received-preservation-fields/preservation-fields.spec.ts`
   in a real browser: an import and mapping approvals through the
   operator pages, then a kept custom-value snapshot (one stack has no peer
   to send one, so the runner keeps it as the receiver would; the
   two-instance gates cover the negotiated send), the
   reader's values and preservation history, the claims review, a revoke
   and a local field change.
4. **The live four-field metadata gate (#1577).**
   `scripts/dogfood/ui/tests/metadata-live/ui-01-asset-metadata-live.spec.ts`
   with `scripts/dogfood/ui/playwright.metadata-live.config.ts` runs
   only against two separately deployed instances of the candidate,
   paired by URL over verified TLS. It is not part of the normal UI
   suite.
5. **The cross-release refusal check (#1582).** Pair the published
   v0.11.1 image and the candidate's image by URL, once in each
   direction, in fresh instances, and read both peers' records, as in
   [When one side still runs v0.11.1](federation-upgrade.md#when-one-side-still-runs-v0111).
6. **The mixed-release sharing policy check (#1794).**
   `./scripts/dogfood/run-mixed-release-policies.sh` builds the
   committed HEAD and runs it beside the published v0.12.0 image, pinned
   by digest (`MIXED_RELEASE_PEER_IMAGE` names another release's digest
   for a later check). Each instance is fresh, with its database and
   storage in tmpfs, on a private network, federating over TLS verified
   against a throwaway root. The script's header lists each step: pairing
   from each side; a library policy whose shares the v0.12.0 instance
   holds in the number the candidate's preview counted, for assets and
   for posts, with its original files fetched and verified and no grant
   for a restricted or embargoed asset; a revoke that becomes an
   exclusion; a scope edit re-issued with no gap; the policy's revoke; a
   rule with two includes and an exclude, and a value change that ends
   its grant; two overlapping policies; and one manual share from
   v0.12.0 back. It drives both instances through their own APIs, reads
   the v0.12.0 instance's grant record only in a read-only session, and
   removes everything it created, failing on any residue. Run it on the
   candidate's final commit; it does not run in CI.

**Negotiation in the twostack gates.** Each gate pairs through the
normal handshake with the normal capability set, which includes
`share-lifecycle-1`, `conversation-1`, `archival-1`,
`original-transfer-1`, `asset-metadata-1` and `asset-fields-1`, and most
gates check the stored lists. The exceptions are stated in the tests: the access-copy
gates add `derived-transfer-1`, which neither v0.12.0 nor v0.12.1
advertises;
`TestTwoStack_RenegotiatePeer_ArchivalProfiles`,
`TestTwoStack_InboundGrants`,
`TestTwoStack_InboundGrants_OlderPeerGetsNothing` and
`TestTwoStack_ConversationQuietWithoutProfile` start from a reduced
set to model a pairing made before the newer profiles; and
`TestTwoStack_MetadataSender_Renegotiation` and
`TestTwoStack_AssetFields_Renegotiation` remove and restore profiles. A reduced set models an older pairing of the same build, not
an older release.

## The matrix

Test names are Go test functions in `app/internal/federation/twostack`
unless another package is named.

| Issue | What must hold | Tests | Refusal and recovery covered |
|---|---|---|---|
| #72 original-file transfer | The origin serves an original only on its own per-request decision; the receiver checks its own record of grants and the origin, verifies size and SHA-256, and only then stores the bytes. | `TestTwoStack_CAS`, `TestTwoStack_CAS_ProductionReceiverNeedsItsOwnRecord`, `TestTwoStack_InboundGrants` | A grant revoked before or during the fetch, a grant to another instance and a restricted asset are refused; bytes tampered in transit are not kept; a timeout is retried without duplicates, and ten concurrent fetches make one request; a receiver without its own grant record fetches nothing. |
| #1574 receiving assets | A peer-wide share that grants the original makes the origin announce the sealed version; the receiver imports and verifies it, and a signed-in user the grant allows sees the record and downloads the original byte for byte. A pairing gains the archival profiles only by negotiating again, keeping its rows and grants. | `TestTwoStack_UploadToView`, `TestTwoStack_ReorderedGrantDispatch`, `TestTwoStack_AssetSender`, `TestTwoStack_AssetIngest`, `TestTwoStack_AssetInbox`, `TestTwoStack_APreviewRetryReleasesAVersionWhoseProcessingNeverEnded`, `TestTwoStack_RenegotiatePeer_ArchivalProfiles` | Anonymous callers get nothing; an origin outage is retried; a revoke makes the receiver refuse the next request; an announcement dispatched before its grant waits (`awaiting_grant`) and completes; a tampered transfer is refused. |
| #1575 versions, flags and withdrawal | A new version is announced under the live share without a regrant and replaces the current one only after its files verify; a version replaced before it was sealed is passed over; flag changes follow the asset; a withdrawal ends access with a `410` notice and a ledger event. | `TestTwoStack_AssetVersionSuccessor`, `TestTwoStack_ANewVersionIsAnnouncedWithoutARegrant`, `TestTwoStack_AVersionReplacedBeforeItWasSealedIsPassedOver`, `TestTwoStack_AnAssetsFlagsFollowItsOrigin`, `TestTwoStack_AssetVersionSuccessorFailures`, `TestTwoStack_AssetWithdrawal` | `fixity_mismatch` and `revoked_during_fetch` leave the current version served; a redelivery keeps one record; a `503` is retried by the worker's own backoff; a tampered withdrawal applies nothing until the real one; a withdrawal after a revoke or after the origin's purge is still applied; it never names a version the peer was not sent. |
| #1577 four descriptive claims and provenance | Title, description, rights URI and required statement travel in both directions, are applied as one snapshot and shown as current metadata beside the unchanged original record; an explicit clear clears; the origin's transfer event arrives as its claim, apart from the receiver's own ledger. | `TestTwoStack_BaselineDescriptiveMembers`, `TestTwoStack_MetadataInbox`, `TestTwoStack_MetadataFlow_Lifecycle`, `TestTwoStack_MetadataFlow_QueuedEditSurvivesRestart`, `TestTwoStack_MetadataFlow_PrivacyRefusesCapturedSnapshot`, `TestTwoStack_MetadataFlow_BeforeVersion`, `TestTwoStack_MetadataSender_Renegotiation`, `TestTwoStack_MetadataSender_QueuedWithdrawal`, `TestTwoStack_MetadataSender_SourceTier`, `TestTwoStack_MetadataAdversarial_Snapshots`, `TestTwoStack_MetadataAdversarial_IdentityAndVersion`, `TestTwoStack_MetadataAdversarial_ReplayAndOrder`, `TestTwoStack_MetadataAdversarial_Authority`, `TestTwoStack_AssetProvenance`, `TestTwoStack_AssetProvenanceIsSentByTheOrigin`, `TestTwoStack_AssetTransferIsRecordedByTheOrigin`; browser: `ui-01-asset-metadata-live.spec.ts` | A queued edit survives a restart; a value made private is refused whole; nothing is sent after the profile is removed, the asset is withdrawn, or it becomes restricted or embargoed; malformed, replayed, reordered and unauthorized snapshots are refused (`metadata_invalid` and the other §18.5 reasons) and change nothing. |
| #1578 annotations | A holder's annotation names the exact version and original; the origin keeps it on its canonical canvas, apart from comments, and shows it in its authenticated IIIF manifest; the author can revise and withdraw it. | `TestTwoStack_AssetAnnotationIsKeptByTheOrigin`, `TestTwoStack_AssetAnnotationLifecycle`, `TestTwoStack_ReceivedAssetAnnotationSender`, `TestTwoStack_ReceivedAssetAnnotationLifecycleSender` | A region past the measured image, a `t=` selector, a lower scope, another user's grant, a peer without `archival-1` or a disabled peer record nothing and send nothing; an annotation made stale by a new version or a revoke is refused for good. |
| #1581 key rotation | After a rotation the receiver opens an envelope only with the recipient's key at the exact named version while it is current or retained, and only with the one current sender key at the exact declared version, in both directions of a rotation. | `TestTwoStack_KeyRotation` | A retained recipient key past its window, and a sender version the receiver has not learned or no longer holds, are refused at dispatch (`decrypt_failed`) with nothing applied and no plaintext fallback; a replay leaves the stored row and its outcome unchanged, and a transport `503` is retried. The test teaches the receiver a new sender key through a stated fixture, not an advertisement. |
| #1791, #1792, #1793 sharing policies | A policy for an `auto-sync` peer makes ordinary per-object shares from its creator, of the whole library, a team's work or the assets matching a rule, and keeps them current; the preview counts what the processor grants; exclusions win; a v0.12.0 peer receives the shares unchanged (ADR 0111). | `TestTwoStack_SharingPolicy`; in `app/internal/federation/policies`, every `TestPolicy_*`, `TestRule_*`, `TestExclude_*`, `TestPreview_*`, `TestLedger_*` and `TestRunner_WakesOnAPolicyWrite`; browser: `sharing-policies-1793.spec.ts`, `federation-readonly-controls-1788.spec.ts`, `federation-admin-wording-1817.spec.ts`; and the mixed-release check above | Restricted and embargoed assets, posts that are not public or not published, posts whose tier is restricted or embargoed, and objects from another instance are never shared; a tier rise withdraws; a revoked policy-made share becomes an exclusion on every linked policy; a scope edit supersedes with no gap; a cleared tier, a lapsed creator, a deleted team or a deleted criterion reference suspends and withdraws; a disabled peer is held and its work waits; a creator without the capability and a peer that is not `auto-sync`, connected and on `share-lifecycle-1` are refused. |
| #1582 supported pairings | Two instances of the candidate pair through the real handshake, negotiate again without re-pairing, and exchange domain activities with visible results (every gate above). The candidate and v0.12.0 pair from each side and exchange shares (the mixed-release check). v0.11.1 is refused in both directions. | `TestTwoStack_RenegotiatePeer`, `TestTwoStack_RenegotiatePeer_ArchivalProfiles`, `TestTwoStack_InboundGrants_OlderPeerGetsNothing`; in `app/internal/http`, `TestHandshake_ProductionRouter_LegacyRootPathRefused`; in `app/internal/federation/peer`, `TestInitiateOffer_OperatorNotes` (v0.11.1's exact refusal answer); and the cross-release check above | An offer on the legacy root path gets `400` `legacy_handshake_path` and no peer record; a refused offer leaves the sender's record pending with the reason and guidance in its notes; a peer without the newer profiles is sent nothing that needs them. |
| #1608 posts and conversations | A shared public post reaches the peer with its revisions and retraction; at comment scope its comments, replies, edits, retractions and likes follow; a named recipient receives only their own sealed copy and is notified once per comment; recipients like, comment and reply through their own instance, and the post's studio applies it. | `TestTwoStack_ConversationFirstSlice`, `TestTwoStack_ConversationReplyWaitsForParent`, `TestTwoStack_ConversationQuietWithoutProfile`, `TestTwoStack_ConversationCommentLifecycle`, `TestTwoStack_ConversationLikeAndUndo`, `TestTwoStack_ConversationLikeNeedsTheSnapshot`, `TestTwoStack_ConversationPostRevision`, `TestTwoStack_ConversationPostRetraction`, `TestTwoStack_ConversationNamedView`, `TestTwoStack_ConversationNamedLike`, `TestTwoStack_ConversationNamedComment`, `TestTwoStack_ConversationNamedCommentFollowUp`, `TestTwoStack_ConversationNamedCommentMixedRoute`, `TestTwoStack_ReceivedPostLike`, `TestTwoStack_ReceivedPostComment`, `TestTwoStack_ReceivedPostReply`, `TestTwoStack_ReceivedPostReplyNotifiesTheParentAuthor`, `TestTwoStack_ReceivedPostNamedActions`, `TestTwoStack_ReceivedAssetLike`, `TestTwoStack_ReceivedAssetComment`, `TestTwoStack_ReceivedAssetOwnLikeWithdrawal`, `TestTwoStack_ReceivedAssetOwnCommentRetraction`, `TestTwoStack_ReceivedAssetOwnCommentEdit`; browser: `named-actions.spec.ts` | A reply or comment that arrives early waits and applies once its dependency does; a replay changes nothing and a replay with other content is refused; a revoke hides the post; a view-scope regrant shows it without the conversation; another user, and each named user on the other's copy, get the ordinary not-found answer; a pause, an expiry or a revoke ends the actions while the author's own withdrawal still goes; without `conversation-1` nothing of the profile is sent. |
| #73 moderation and reports | Pause and block stop traffic in both directions; mute and filters refuse new incoming material locally; reports stay on the reporter's instance and only `system.admin` reads and decides them. | `TestTwoStack_ModerationPauseWithQueuedWorkAndRecovery`, `TestTwoStack_ModerationBlockWithQueuedWorkAndRecovery`, `TestTwoStack_ModerationBlockStopsOriginalFileTransfer`, `TestTwoStack_ModerationInboundPolicy`, `TestTwoStack_ModerationLocalReports` | Queued work fails with the reason in the Outbox and recovers with one requeue; an activity admitted before a block is not applied after an unblock; refusals are `peer_disabled`, `peer_muted` and `content_filtered`; clearing a setting replays nothing; a report sends nothing to the peer, an anonymous report is `401`, a report after the share ends is the read's `404`, an Auditor cannot list or decide reports, and of two opposite decisions one wins and the other gets `409`. |

## Observed before the release-candidate run

These bounded rehearsals ran before the release candidate existed. They
are recorded so that nobody repeats them as new evidence or reads them
as a pass of the candidate.

- **2026-12-08 and 2026-12-10 (UTC), cross-release refusals (#1580,
  #1582).** The published v0.11.1 image against two `dev` edge builds,
  once in each direction, in fresh instances. Every offer was refused,
  no peer was recorded on the refusing side, and no pairing completed.
  Spec §11 records the images and answers.
- **2026-12-21, live four-field metadata (#1577).** Two separately
  deployed instances of one private candidate build, paired by URL over
  verified TLS: the four cases of `ui-01-asset-metadata-live.spec.ts`
  passed in both directions. It shows one build paired with itself, not
  an upgrade or a cross-release pairing.
- **2026-12-25, mixed-release development runs (#1794).** The
  mixed-release check ran against the working tree while it was built,
  before the version bump. Those runs show only that the check passed on
  the build it ran on, not on the candidate.
- **Focused runs during development.** Single gates above were run on
  their own while the work was built. Each shows only that its test
  passed on the build it ran on.

## Release-candidate run

This page does not record the candidate's results. A commit cannot name
itself, so editing this file after the run would change the candidate
that was tested. The release-prep PR records the run instead, next to
this checklist: the exact app commit, the image identity, the commands
run, their outcomes, the CI run links and the artifact checksums.

Verification is complete when the release-prep PR records each result
below for its exact candidate. Until it does, do not call v0.12.1
federation verified.

| Check | Recorded in the release-prep PR |
|---|---|
| Candidate commit and image | the exact app commit and the image identity |
| `./scripts/test.sh`, all packages, twostack time within its bound | the command, its outcome, package counts and the twostack time |
| CI "Integration tests (full compose stack)" on the candidate | the CI run link and its outcome |
| `run-received-post-actions.sh` | the command and its outcome |
| `run-received-preservation-fields.sh` | the command and its outcome |
| Live four-field metadata gate | the command, its outcome and the build it ran on |
| Cross-release refusal check, both directions | the images used and the answers in each direction |
| Mixed-release sharing policy check | the command, the candidate commit, both image identities (the v0.12.0 image by digest), the outcome and the numbers of each step |
