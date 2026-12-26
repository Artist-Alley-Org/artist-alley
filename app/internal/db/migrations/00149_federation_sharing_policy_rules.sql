-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00149_federation_sharing_policy_rules.sql
--
-- #1792 (ADR 0111 sections 8, 12, 14 and 17): sharing policy rules. Adds
-- the 'rule' level to federation_share_policies, the criteria a rule
-- includes by and any policy excludes by, the suspension reason for a
-- criterion whose field or state no longer exists, and the ledger
-- producers the criteria need.
--
-- federation_share_policy_criteria: one row per criterion of one policy.
-- mode is 'include' (a rule policy only; two or more are ANDed) or
-- 'exclude' (any level; any one that matches excludes). kind is
-- 'field_value' (one asset custom field and a set of values, ORed) or
-- 'workflow_state' (a set of asset workflow states, ORed). value_column is
-- the asset_field_value column the criterion compares, fixed from the
-- field's type when the criterion is written (a field's type is never
-- changed), and exactly the matching typed array holds the values:
-- value_texts for value_text (text, longtext, rich_text, select, tree)
-- and for value_options (multi_select, where any stored option matching
-- any value counts), value_nums for value_num (number, boolean as 0 or
-- 1), value_dates for value_date (date, datetime), value_refs for
-- value_ref (reference). Comparison is exact on the typed stored value.
-- field_id and state_ids have no foreign key on purpose: a criterion
-- whose field or state is deleted suspends its policy (section 8) rather
-- than vanishing, which would widen the share. The criteria are local:
-- never sent, never in an aa:Share.
--
-- Producers, each in the transaction of the change (00148's header items
-- 1 to 8 are unchanged):
--
--   9.  asset_field_value INSERT, UPDATE, DELETE of a field some live
--       policy's criterion names: the asset. The cheap check takes the
--       shared advisory locks (17910, 0) and then (17910, hashtext(field))
--       first.
--   10. federation_share_policy_criteria INSERT, DELETE: a full pass of the
--       policy. An INSERT, the only change that makes check 9 true, first
--       takes the exclusive (17910, hashtext(field)) of its field, and the
--       exclusive (17910, hashtext(state)) of each of its states (check
--       11). So a value write either commits before the criterion (and the
--       criterion's pass, run after it, sees the write) or runs its check
--       after it and queues the asset.
--   11. field_definition DELETE, or workflow_states DELETE, of a field or a
--       state a live policy's criterion names: a full pass of each such
--       policy, which the processor then finds suspended
--       (criterion_reference_missing). The check takes the shared
--       (17910, 0) and (17910, hashtext(id)) first.
--
-- Lock order, after 00148: the policy producers on asset_field_value are
-- named federation_policy_*, so they fire after federation_fields_* and
-- federation_metadata_* (00145, 00100) on the same table and event, and
-- take (17910, 0) before (17910, field). A criterion INSERT inside a
-- policy creation takes them in the same order: the policy INSERT's
-- exclusive (17910, 0), then the field's.
--
-- The functions run as the invoker; no role or privilege changes.

-- +goose Up

ALTER TABLE public.federation_share_policies DROP CONSTRAINT federation_share_policies_level_check;
ALTER TABLE public.federation_share_policies ADD CONSTRAINT federation_share_policies_level_check
    CHECK (level = ANY (ARRAY['library'::text, 'team'::text, 'rule'::text]));

ALTER TABLE public.federation_share_policies DROP CONSTRAINT federation_share_policies_suspended_reason_check;
ALTER TABLE public.federation_share_policies ADD CONSTRAINT federation_share_policies_suspended_reason_check
    CHECK (suspended_reason IS NULL
        OR suspended_reason = ANY (ARRAY['peer_not_auto_sync'::text, 'creator_lacks_authority'::text, 'team_unavailable'::text,
                                         'criterion_reference_missing'::text]));

COMMENT ON TABLE public.federation_share_policies IS 'Sharing policies (#1791, #1792, ADR 0111): one peer, a level (library; team with team_id; or rule, with its include criteria in federation_share_policy_criteria), the attributes every share it makes carries (scope, expiry, allow_original, allow_access_copies), and its creator, who is the grantor of those shares for the policy''s whole life. Evaluated on this instance only; never sent. suspended_reason records the last suspension the processor noticed; coverage is always computed from current state. team_id has no foreign key on purpose: a policy whose team is gone is suspended.';

CREATE TABLE public.federation_share_policy_criteria (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    policy_id uuid NOT NULL,
    mode text NOT NULL,
    kind text NOT NULL,
    "position" integer NOT NULL,
    field_id uuid,
    value_column text,
    value_texts text[],
    value_nums double precision[],
    value_dates timestamp with time zone[],
    value_refs uuid[],
    state_ids uuid[],
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_share_policy_criteria_pkey PRIMARY KEY (id),
    CONSTRAINT federation_share_policy_criteria_policy_id_fkey FOREIGN KEY (policy_id) REFERENCES public.federation_share_policies(id) ON DELETE CASCADE,
    CONSTRAINT federation_share_policy_criteria_position_key UNIQUE (policy_id, mode, "position"),
    CONSTRAINT federation_share_policy_criteria_mode_check CHECK (mode = ANY (ARRAY['include'::text, 'exclude'::text])),
    CONSTRAINT federation_share_policy_criteria_kind_check CHECK (kind = ANY (ARRAY['field_value'::text, 'workflow_state'::text])),
    CONSTRAINT federation_share_policy_criteria_shape_check CHECK (COALESCE(
        (kind = 'field_value' AND field_id IS NOT NULL AND state_ids IS NULL
            AND ((value_column = ANY (ARRAY['value_text'::text, 'value_options'::text])
                    AND cardinality(value_texts) > 0 AND value_nums IS NULL AND value_dates IS NULL AND value_refs IS NULL)
                 OR (value_column = 'value_num' AND cardinality(value_nums) > 0
                    AND value_texts IS NULL AND value_dates IS NULL AND value_refs IS NULL)
                 OR (value_column = 'value_date' AND cardinality(value_dates) > 0
                    AND value_texts IS NULL AND value_nums IS NULL AND value_refs IS NULL)
                 OR (value_column = 'value_ref' AND cardinality(value_refs) > 0
                    AND value_texts IS NULL AND value_nums IS NULL AND value_dates IS NULL)))
        OR (kind = 'workflow_state' AND field_id IS NULL AND value_column IS NULL AND cardinality(state_ids) > 0
            AND value_texts IS NULL AND value_nums IS NULL AND value_dates IS NULL AND value_refs IS NULL), FALSE))
);

CREATE INDEX federation_share_policy_criteria_field_idx
    ON public.federation_share_policy_criteria USING btree (field_id) WHERE (field_id IS NOT NULL);

CREATE INDEX federation_share_policy_criteria_states_idx
    ON public.federation_share_policy_criteria USING gin (state_ids) WHERE (state_ids IS NOT NULL);

COMMENT ON TABLE public.federation_share_policy_criteria IS 'The criteria of a sharing policy (#1792, ADR 0111 section 8): includes (rule level only, ANDed) and excludes (any level, ORed), each a field value set or a workflow state set, its values ORed. value_column is the asset_field_value column compared, fixed from the field type at write; only its typed array is set. field_id and state_ids have no foreign key on purpose: a criterion whose field or state is deleted suspends its policy (criterion_reference_missing) instead of vanishing and widening the share. Local only; never sent.';

-- +goose StatementBegin
CREATE FUNCTION public.federation_policy_field_named(f uuid) RETURNS boolean
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_advisory_xact_lock_shared(17910, 0);
    PERFORM pg_advisory_xact_lock_shared(17910, hashtext(f::text));
    RETURN EXISTS (SELECT 1 FROM public.federation_share_policy_criteria c
        JOIN public.federation_share_policies p ON p.id = c.policy_id
        WHERE c.field_id = f AND p.revoked_at IS NULL AND (p.expires_at IS NULL OR p.expires_at > now()));
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION public.federation_policy_value_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.asset_id = NEW.asset_id AND OLD.field_id = NEW.field_id
       AND OLD.value_text IS NOT DISTINCT FROM NEW.value_text AND OLD.value_num IS NOT DISTINCT FROM NEW.value_num
       AND OLD.value_date IS NOT DISTINCT FROM NEW.value_date AND OLD.value_options IS NOT DISTINCT FROM NEW.value_options
       AND OLD.value_ref IS NOT DISTINCT FROM NEW.value_ref THEN
        RETURN NULL;
    END IF;
    IF TG_OP <> 'INSERT' AND public.federation_policy_field_named(OLD.field_id) THEN
        INSERT INTO public.federation_policy_work (kind, asset_id, cause) VALUES ('asset', OLD.asset_id, 'object_changed');
    END IF;
    IF TG_OP <> 'DELETE' AND NOT (TG_OP = 'UPDATE' AND OLD.asset_id = NEW.asset_id AND OLD.field_id = NEW.field_id)
       AND public.federation_policy_field_named(NEW.field_id) THEN
        INSERT INTO public.federation_policy_work (kind, asset_id, cause) VALUES ('asset', NEW.asset_id, 'object_changed');
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_policy_value_changed
    AFTER INSERT OR UPDATE OR DELETE ON public.asset_field_value
    FOR EACH ROW
    EXECUTE FUNCTION public.federation_policy_value_changed();

-- +goose StatementBegin
CREATE FUNCTION public.federation_policy_criterion_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    c record;
    s uuid;
BEGIN
    IF TG_OP = 'DELETE' THEN
        c := OLD;
    ELSE
        c := NEW;
        IF c.field_id IS NOT NULL THEN
            PERFORM pg_advisory_xact_lock(17910, hashtext(c.field_id::text));
        END IF;
        IF c.state_ids IS NOT NULL THEN
            FOR s IN SELECT DISTINCT u FROM unnest(c.state_ids) AS u ORDER BY u LOOP
                PERFORM pg_advisory_xact_lock(17910, hashtext(s::text));
            END LOOP;
        END IF;
    END IF;
    INSERT INTO public.federation_policy_work (kind, policy_id, peer_id, stage, cause)
    SELECT 'policy', p.id, p.peer_id, 'linked', 'policy_changed'
      FROM public.federation_share_policies p WHERE p.id = c.policy_id;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_policy_criterion_changed
    AFTER INSERT OR DELETE ON public.federation_share_policy_criteria
    FOR EACH ROW
    EXECUTE FUNCTION public.federation_policy_criterion_changed();

-- +goose StatementBegin
CREATE FUNCTION public.federation_policy_reference_deleted() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_advisory_xact_lock_shared(17910, 0);
    PERFORM pg_advisory_xact_lock_shared(17910, hashtext(OLD.id::text));
    INSERT INTO public.federation_policy_work (kind, policy_id, peer_id, stage, cause)
    SELECT 'policy', p.id, p.peer_id, 'linked', 'policy_changed'
      FROM public.federation_share_policies p
     WHERE p.revoked_at IS NULL AND (p.expires_at IS NULL OR p.expires_at > now())
       AND EXISTS (SELECT 1 FROM public.federation_share_policy_criteria c
                    WHERE c.policy_id = p.id
                      AND CASE WHEN TG_TABLE_NAME = 'field_definition' THEN c.field_id = OLD.id
                               ELSE c.state_ids @> ARRAY[OLD.id] END)
     ORDER BY p.id;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_policy_field_deleted
    AFTER DELETE ON public.field_definition
    FOR EACH ROW
    EXECUTE FUNCTION public.federation_policy_reference_deleted();

CREATE TRIGGER federation_policy_state_deleted
    AFTER DELETE ON public.workflow_states
    FOR EACH ROW
    EXECUTE FUNCTION public.federation_policy_reference_deleted();

-- +goose Down

-- Down refuses while any rule policy or criterion exists, or a policy
-- records the new suspension reason, rather than discard what a policy
-- covers by or leave a rule the 00148 schema cannot hold: the ACCESS
-- EXCLUSIVE locks are taken before the check and held through the drop.
LOCK TABLE public.federation_share_policy_criteria, public.federation_share_policies IN ACCESS EXCLUSIVE MODE;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.federation_share_policy_criteria)
       OR EXISTS (SELECT 1 FROM public.federation_share_policies
                   WHERE level = 'rule' OR suspended_reason = 'criterion_reference_missing') THEN
        RAISE EXCEPTION '00149 down: sharing policy rules or criteria exist; Down would discard them (#1792)'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP TRIGGER IF EXISTS federation_policy_state_deleted ON public.workflow_states;
DROP TRIGGER IF EXISTS federation_policy_field_deleted ON public.field_definition;
DROP TRIGGER IF EXISTS federation_policy_criterion_changed ON public.federation_share_policy_criteria;
DROP TRIGGER IF EXISTS federation_policy_value_changed ON public.asset_field_value;
DROP FUNCTION IF EXISTS public.federation_policy_reference_deleted();
DROP FUNCTION IF EXISTS public.federation_policy_criterion_changed();
DROP FUNCTION IF EXISTS public.federation_policy_value_changed();
DROP FUNCTION IF EXISTS public.federation_policy_field_named(uuid);
DROP TABLE IF EXISTS public.federation_share_policy_criteria;

COMMENT ON TABLE public.federation_share_policies IS 'Sharing policies (#1791, ADR 0111): one peer, a level (library, or team with team_id), the attributes every share it makes carries (scope, expiry, allow_original, allow_access_copies), and its creator, who is the grantor of those shares for the policy''s whole life. Evaluated on this instance only; never sent. suspended_reason records the last suspension the processor noticed; coverage is always computed from current state. team_id has no foreign key on purpose: a policy whose team is gone is suspended.';

ALTER TABLE public.federation_share_policies DROP CONSTRAINT federation_share_policies_suspended_reason_check;
ALTER TABLE public.federation_share_policies ADD CONSTRAINT federation_share_policies_suspended_reason_check
    CHECK (suspended_reason IS NULL
        OR suspended_reason = ANY (ARRAY['peer_not_auto_sync'::text, 'creator_lacks_authority'::text, 'team_unavailable'::text]));

ALTER TABLE public.federation_share_policies DROP CONSTRAINT federation_share_policies_level_check;
ALTER TABLE public.federation_share_policies ADD CONSTRAINT federation_share_policies_level_check
    CHECK (level = ANY (ARRAY['library'::text, 'team'::text]));
