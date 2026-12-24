-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom
--
-- Synthetic fixture for the received preservation and custom-value gate
-- (#1776). Loaded ONLY by scripts/dogfood/run-received-preservation-fields.sh
-- into the disposable database of its own Compose project; never into a
-- dev, dogfood or production database.
--
-- One plain local account with the seeded Base role (rpf_reader; no
-- password: the spec issues a one-shot password through the bootstrap
-- admin), a peer at a reserved .invalid name that never resolves, and one
-- complete public received asset from it with a verified, pinned original
-- and named view grants to rpf_reader and to the bootstrap admin (the
-- operator, whose claims review needs the record viewable by them under the
-- detail's rule, as any reader's does). Its preservation history has both
-- sources: two claims the peer reported (a transfer success with no file,
-- and a fixity-check FAILURE naming the original's bytes) and two checks
-- this instance made on arrival (a transfer success and a fixity-check
-- success of the same bytes). The reported failure must change nothing
-- checked here.
--
-- No custom-value snapshot is loaded here: this one stack has no peer to
-- send one (the two-instance gates cover the real negotiated send), and the
-- snapshot's schema digests must be the ones this instance's own import
-- receipt records. The
-- runner inserts it after phase 1, from the receipt the operator's real
-- import wrote, as the receiver keeps one (a revision and its immutable
-- fields row, bound to the record's version and file set). It is
-- synthetic, for the UI only: no bytes are stored or transferred.
BEGIN;

INSERT INTO "user" (username, fullname, approved) VALUES ('rpf_reader', 'Received Fields Reader', 1);

INSERT INTO user_roles (user_ref, role_id)
SELECT u.ref, r.id FROM "user" u, roles r WHERE r.name = 'Base' AND u.username = 'rpf_reader';

INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status, handshake_by_user_ref)
SELECT 'https://received-fields.invalid', 'Synthetic peer (received fields gate)', '', TRUE, 'connected', ref
  FROM "user" WHERE username = 'admin';

INSERT INTO federation_inbound_grants
  (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state, target_user_uri, recipient_user_ref)
SELECT p.id, 'https://received-fields.invalid/activities/share-asset-' || g.who,
       'https://received-fields.invalid/users/owner', 'asset',
       'https://received-fields.invalid/assets/6c8f3d2b-0e45-4a71-9b32-4d5e6f7a8b91', 'view', 'live',
       'http://app.aa:8080/users/' || u.username, u.ref
  FROM federation_peers p
  CROSS JOIN (VALUES ('reader', 'rpf_reader'), ('admin', 'admin')) AS g(who, username)
  JOIN "user" u ON u.username = g.username
 WHERE p.instance_url = 'https://received-fields.invalid';

INSERT INTO storage_objects (hash, size_bytes, content_type, backend)
VALUES (repeat('cd', 32), 4096, 'image/png', 'fs');

INSERT INTO federation_received_assets
  (peer_id, activity_uri, actor_uri, origin_asset_uri, origin_asset_id, version_uri, version_number,
   file_set_sha256, record, sensitivity, signer_key_id)
SELECT p.id, 'https://received-fields.invalid/activities/announce-lighthouse',
       'https://received-fields.invalid/users/owner',
       'https://received-fields.invalid/assets/6c8f3d2b-0e45-4a71-9b32-4d5e6f7a8b91', '6c8f3d2b-0e45-4a71-9b32-4d5e6f7a8b91'::uuid,
       'https://received-fields.invalid/assets/6c8f3d2b-0e45-4a71-9b32-4d5e6f7a8b91/versions/1', 1, repeat('0', 64),
       jsonb_build_object('id', 'https://received-fields.invalid/assets/6c8f3d2b-0e45-4a71-9b32-4d5e6f7a8b91',
                          'description', jsonb_build_object('title', 'Lighthouse (synthetic fixture)')),
       'public', 'received-fields.invalid#main-key'
  FROM federation_peers p
 WHERE p.instance_url = 'https://received-fields.invalid';

INSERT INTO federation_received_asset_files
  (received_asset_id, position, role, object_hash, size_bytes, checksums, declared_media_type, declared_original_filename,
   state, verified_at, detected_media_type, detected_by)
SELECT r.id, 0, 'original', repeat('cd', 32), 4096, '[]'::jsonb, 'image/png', 'lighthouse.png',
       'verified', now() - interval '2 hours', 'image/png', 'net/http.DetectContentType'
  FROM federation_received_assets r
 WHERE r.origin_asset_uri = 'https://received-fields.invalid/assets/6c8f3d2b-0e45-4a71-9b32-4d5e6f7a8b91';

INSERT INTO storage_pins (object_hash, pin_subject_type, pin_subject_id)
SELECT repeat('cd', 32), 'federation_received_asset', r.id::text
  FROM federation_received_assets r
 WHERE r.origin_asset_uri = 'https://received-fields.invalid/assets/6c8f3d2b-0e45-4a71-9b32-4d5e6f7a8b91';

UPDATE federation_received_assets r
   SET state = 'complete', completed_at = now() - interval '2 hours',
       authorizing_grant_id = (SELECT g.id FROM federation_inbound_grants g
                                WHERE g.grant_activity_uri = 'https://received-fields.invalid/activities/share-asset-reader')
 WHERE r.origin_asset_uri = 'https://received-fields.invalid/assets/6c8f3d2b-0e45-4a71-9b32-4d5e6f7a8b91';

-- This instance's own arrival checks of the original.
INSERT INTO federation_transfer_events
  (occurred_at, peer_id, peer_instance_url, peer_display_name, received_asset_id, activity_uri, origin_asset_uri,
   version_uri, version_number, sensitivity, file_position, file_role, object_hash, declared_media_type,
   expected_sha256, expected_size_bytes, event_type, outcome, observed_basis, observed_sha256, observed_size_bytes,
   attempt, agent_name, record_state_after)
SELECT now() - interval '2 hours' + e.at, r.peer_id, 'https://received-fields.invalid', 'Synthetic peer (received fields gate)',
       r.id, r.activity_uri, r.origin_asset_uri, r.version_uri, 1, 'public', 0, 'original', repeat('cd', 32), 'image/png',
       repeat('cd', 32), 4096, e.typ, 'success', e.basis, e.sha, e.size, 1, 'artist-alley-asset-receiver', 'complete'
  FROM federation_received_assets r
  CROSS JOIN (VALUES (interval '0 seconds', 'transfer', NULL::text, NULL::text, NULL::bigint),
                     (interval '1 second', 'fixity-check', 'received_bytes', repeat('cd', 32), 4096::bigint)) AS e(at, typ, basis, sha, size)
 WHERE r.origin_asset_uri = 'https://received-fields.invalid/assets/6c8f3d2b-0e45-4a71-9b32-4d5e6f7a8b91';

-- The peer's own reports about the record: its claims.
INSERT INTO federation_received_asset_provenance
  (peer_id, activity_uri, actor_uri, published, published_seconds, published_nanos, origin_asset_uri, received_asset_id,
   version_uri, content_hash, file_position, event_id, event_type, event_date_time, outcome, event, grant_id, received_at)
SELECT r.peer_id, 'https://received-fields.invalid/activities/provenance-' || c.n, 'https://received-fields.invalid/users/owner',
       now() - c.age, extract(epoch FROM now() - c.age)::bigint, 0, r.origin_asset_uri, r.id,
       CASE WHEN c.typ = 'transfer' THEN r.version_uri END, c.hash, c.pos, 'https://received-fields.invalid/events/' || c.n, c.typ, now() - c.age, c.outcome,
       jsonb_build_object('eventType', c.typ, 'eventOutcome', c.outcome), r.authorizing_grant_id, now() - c.age + interval '5 seconds'
  FROM federation_received_assets r
  CROSS JOIN (VALUES ('transfer-1', interval '3 hours', 'transfer', 'success', NULL::text, NULL::integer),
                     ('fixity-1', interval '1 hour', 'fixity-check', 'failure', repeat('cd', 32), 0)) AS c(n, age, typ, outcome, hash, pos)
 WHERE r.origin_asset_uri = 'https://received-fields.invalid/assets/6c8f3d2b-0e45-4a71-9b32-4d5e6f7a8b91';

COMMIT;
