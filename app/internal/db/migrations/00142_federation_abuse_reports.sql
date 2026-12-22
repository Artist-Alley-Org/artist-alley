-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00142_federation_abuse_reports.sql
--
-- #73: local abuse reports about material received from a peer. A signed-in
-- user of this instance who can read a received post or a received asset
-- reports it here, for this instance's administrators. A report stays on
-- this instance: it is never sent to the peer, never changes a policy by
-- itself and never notifies anyone outside the instance.
--
-- federation_abuse_reports: one row per report.
--
--   - reporter_user_ref: the local user who reported. A report is the
--     reporter's own record, like their Likes: it is removed with the
--     account (ON DELETE CASCADE).
--   - target_kind, target_id: the local received record reported
--     (federation_received_posts or federation_received_assets), by its
--     local id only. No content is copied. There is deliberately no foreign
--     key: the report outlives a later withdrawal, supersession or end of
--     access of the record.
--   - peer_id: the peer the record came from, derived from the record at
--     the time of the report. No foreign key either, for the same reason.
--   - category: a closed list. note: the reporter's optional plain-text
--     explanation, trimmed, 1 to 1000 characters, or NULL. It is shown only
--     in the administrators' queue.
--   - state: open, then exactly one terminal decision, resolved or
--     dismissed, with when and by whom (decided_by_user_ref is SET NULL
--     when that administrator's account is removed).
--
-- At most one open report per reporter and record
-- (federation_abuse_reports_open_key): a repeat while it is open is the
-- same report.
--
-- Down drops the table and its indexes.

-- +goose Up

CREATE TABLE public.federation_abuse_reports (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    reporter_user_ref bigint NOT NULL,
    target_kind text NOT NULL,
    target_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    category text NOT NULL,
    note text,
    state text DEFAULT 'open'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    decided_at timestamp with time zone,
    decided_by_user_ref bigint,
    CONSTRAINT federation_abuse_reports_pkey PRIMARY KEY (id),
    CONSTRAINT federation_abuse_reports_reporter_user_ref_fkey FOREIGN KEY (reporter_user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE,
    CONSTRAINT federation_abuse_reports_decided_by_user_ref_fkey FOREIGN KEY (decided_by_user_ref) REFERENCES public."user"(ref) ON DELETE SET NULL,
    CONSTRAINT federation_abuse_reports_target_kind_check CHECK ((target_kind = ANY (ARRAY['received_post'::text, 'received_asset'::text]))),
    CONSTRAINT federation_abuse_reports_category_check CHECK ((category = ANY (ARRAY['spam'::text, 'harassment'::text, 'unsafe_content'::text, 'rights_violation'::text, 'other'::text]))),
    CONSTRAINT federation_abuse_reports_note_check CHECK (((note IS NULL) OR ((char_length(note) >= 1) AND (char_length(note) <= 1000)))),
    CONSTRAINT federation_abuse_reports_state_check CHECK ((state = ANY (ARRAY['open'::text, 'resolved'::text, 'dismissed'::text]))),
    CONSTRAINT federation_abuse_reports_decision_check CHECK (((state = 'open'::text) = (decided_at IS NULL)))
);

CREATE UNIQUE INDEX federation_abuse_reports_open_key ON public.federation_abuse_reports USING btree (reporter_user_ref, target_kind, target_id) WHERE (state = 'open'::text);

CREATE INDEX federation_abuse_reports_queue_idx ON public.federation_abuse_reports USING btree (state, created_at DESC, id DESC);

COMMENT ON TABLE public.federation_abuse_reports IS '#73: local abuse reports by this instance''s users about received posts and assets, for this instance''s administrators only. Never sent to the peer. The target is the local received record by id (no content copied, no foreign key so the report outlives the record); the peer is derived from the record when reported. At most one open report per reporter and record. Removed with the reporter''s account.';

-- +goose Down

DROP TABLE IF EXISTS public.federation_abuse_reports;
