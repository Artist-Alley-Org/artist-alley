-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00148_federation_sharing_policies.sql
--
-- #1791 (ADR 0111): sharing policies for an auto-sync peer, at the library
-- and team levels. A policy is evaluated on this instance only and makes and
-- withdraws ordinary per-object shares; nothing about it is sent anywhere.
--
-- federation_share_policies: one row per policy of one peer. Its level
-- (library, or team with one team), its attributes (scope, expiry and the
-- two byte grants, both off unless set), its creator, who is the grantor of
-- every share it makes for its whole life (ADR 0111 section 2), and who
-- edited and revoked it. suspended_reason is the condition the processor
-- last noticed (section 12); it is a record of the last notice, never read
-- to decide coverage, which is always computed from current state. The
-- team has no foreign key: a policy whose team no longer exists is
-- suspended, not deleted. The level CHECK admits 'library' and 'team' only;
-- #1792 adds 'rule' with its criteria.
--
-- federation_share_policy_exclusions: objects (asset or post) a policy never
-- covers (section 9). from_share_id names the policy-made share whose
-- revoke made it, when one did. object_id has no foreign key: an exclusion
-- of an object that is gone matches nothing.
--
-- federation_share_policy_links: the link set (section 1), one row per
-- (share, policy) a policy-made share was made or kept for. unlinked_at is
-- set when the policy stops being one the share is kept for while the share
-- row stays live; the rows of an ended share are kept as its history, which
-- is the per-policy share list (section 15).
--
-- federation_shares.policy_made: set at insert, never changed (a trigger
-- refuses an UPDATE of it), so a manual and a policy-made share are told
-- apart without a join. A policy-made share always names the peer as a
-- whole, carries empty notes and is of an asset or a post (sections 1, 3,
-- 7, 13).
--
-- federation_policy_work: the work ledger (section 14), UUID references and
-- cursors only, no values, no foreign keys, on 00145's pattern:
--
--   - 'asset' / 'post' rows: decide one object, for peer_id only or, without
--     it, for every peer with a live policy (cursor_id over peers);
--   - 'policy' rows: a full pass of policy_id, by stage ('linked': its live
--     shares, 'asset', 'post': the objects of its level), cursor_id within
--     the stage; not_before makes a row due work (a policy's expiry);
--   - 'peer' rows: a full pass of every live policy of peer_id.
--
-- cause is the share audit's cause (section 15) of what the row decides.
--
-- Producers, each in the transaction of the change. Each content producer
-- first checks, cheaply, that a live (not revoked, not expired) policy
-- exists, or one for the peer, and adds nothing otherwise, so an instance
-- with no policy writes no row. Every check takes the shared advisory lock
-- (17910, 0) first; creating a policy, the only change that makes a check
-- true, takes the exclusive form and queues its own full pass. So a check
-- either runs after a creation committed (and sees it) or holds it back
-- until the checking transaction committed (and the creation's pass, run
-- later, sees the checked write). Each check reads a snapshot taken after
-- its lock was granted (READ COMMITTED, volatile functions).
--
--   1. assets INSERT of a local asset; UPDATE of origin_server_id,
--      deleted_at, sensitivity, team_id, state_id or asset_type: the asset.
--   2. posts INSERT of a local post; UPDATE of origin_server_id, deleted_at,
--      visibility, state_id, team_id, cover_asset_id or
--      cover_thumbnail_asset_id: the post.
--   3. post_assets INSERT, DELETE, UPDATE of its keys: each affected post.
--   4. teams UPDATE of deleted_at, or DELETE: a full pass of each live
--      policy of that team.
--   5. federation_peers UPDATE of trust_tier, enabled, status, blocked or
--      capabilities, for a peer with a live policy: a full pass of the peer.
--      When the change alters which byte grants an aa:Share can tell the
--      peer (federation_policy_wire_bytes: aa:originalTransfer with
--      original-transfer-1, aa:accessTransfer with derived-transfer-1 in
--      effect), the pass also re-issues the policy-made shares carrying a
--      byte grant that were made before it (reissue_bytes; ADR 0111
--      section 12, "any other capability change").
--   6. federation_shares UPDATE that ends a peer-wide asset or post share (a
--      revoke or an expiry retirement), not made by the processor itself,
--      for a peer with a live policy: the object, for that peer.
--   7. federation_share_policies INSERT: a full pass, and due work at its
--      expiry; UPDATE of an attribute or its revoke: a full pass, and due
--      work at a changed expiry. The processor's own notice of a
--      suspension (suspended_reason) queues nothing.
--   8. federation_share_policy_exclusions INSERT, DELETE: the one object,
--      for the policy's peer.
--
-- The processor marks its own transactions (aa.policy_processor = 'on',
-- transaction-local), and producer 6 skips them: a change the processor
-- makes itself queues no policy work.
--
-- Lock order: the policy producers fire after the 00145 and 00100
-- producers of the same table and event (federation_policy_* sorts after
-- federation_fields_* and federation_metadata_*), and take (17910, 0) only
-- after the 00145 locks. The processor's per-object lock is (17911,
-- hashtext(peer:kind:object)), taken before any row it reads; the admin
-- revoke of a policy-made share and a direct exclusion take the same one.
--
-- federation.policies.admin is seeded into the capability catalogue only,
-- with no role grant (section 16): system.admin is a wildcard for it.
--
-- The functions run as the invoker; no role or privilege changes.

-- +goose Up

CREATE TABLE public.federation_share_policies (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid NOT NULL,
    level text NOT NULL,
    team_id uuid,
    scope text DEFAULT 'view'::text NOT NULL,
    expires_at timestamp with time zone,
    allow_original boolean DEFAULT false NOT NULL,
    allow_access_copies boolean DEFAULT false NOT NULL,
    created_by_user_ref bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_by_user_ref bigint,
    updated_at timestamp with time zone,
    revoked_by_user_ref bigint,
    revoked_at timestamp with time zone,
    suspended_reason text,
    CONSTRAINT federation_share_policies_pkey PRIMARY KEY (id),
    CONSTRAINT federation_share_policies_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_share_policies_level_check CHECK (level = ANY (ARRAY['library'::text, 'team'::text])),
    CONSTRAINT federation_share_policies_team_check CHECK ((level = 'team'::text) = (team_id IS NOT NULL)),
    CONSTRAINT federation_share_policies_scope_check CHECK (scope = ANY (ARRAY['view'::text, 'comment'::text, 'annotate'::text, 'remix'::text])),
    CONSTRAINT federation_share_policies_revoked_check CHECK ((revoked_at IS NULL) = (revoked_by_user_ref IS NULL)),
    CONSTRAINT federation_share_policies_updated_check CHECK ((updated_at IS NULL) = (updated_by_user_ref IS NULL)),
    CONSTRAINT federation_share_policies_suspended_reason_check CHECK (suspended_reason IS NULL
        OR suspended_reason = ANY (ARRAY['peer_not_auto_sync'::text, 'creator_lacks_authority'::text, 'team_unavailable'::text]))
);

CREATE INDEX federation_share_policies_peer_idx
    ON public.federation_share_policies USING btree (peer_id) WHERE (revoked_at IS NULL);

CREATE INDEX federation_share_policies_team_idx
    ON public.federation_share_policies USING btree (team_id) WHERE ((team_id IS NOT NULL) AND (revoked_at IS NULL));

COMMENT ON TABLE public.federation_share_policies IS 'Sharing policies (#1791, ADR 0111): one peer, a level (library, or team with team_id), the attributes every share it makes carries (scope, expiry, allow_original, allow_access_copies), and its creator, who is the grantor of those shares for the policy''s whole life. Evaluated on this instance only; never sent. suspended_reason records the last suspension the processor noticed; coverage is always computed from current state. team_id has no foreign key on purpose: a policy whose team is gone is suspended.';

CREATE TABLE public.federation_share_policy_exclusions (
    policy_id uuid NOT NULL,
    object_kind text NOT NULL,
    object_id uuid NOT NULL,
    created_by_user_ref bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    from_share_id uuid,
    CONSTRAINT federation_share_policy_exclusions_pkey PRIMARY KEY (policy_id, object_kind, object_id),
    CONSTRAINT federation_share_policy_exclusions_policy_id_fkey FOREIGN KEY (policy_id) REFERENCES public.federation_share_policies(id) ON DELETE CASCADE,
    CONSTRAINT federation_share_policy_exclusions_object_kind_check CHECK (object_kind = ANY (ARRAY['asset'::text, 'post'::text]))
);

COMMENT ON TABLE public.federation_share_policy_exclusions IS 'Objects a sharing policy never covers (#1791, ADR 0111 section 9). from_share_id is the policy-made share whose revoke made the exclusion, when one did. object_id has no foreign key on purpose: an exclusion of an object that is gone matches nothing.';

CREATE TABLE public.federation_share_policy_links (
    share_id uuid NOT NULL,
    policy_id uuid NOT NULL,
    linked_at timestamp with time zone DEFAULT now() NOT NULL,
    unlinked_at timestamp with time zone,
    CONSTRAINT federation_share_policy_links_pkey PRIMARY KEY (share_id, policy_id),
    CONSTRAINT federation_share_policy_links_share_id_fkey FOREIGN KEY (share_id) REFERENCES public.federation_shares(id) ON DELETE CASCADE,
    CONSTRAINT federation_share_policy_links_policy_id_fkey FOREIGN KEY (policy_id) REFERENCES public.federation_share_policies(id) ON DELETE CASCADE
);

CREATE INDEX federation_share_policy_links_policy_idx
    ON public.federation_share_policy_links USING btree (policy_id, share_id);

COMMENT ON TABLE public.federation_share_policy_links IS 'The link set of policy-made shares (#1791, ADR 0111 sections 1 and 4): which policies a share was made or kept for. unlinked_at is set when a policy stops being one a live share is kept for; the rows of an ended share stay as the per-policy share history.';

ALTER TABLE public.federation_shares ADD COLUMN policy_made boolean DEFAULT false NOT NULL;

ALTER TABLE public.federation_shares ADD CONSTRAINT federation_shares_policy_made_check
    CHECK (((NOT policy_made) OR ((target_user_url IS NULL) AND (notes = ''::text) AND (object_kind = ANY (ARRAY['asset'::text, 'post'::text])))));

COMMENT ON COLUMN public.federation_shares.policy_made IS 'True for a share a sharing policy made (#1791, ADR 0111 section 1). Set at insert and never changed (federation_shares_policy_made_fixed); the policies it was made for are in federation_share_policy_links. Nothing about it is sent: on the wire a policy-made share is an ordinary aa:Share from its grantor.';

-- +goose StatementBegin
CREATE FUNCTION public.federation_shares_policy_made_fixed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'federation_shares.policy_made is set at insert and never changed (#1791)'
        USING ERRCODE = 'check_violation';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_shares_policy_made_fixed
    BEFORE UPDATE OF policy_made ON public.federation_shares
    FOR EACH ROW
    WHEN (OLD.policy_made IS DISTINCT FROM NEW.policy_made)
    EXECUTE FUNCTION public.federation_shares_policy_made_fixed();

CREATE TABLE public.federation_policy_work (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    kind text NOT NULL,
    asset_id uuid,
    post_id uuid,
    policy_id uuid,
    peer_id uuid,
    stage text,
    cursor_id uuid,
    not_before timestamp with time zone,
    cause text NOT NULL,
    reissue_bytes boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT federation_policy_work_pkey PRIMARY KEY (id),
    CONSTRAINT federation_policy_work_reissue_bytes_check CHECK ((NOT reissue_bytes) OR (kind = ANY (ARRAY['policy'::text, 'peer'::text]))),
    CONSTRAINT federation_policy_work_kind_check CHECK (kind = ANY (ARRAY['asset'::text, 'post'::text, 'policy'::text, 'peer'::text])),
    CONSTRAINT federation_policy_work_stage_check CHECK (stage IS NULL OR stage = ANY (ARRAY['linked'::text, 'asset'::text, 'post'::text])),
    CONSTRAINT federation_policy_work_cause_check CHECK (cause = ANY (ARRAY['backfill'::text, 'object_changed'::text, 'policy_changed'::text,
        'peer_changed'::text, 'manual_share_ended'::text])),
    CONSTRAINT federation_policy_work_shape_check CHECK (
        (kind = 'asset' AND asset_id IS NOT NULL AND post_id IS NULL AND policy_id IS NULL AND stage IS NULL
            AND (peer_id IS NULL OR cursor_id IS NULL))
        OR (kind = 'post' AND post_id IS NOT NULL AND asset_id IS NULL AND policy_id IS NULL AND stage IS NULL
            AND (peer_id IS NULL OR cursor_id IS NULL))
        OR (kind = 'policy' AND policy_id IS NOT NULL AND peer_id IS NOT NULL AND asset_id IS NULL AND post_id IS NULL AND stage IS NOT NULL)
        OR (kind = 'peer' AND peer_id IS NOT NULL AND asset_id IS NULL AND post_id IS NULL AND policy_id IS NULL AND stage IS NULL))
);

CREATE INDEX federation_policy_work_oldest_idx
    ON public.federation_policy_work USING btree (created_at, id);

CREATE INDEX federation_policy_work_target_idx
    ON public.federation_policy_work USING btree (kind, asset_id, post_id, policy_id, peer_id);

COMMENT ON TABLE public.federation_policy_work IS 'Durable local work of the sharing policy processor (#1791, ADR 0111 section 14): ''asset'' and ''post'' rows (decide one object, for peer_id or every peer with a live policy), ''policy'' rows (a full pass of policy_id by stage, due at not_before when set) and ''peer'' rows (a full pass of every live policy of peer_id). UUID references and cursors only, no values. Deleted when its last page commits. No foreign keys, on purpose.';

-- The pacing check (ADR 0111 section 14) counts a peer's queued deliveries.
CREATE INDEX federation_outbox_queued_peer_idx
    ON public.federation_outbox USING btree (peer_id) WHERE (status = 'queued'::text);

-- +goose StatementBegin
CREATE FUNCTION public.federation_policy_live() RETURNS boolean
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_advisory_xact_lock_shared(17910, 0);
    RETURN EXISTS (SELECT 1 FROM public.federation_share_policies p
        WHERE p.revoked_at IS NULL AND (p.expires_at IS NULL OR p.expires_at > now()));
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION public.federation_policy_live_for_peer(peer uuid) RETURNS boolean
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_advisory_xact_lock_shared(17910, 0);
    RETURN EXISTS (SELECT 1 FROM public.federation_share_policies p
        WHERE p.peer_id = peer AND p.revoked_at IS NULL AND (p.expires_at IS NULL OR p.expires_at > now()));
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION public.federation_policy_asset_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF public.federation_policy_live() THEN
        INSERT INTO public.federation_policy_work (kind, asset_id, cause) VALUES ('asset', NEW.id, 'object_changed');
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_policy_asset_inserted
    AFTER INSERT ON public.assets
    FOR EACH ROW
    WHEN (NEW.origin_server_id IS NULL)
    EXECUTE FUNCTION public.federation_policy_asset_changed();

CREATE TRIGGER federation_policy_asset_updated
    AFTER UPDATE ON public.assets
    FOR EACH ROW
    WHEN ((OLD.origin_server_id IS NULL OR NEW.origin_server_id IS NULL)
          AND (OLD.origin_server_id IS DISTINCT FROM NEW.origin_server_id
               OR OLD.deleted_at IS DISTINCT FROM NEW.deleted_at
               OR OLD.sensitivity IS DISTINCT FROM NEW.sensitivity
               OR OLD.team_id IS DISTINCT FROM NEW.team_id
               OR OLD.state_id IS DISTINCT FROM NEW.state_id
               OR OLD.asset_type IS DISTINCT FROM NEW.asset_type))
    EXECUTE FUNCTION public.federation_policy_asset_changed();

-- +goose StatementBegin
CREATE FUNCTION public.federation_policy_post_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF public.federation_policy_live() THEN
        INSERT INTO public.federation_policy_work (kind, post_id, cause) VALUES ('post', NEW.id, 'object_changed');
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_policy_post_inserted
    AFTER INSERT ON public.posts
    FOR EACH ROW
    WHEN (NEW.origin_server_id IS NULL)
    EXECUTE FUNCTION public.federation_policy_post_changed();

CREATE TRIGGER federation_policy_post_updated
    AFTER UPDATE ON public.posts
    FOR EACH ROW
    WHEN ((OLD.origin_server_id IS NULL OR NEW.origin_server_id IS NULL)
          AND (OLD.origin_server_id IS DISTINCT FROM NEW.origin_server_id
               OR OLD.deleted_at IS DISTINCT FROM NEW.deleted_at
               OR OLD.visibility IS DISTINCT FROM NEW.visibility
               OR OLD.state_id IS DISTINCT FROM NEW.state_id
               OR OLD.team_id IS DISTINCT FROM NEW.team_id
               OR OLD.cover_asset_id IS DISTINCT FROM NEW.cover_asset_id
               OR OLD.cover_thumbnail_asset_id IS DISTINCT FROM NEW.cover_thumbnail_asset_id))
    EXECUTE FUNCTION public.federation_policy_post_changed();

-- +goose StatementBegin
CREATE FUNCTION public.federation_policy_post_assets_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.post_id = NEW.post_id AND OLD.asset_id = NEW.asset_id THEN
        RETURN NULL;
    END IF;
    IF NOT public.federation_policy_live() THEN
        RETURN NULL;
    END IF;
    IF TG_OP <> 'INSERT' THEN
        INSERT INTO public.federation_policy_work (kind, post_id, cause) VALUES ('post', OLD.post_id, 'object_changed');
    END IF;
    IF TG_OP <> 'DELETE' AND NOT (TG_OP = 'UPDATE' AND OLD.post_id = NEW.post_id) THEN
        INSERT INTO public.federation_policy_work (kind, post_id, cause) VALUES ('post', NEW.post_id, 'object_changed');
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_policy_post_assets_changed
    AFTER INSERT OR UPDATE OR DELETE ON public.post_assets
    FOR EACH ROW
    EXECUTE FUNCTION public.federation_policy_post_assets_changed();

-- +goose StatementBegin
CREATE FUNCTION public.federation_policy_team_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.deleted_at IS NOT DISTINCT FROM NEW.deleted_at THEN
        RETURN NULL;
    END IF;
    IF NOT public.federation_policy_live() THEN
        RETURN NULL;
    END IF;
    INSERT INTO public.federation_policy_work (kind, policy_id, peer_id, stage, cause)
    SELECT 'policy', p.id, p.peer_id, 'linked', 'policy_changed'
      FROM public.federation_share_policies p
     WHERE p.team_id = OLD.id AND p.revoked_at IS NULL AND (p.expires_at IS NULL OR p.expires_at > now());
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_policy_team_changed
    AFTER UPDATE OF deleted_at OR DELETE ON public.teams
    FOR EACH ROW
    EXECUTE FUNCTION public.federation_policy_team_changed();

-- +goose StatementBegin
CREATE FUNCTION public.federation_policy_wire_bytes(caps jsonb) RETURNS text
    LANGUAGE sql IMMUTABLE
    AS $$
    SELECT CASE WHEN jsonb_typeof(caps) = 'array' AND caps ? 'original-transfer-1' THEN 'o' ELSE '' END
        || CASE WHEN jsonb_typeof(caps) = 'array'
                 AND caps ?& ARRAY['archival-1', 'original-transfer-1', 'share-lifecycle-1', 'derived-transfer-1'] THEN 'd' ELSE '' END;
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION public.federation_policy_wire_bytes(jsonb) IS 'Which byte grants an aa:Share can tell a peer with these stored capabilities (#1791, ADR 0111 section 12): ''o'' when aa:originalTransfer travels (original-transfer-1), ''d'' when aa:accessTransfer does (derived-transfer-1 in effect, federation.DerivedTransferProfiles). A change of it re-issues the policy-made shares that carry a byte grant.';

-- +goose StatementBegin
CREATE FUNCTION public.federation_policy_peer_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF public.federation_policy_live_for_peer(NEW.id) THEN
        INSERT INTO public.federation_policy_work (kind, peer_id, cause, reissue_bytes)
        VALUES ('peer', NEW.id, 'peer_changed',
                public.federation_policy_wire_bytes(OLD.capabilities) IS DISTINCT FROM public.federation_policy_wire_bytes(NEW.capabilities));
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_policy_peer_changed
    AFTER UPDATE ON public.federation_peers
    FOR EACH ROW
    WHEN (OLD.trust_tier IS DISTINCT FROM NEW.trust_tier
          OR OLD.enabled IS DISTINCT FROM NEW.enabled
          OR OLD.status IS DISTINCT FROM NEW.status
          OR OLD.blocked IS DISTINCT FROM NEW.blocked
          OR OLD.capabilities IS DISTINCT FROM NEW.capabilities)
    EXECUTE FUNCTION public.federation_policy_peer_changed();

-- +goose StatementBegin
CREATE FUNCTION public.federation_policy_share_ended() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF current_setting('aa.policy_processor', true) IS NOT DISTINCT FROM 'on' THEN
        RETURN NULL;
    END IF;
    IF NOT public.federation_policy_live_for_peer(NEW.peer_id) THEN
        RETURN NULL;
    END IF;
    IF NEW.object_kind = 'asset' THEN
        INSERT INTO public.federation_policy_work (kind, asset_id, peer_id, cause)
        VALUES ('asset', NEW.object_id, NEW.peer_id, CASE WHEN NEW.policy_made THEN 'object_changed' ELSE 'manual_share_ended' END);
    ELSE
        INSERT INTO public.federation_policy_work (kind, post_id, peer_id, cause)
        VALUES ('post', NEW.object_id, NEW.peer_id, CASE WHEN NEW.policy_made THEN 'object_changed' ELSE 'manual_share_ended' END);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_policy_share_ended
    AFTER UPDATE OF revoked_at ON public.federation_shares
    FOR EACH ROW
    WHEN (OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL AND NEW.target_user_url IS NULL
          AND NEW.object_kind = ANY (ARRAY['asset'::text, 'post'::text]))
    EXECUTE FUNCTION public.federation_policy_share_ended();

-- +goose StatementBegin
CREATE FUNCTION public.federation_policy_policy_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM pg_advisory_xact_lock(17910, 0);
    END IF;
    INSERT INTO public.federation_policy_work (kind, policy_id, peer_id, stage, cause)
    VALUES ('policy', NEW.id, NEW.peer_id, 'linked', CASE WHEN TG_OP = 'INSERT' THEN 'backfill' ELSE 'policy_changed' END);
    IF NEW.expires_at IS NOT NULL AND NEW.revoked_at IS NULL
       AND (TG_OP = 'INSERT' OR OLD.expires_at IS DISTINCT FROM NEW.expires_at) THEN
        INSERT INTO public.federation_policy_work (kind, policy_id, peer_id, stage, not_before, cause)
        VALUES ('policy', NEW.id, NEW.peer_id, 'linked', NEW.expires_at, 'policy_changed');
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_policy_policy_inserted
    AFTER INSERT ON public.federation_share_policies
    FOR EACH ROW
    EXECUTE FUNCTION public.federation_policy_policy_changed();

CREATE TRIGGER federation_policy_policy_updated
    AFTER UPDATE ON public.federation_share_policies
    FOR EACH ROW
    WHEN (OLD.scope IS DISTINCT FROM NEW.scope
          OR OLD.expires_at IS DISTINCT FROM NEW.expires_at
          OR OLD.allow_original IS DISTINCT FROM NEW.allow_original
          OR OLD.allow_access_copies IS DISTINCT FROM NEW.allow_access_copies
          OR OLD.revoked_at IS DISTINCT FROM NEW.revoked_at)
    EXECUTE FUNCTION public.federation_policy_policy_changed();

-- +goose StatementBegin
CREATE FUNCTION public.federation_policy_exclusion_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    ex record;
BEGIN
    IF TG_OP = 'DELETE' THEN
        ex := OLD;
    ELSE
        ex := NEW;
    END IF;
    IF ex.object_kind = 'asset' THEN
        INSERT INTO public.federation_policy_work (kind, asset_id, peer_id, cause)
        SELECT 'asset', ex.object_id, p.peer_id, 'policy_changed' FROM public.federation_share_policies p WHERE p.id = ex.policy_id;
    ELSE
        INSERT INTO public.federation_policy_work (kind, post_id, peer_id, cause)
        SELECT 'post', ex.object_id, p.peer_id, 'policy_changed' FROM public.federation_share_policies p WHERE p.id = ex.policy_id;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_policy_exclusion_changed
    AFTER INSERT OR DELETE ON public.federation_share_policy_exclusions
    FOR EACH ROW
    EXECUTE FUNCTION public.federation_policy_exclusion_changed();

-- +goose StatementBegin
INSERT INTO public.capabilities (code, description) VALUES
    ('federation.policies.admin',
     'Create, edit and revoke federation sharing policies, and manage their exclusions (#1791)')
ON CONFLICT (code) DO NOTHING;
-- +goose StatementEnd

-- +goose Down

-- Down refuses while any policy, policy-made share or policy work exists,
-- rather than discard what committed changes require or leave shares whose
-- origin can no longer be told: the ACCESS EXCLUSIVE locks are taken before
-- the check and held through the drop.
LOCK TABLE public.federation_policy_work, public.federation_share_policies, public.federation_shares IN ACCESS EXCLUSIVE MODE;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.federation_policy_work)
       OR EXISTS (SELECT 1 FROM public.federation_share_policies)
       OR EXISTS (SELECT 1 FROM public.federation_shares WHERE policy_made) THEN
        RAISE EXCEPTION '00148 down: sharing policies, policy-made shares or policy work exist; Down would discard them (#1791)'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END;
$$;
-- +goose StatementEnd

DELETE FROM public.capabilities WHERE code = 'federation.policies.admin';

DROP TRIGGER IF EXISTS federation_policy_exclusion_changed ON public.federation_share_policy_exclusions;
DROP TRIGGER IF EXISTS federation_policy_policy_updated ON public.federation_share_policies;
DROP TRIGGER IF EXISTS federation_policy_policy_inserted ON public.federation_share_policies;
DROP TRIGGER IF EXISTS federation_policy_share_ended ON public.federation_shares;
DROP TRIGGER IF EXISTS federation_policy_peer_changed ON public.federation_peers;
DROP TRIGGER IF EXISTS federation_policy_team_changed ON public.teams;
DROP TRIGGER IF EXISTS federation_policy_post_assets_changed ON public.post_assets;
DROP TRIGGER IF EXISTS federation_policy_post_updated ON public.posts;
DROP TRIGGER IF EXISTS federation_policy_post_inserted ON public.posts;
DROP TRIGGER IF EXISTS federation_policy_asset_updated ON public.assets;
DROP TRIGGER IF EXISTS federation_policy_asset_inserted ON public.assets;
DROP TRIGGER IF EXISTS federation_shares_policy_made_fixed ON public.federation_shares;
DROP FUNCTION IF EXISTS public.federation_policy_exclusion_changed();
DROP FUNCTION IF EXISTS public.federation_policy_policy_changed();
DROP FUNCTION IF EXISTS public.federation_policy_share_ended();
DROP FUNCTION IF EXISTS public.federation_policy_peer_changed();
DROP FUNCTION IF EXISTS public.federation_policy_team_changed();
DROP FUNCTION IF EXISTS public.federation_policy_post_assets_changed();
DROP FUNCTION IF EXISTS public.federation_policy_post_changed();
DROP FUNCTION IF EXISTS public.federation_policy_asset_changed();
DROP FUNCTION IF EXISTS public.federation_policy_wire_bytes(jsonb);
DROP FUNCTION IF EXISTS public.federation_policy_live_for_peer(uuid);
DROP FUNCTION IF EXISTS public.federation_policy_live();
DROP FUNCTION IF EXISTS public.federation_shares_policy_made_fixed();
DROP INDEX IF EXISTS public.federation_outbox_queued_peer_idx;
DROP TABLE IF EXISTS public.federation_policy_work;
DROP TABLE IF EXISTS public.federation_share_policy_links;
DROP TABLE IF EXISTS public.federation_share_policy_exclusions;
DROP TABLE IF EXISTS public.federation_share_policies;
ALTER TABLE public.federation_shares DROP CONSTRAINT IF EXISTS federation_shares_policy_made_check;
ALTER TABLE public.federation_shares DROP COLUMN IF EXISTS policy_made;
