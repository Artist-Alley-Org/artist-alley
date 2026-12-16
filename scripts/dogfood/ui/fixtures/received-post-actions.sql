-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom
--
-- Synthetic fixture for the named received-post action gate (#1608).
-- Loaded ONLY by scripts/dogfood/run-received-post-actions.sh into the
-- disposable database of its own Compose project; never into a dev,
-- dogfood or production database.
--
-- Three plain local accounts with the seeded Base role (rpa_alice,
-- rpa_bob, rpa_carol; no password: the runner's spec issues each a
-- one-shot password through the bootstrap admin), a peer at a reserved
-- .invalid name that never resolves (so nothing can reach a live
-- instance), and two grants received from it for one public post, each
-- bound to one account: rpa_alice at comment scope, rpa_bob at view
-- scope. Each grant has its received post, taking comments. rpa_alice's
-- record also shows one comment the peer delivered under her grant (a
-- received comment and its association with her record and grant), the
-- parent her Reply names; rpa_bob's view record shows no conversation.
BEGIN;

INSERT INTO "user" (username, fullname, approved) VALUES
  ('rpa_alice', 'Received Actions Alice', 1),
  ('rpa_bob', 'Received Actions Bob', 1),
  ('rpa_carol', 'Received Actions Carol', 1);

INSERT INTO user_roles (user_ref, role_id)
SELECT u.ref, r.id FROM "user" u, roles r
 WHERE r.name = 'Base' AND u.username IN ('rpa_alice', 'rpa_bob', 'rpa_carol');

INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status, handshake_by_user_ref)
SELECT 'https://received-post-actions.invalid', 'Synthetic peer (received-post action gate)', '', TRUE, 'connected', ref
  FROM "user" WHERE username = 'admin';

INSERT INTO federation_inbound_grants
  (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state, target_user_uri, recipient_user_ref)
SELECT p.id, 'https://received-post-actions.invalid/activities/share-' || g.who,
       'https://received-post-actions.invalid/users/owner', 'post',
       'https://received-post-actions.invalid/posts/harbour', g.scope, 'live',
       'http://app.aa:8080/users/rpa_' || g.who, u.ref
  FROM federation_peers p
  CROSS JOIN (VALUES ('alice', 'comment'), ('bob', 'view')) AS g(who, scope)
  JOIN "user" u ON u.username = 'rpa_' || g.who
 WHERE p.instance_url = 'https://received-post-actions.invalid';

INSERT INTO federation_received_posts
  (peer_id, grant_activity_uri, object_uri, author_actor_uri, title, description, sensitivity,
   comments_enabled, published_at, updated_at, logical_digest)
SELECT g.peer_id, g.grant_activity_uri, g.object_uri, 'https://received-post-actions.invalid/users/owner',
       'Harbour at dawn', 'A post shared with one person (synthetic fixture).', 'public',
       TRUE, now() - interval '1 hour', now() - interval '1 hour', repeat('0', 64)
  FROM federation_inbound_grants g
  JOIN federation_peers p ON p.id = g.peer_id
 WHERE p.instance_url = 'https://received-post-actions.invalid';

INSERT INTO federation_received_post_comments
  (received_post_id, peer_id, activity_uri, grant_activity_uri, actor_uri, content, published_at, logical_digest)
SELECT rp.id, rp.peer_id, 'https://received-post-actions.invalid/activities/comment-owner-1', rp.grant_activity_uri,
       'https://received-post-actions.invalid/users/owner', 'A note from the owner (synthetic fixture).',
       now() - interval '30 minutes', repeat('0', 64)
  FROM federation_received_posts rp
 WHERE rp.grant_activity_uri = 'https://received-post-actions.invalid/activities/share-alice';

INSERT INTO federation_received_comment_associations (comment_id, received_post_id, grant_activity_uri, content)
SELECT c.id, c.received_post_id, c.grant_activity_uri, c.content
  FROM federation_received_post_comments c
 WHERE c.activity_uri = 'https://received-post-actions.invalid/activities/comment-owner-1';

COMMIT;
