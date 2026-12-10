# Profile conversation-1 vectors (proposed)

These fixtures document the proposed `conversation-1` contract in
[v1.md §16.8](../../../../../../docs/spec/federation/v1.md) (#1608,
ADR 0108). The contract is a draft. It is not implemented, not advertised
and not frozen (v1.md *Implementation status* S5).

**Harnesses run the member stage and one digest for every vector, and
the receipt of one vector.**
`TestConformance_Conversation1` (`../../../conversation_conformance_test.go`)
reads every vector and runs, for each delivery, `federation.Unmarshal` and
the production member check `federation.ValidateMembers` with the inbox's
member context (`inbox.MemberContext` with `inbox.Applies` for the vector's
`negotiated`, receiver origin `https://studio-b.example`), and
`inbox.MemberReason` for a refusal. That is stage 10a of `PostInbox` and
`PostInboxBatch`, before admission:

- the two vectors whose `enforcement.now` is `federation.ValidateMembers`
  (`reject_profile_not_negotiated`, `reject_invalid_audience`) are refused
  at that stage with exactly their expected reason and status;
- every other vector's deliveries pass that stage, which says nothing
  about their receipt answer;
- `reject_conflicting_duplicate`'s `delivery_logical_digest` is checked with
  `federation.ConversationLogicalDigest`. Its stored digest is not
  recomputed: the vector carries no stored envelope.

`TestConformance_Conversation1Receipt_RejectUnadmittedShare`
(`../../../inbox/conversation_receipt_conformance_test.go`) runs
`reject_unadmitted_share` on a database. It receives and applies the
vector's admitted share through the production inbox and dispatcher, then
sends each delivery, signed at send time, through the production
`PostInbox` and `PostInboxBatch`. It checks the expected receipts
(`audience_refused`: `422`, and the batch entry `rejected`), one audit
entry for the delivery, that nothing is stored, applied or waiting, and
that the admitted grant is unchanged. That vector's `enforcement.now`
stays `null`, because `now` names only the pure check above.

**Receipt admission for every other vector, the repeated-`id` answer and
dispatch are not run by any harness yet** (#1608: they need the
database). The reference
implementation has an unreleased first slice (v1.md *Implementation status*
S5) whose own tests cover the bootstrap, comments and replies, and the edit
and retraction of a comment, but not through these files.

All hosts are synthetic. `studio-a.example` is the post's origin and the
sender. `studio-b.example` is the receiver. Envelopes are the logical
content after any decryption. Their `signature` is omitted and is assumed
to verify under v1.md §5. Every delivery is signed separately, because
`aa:audience` is part of what is signed.

## Fixture shape

| Key | Meaning |
|---|---|
| `description` | what the vector shows, in one paragraph |
| `spec` | the sections it exercises |
| `stage` | `receipt` (the answer at receipt only), `receipt+dispatch` (also the state dispatch records), or `duplicate` (a repeated `id`) |
| `negotiated` | the profile tokens in the receiver's stored intersection with the sending peer |
| `state` | what the receiver holds before the deliveries (below) |
| `deliveries` | the deliveries, in order, each `{ingress, envelope}`. `ingress` is `singleton` (`PostInbox`) or `batch` (one entry of `PostInboxBatch`) |
| `expected` | the expected answers (below) |
| `enforcement` | `now` names the pure check that decides the vector (`federation.ValidateMembers` for a member-stage refusal), or is `null` when the vector's outcome is decided after the member stage; `pending` is `#1608` |

`state` holds:

- `admitted_shares`: the `aa:Share` activities the receiver has stored
  from the sending peer, each with `id`, `object`, `target_user` (`null`
  for peer-wide), `scope`, `applied` and `live`.
- `snapshots`: the `aa:post` snapshots held, each with its `post` and the
  `grant` it is associated with.
- `stored_activities`: activities already stored, each with `id`, `type`,
  `object`, `associations` (the grant ids) and `logical_digest`, and the
  signed `actor` where a retraction depends on it.

`expected` holds:

- `receipt`: one entry per delivery, with `ingress`, `outcome`
  (`accepted` or `rejected`), `status` and `reason` (a v1.md §12.1 reason,
  empty when accepted). `status` follows the §16.8 answer table: for a
  singleton the HTTP status (`202`, `200` for a matching replay, `400`,
  `422` or `429`), and for a batch the entry's `accepted`, `replayed` or
  `rejected` (a pending bound answers the whole batch `429` instead).
- `dispatch`: the state dispatch records (`applied`, or a pending state of
  §16.8) and the resulting `associations`, or `null` when the delivery was
  refused at receipt.
- for `duplicate`: `delivery_logical_digest` and `stored_after`, which
  must equal the stored state before the delivery.

`logical_digest` is the §16.8 digest: SHA-256, in lowercase hex, over the
RFC 8785 form of the envelope with `aa:audience`, `signature` and any
encryption wrapper removed.

## Fixtures

| File | Shows |
|---|---|
| `accept_public_share_snapshot.json` | the bootstrap `aa:Share` with `aa:post` and no `aa:audience`, admitted with no earlier evidence |
| `accept_public_comment_create.json` | a comment `Create` under an admitted, applied peer-wide comment grant |
| `accept_public_comment_reply.json` | a reply naming the `Create` that delivered its parent under the same grant |
| `reject_profile_not_negotiated.json` | the profile missing from the stored intersection |
| `reject_invalid_audience.json` | an `aa:audience` off the sender's origin |
| `reject_unadmitted_share.json` | an `aa:audience` naming no admitted `aa:Share`, refused as a singleton and as a batch entry |
| `reject_conflicting_duplicate.json` | a repeated `id` with different logical content, which changes nothing stored |
| `accept_comment_edit.json` | an `Update` of a comment, under the grant the comment was accepted under, applied to that association only |
| `accept_comment_retraction_after_revoke.json` | the exact `Delete` of an accepted comment after its grant was revoked, admitted by the Retraction rule |
| `reject_retraction_other_audience.json` | a `Delete` of an accepted comment whose `aa:audience` is another, ended grant, refused as a singleton and as a batch entry |
