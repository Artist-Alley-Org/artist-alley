# Roadmap

Artist Alley is growing from a place to keep and review studio art into a place where teams can work through a review together, even across studios. This page shows the direction. It is not a delivery calendar: the order and scope may change as people use the app.

## What works today

You can upload and organize artwork, make posts and collections, browse and search what you are allowed to see, and leave threaded comments where the work lives. Drafts, scheduled posts, studio-defined metadata, and bulk metadata edits help teams keep that work legible. The viewer handles images, video, audio, documents, sprite sheets, and 3D models. Operators can run their own instance and choose local or S3-compatible storage.

In [v0.12.0](https://github.com/Artist-Alley-Org/artist-alley/releases/tag/v0.12.0), two Artist Alley studios can work together through ArchivePub. Pairing still shares nothing by itself: a studio decides what to share and with whom, and can take it back.

A partner studio receives:

- shared assets intact, with their versions, checksums and formats;
- four descriptive fields: title, description, rights URI and required statement;
- the origin's record of each transfer;
- custom field values, once the receiving administrator has approved how each field maps;
- the origin's own fixity checks, which are kept apart from the receiving studio's checks.

Likes and comments work in both directions. Notes drawn on a shared image apply to the same asset version and canvas at the partner studio. Operators can pause, block, mute or filter what arrives. Anything a partner studio can't apply is reported back rather than silently dropped.

Both studios need v0.12.0 for these features, and a pairing between two different releases is supported only where a release says so. An optional [official directory](https://directory.artist-alley.org/) lists only instances whose operators choose to be listed; a listing helps studios find each other, but it isn't pairing and it isn't trust. Review is asynchronous today; shared live sessions and frame-scoped feedback are planned.

[v0.12.1](https://github.com/Artist-Alley-Org/artist-alley/releases/tag/v0.12.1) adds sharing policies. For a peer an administrator has set to the auto-sync tier, one policy can share the whole library, one team's work, or the assets that match a rule by custom field value or workflow state, and keeps those shares current as the library changes. Nothing is shared by default, and a policy never shares restricted or embargoed work. A v0.12.0 peer receives policy-made shares as ordinary shares and needs no upgrade.

For the story of a release, use the [release notes](https://github.com/Artist-Alley-Org/artist-alley/releases); this roadmap does not repeat the full version history.

## Up next

### Asset viewer, playback, and UI polish

The next feature release, [v0.13.0](https://github.com/Artist-Alley-Org/artist-alley/milestone/69), improves the existing asset viewer, media controls, menus, keyboard focus, and document reading. Optional live review, a collaborative canvas, and frame annotations are tracked separately in [Viewer plugins](https://github.com/Artist-Alley-Org/artist-alley/milestone/82), building on the [plugin platform planned for v0.18.0](https://github.com/Artist-Alley-Org/artist-alley/milestone/58).

### Optional update notice and install count

Two optional pieces are planned for [v0.23.0](https://github.com/Artist-Alley-Org/artist-alley/milestone/63). An optional update notice ([#1518](https://github.com/Artist-Alley-Org/artist-alley/issues/1518)) tells operators when a newer release is out, and a separate optional install count ([#1519](https://github.com/Artist-Alley-Org/artist-alley/issues/1519)) adds an instance to public totals. They are two distinct settings, and a fresh install sends neither request until an operator turns one on. Groundwork for the update notice is already in the app and stays off unless an operator turns it on.

## Ongoing work

Named milestones such as [3D assets and animation](https://github.com/Artist-Alley-Org/artist-alley/milestone/83), [Storage and maintenance jobs](https://github.com/Artist-Alley-Org/artist-alley/milestone/88), and Viewer plugins group related work without assigning it all to one release. Their tasks can become candidates for a release individually.

### Shared media processing (v1 candidate)

The planned [shared-compute epic #1860](https://github.com/Artist-Alley-Org/artist-alley/issues/1860) belongs to Storage and maintenance jobs. Operators would be able to send expensive video and 3D processing to a dedicated compute server, or let explicitly approved federation peers offer spare capacity through the same worker protocol.

Quick preview images, basic file information, collections, permissions, and normal application operations stay local and get priority. Heavy media processing finishes asynchronously, with the UI distinguishing a preview image from fully processed media. Peer identity would reuse federation authentication, with separate compute permissions for the jobs and inputs a helper may receive; pairing alone grants no compute access. Helpers prioritize their own urgent work and accept remote jobs only within their configured resource limits.

**Eligible for v1; the earlier render-farm deferral does not govern this work.** This is a release candidate feature, not a promise that every delivery slice must block v1. Dedicated workers and peer helpers are designed together and can ship in separate slices. The work does not wait for an external render-farm adapter or unrelated federation phase-2 features.

## Further out

The longer path includes articles, safer ways to share work outside a studio, community and moderation tools, stronger privacy and audit controls, optional creative tools, and easier ways to install and run the app. Later federation work, such as live sessions across studios and discovery by the wider fediverse, will connect more independent libraries without making one studio give up control of its own.

These are themes, not a promise that every item lands in one release. The [open milestones](https://github.com/Artist-Alley-Org/artist-alley/milestones) and [issue tracker](https://github.com/Artist-Alley-Org/artist-alley/issues) hold the current work. Older, phase-numbered [planning notes](roadmap-planning-notes.md) are kept for contributors who need the design trail; they may not describe today's priorities.

## Boundaries

Artist Alley is for studio art review and archiving. It is not trying to replace a production tracker or become a general-purpose asset system. Self-hosting stays central even as more ways to install or operate it are explored.
