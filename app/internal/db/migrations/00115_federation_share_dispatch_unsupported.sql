-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00115_federation_share_dispatch_unsupported.sql
--
-- #1583: the observed "unsupported" outcome of a grant's aa:Share. The outbox
-- dispatcher addresses an aa:Share by its share row, to that share's peer and
-- recipient only. When that peer's stored intersection lacks
-- share-lifecycle-1, the dispatcher queues nothing and acknowledges the
-- activity's dispatch work: the activity is never sent. Until now that
-- decision was kept only in the best-effort federation.emission.skipped audit
-- entry, so the admin share list could only call it "unknown".
--
-- One row records that terminal decision for one aa:Share activity: the
-- exact peer and recipient (NULL = the peer as a whole) it was addressed to.
-- The dispatcher writes it in the same transaction that acknowledges the
-- activity's dispatch work, and only when the activity is the granted
-- activity of the share it names with that peer and recipient. A rolled-back
-- batch leaves neither, so the retry decides again. The primary key makes a
-- retry or a concurrent dispatcher a no-op.
--
-- The row lives as long as the activity it describes and the peer it names
-- (ON DELETE CASCADE on both). A grant dispatched before this migration has
-- no row and stays "unknown": nothing is backfilled or inferred from current
-- peer state. An outbox row for the same activity, peer and recipient, or
-- pending dispatch work, always takes precedence on the share list.
--
-- Additive: no existing table, row or behaviour changes. Down drops the
-- table; the share list then reports those grants as "unknown" again.

-- +goose Up
CREATE TABLE public.federation_share_dispatch_unsupported (
    activity_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    target_user_url text,
    reason text NOT NULL,
    observed_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_share_dispatch_unsupported_pkey PRIMARY KEY (activity_id),
    CONSTRAINT federation_share_dispatch_unsupported_activity_id_fkey FOREIGN KEY (activity_id) REFERENCES public.activities(id) ON DELETE CASCADE,
    CONSTRAINT federation_share_dispatch_unsupported_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_share_dispatch_unsupported_reason_check CHECK ((reason = 'profile_not_negotiated'::text)),
    CONSTRAINT federation_share_dispatch_unsupported_target_check CHECK (((target_user_url IS NULL) OR (target_user_url <> ''::text)))
);

CREATE INDEX federation_share_dispatch_unsupported_peer_idx ON public.federation_share_dispatch_unsupported USING btree (peer_id);

COMMENT ON TABLE public.federation_share_dispatch_unsupported IS 'Observed terminal dispatch outcome of a grant''s aa:Share (#1583): the dispatcher did not queue it because the exact addressed peer had not negotiated share-lifecycle-1. One row per aa:Share activity, with the peer and recipient (NULL = the peer as a whole) it was addressed to, written in the transaction that acknowledges the activity''s dispatch work. Lives as long as the activity and the peer. No row means no such observation (grants dispatched before 00115 included), never inferred from current peer state.';

-- +goose Down
DROP TABLE public.federation_share_dispatch_unsupported;
