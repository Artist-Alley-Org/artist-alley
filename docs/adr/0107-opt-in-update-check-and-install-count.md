---
id: "0107"
title: Opt-in update check and install count are the only automatic requests to project services
status: proposed
date: 2026-12-06
area: security
supersedes: []
related:
  - "0017"
  - "0024"
  - "0038"
tags:
  - privacy
  - updates
  - install-count
  - outbound
excerpt: >-
  Artist Alley sends no automatic update or usage request to any service the
  project operates. An install with no project-operated host configured and no
  opt-in makes no request to the project. Two admin choices are the only
  exceptions. Each is off by default and has its own environment lock that wins
  over the setting. The first is a daily update check (#1518) that sends only
  the release version; its receiver keeps aggregate daily request counts per
  version. The second is a separately planned install count (#1519) that sends
  a random ID and the version, and keeps only that ID, version and last-seen
  day to count distinct installs.
---

# ADR 0107: Opt-in update check and install count are the only automatic requests to project services

## Status (2026-12-06)

Proposed. This ADR records the decision for #1518, the update check. It also
fixes the boundary for #1519, the install count, which is planned as separate
work.

None of this is implemented yet. Evidence will be recorded once the
implementation lands:
- activation tests;
- a network capture of a default install;
- validation of the receiver's storage.

The receiver's exact endpoint and its rollout are later work.

## Context

[ADR 0017](/adr/0017-monetization-and-licensing/) rules out an online license
or revocation check, because "studios with security audits require zero
outbound traffic from artist-alley nodes". Operators read that as a promise
about the whole application, not only about licensing. Two other ADRs point
the same way:
- [ADR 0024](/adr/0024-privacy-and-consent/) keeps first-party analytics
  "default off; opt-in only";
- [ADR 0038](/adr/0038-premium-add-on-layer/) says free add-ons "never call our
  servers".

Two things are still missing:
- **Update notice:** a self-hosted admin cannot tell from inside the
  application that a newer release exists.
- **Install count:** the project has no consented way to count active installs.

Today the running version is fixed at build time (`main.Version`, set with
`-ldflags`). It is shown through `GET /build-info`, which is anonymous and
returns only that version string. The application sends no automatic update
or usage request to any service the project operates.

Other outbound traffic goes only to hosts the operator configures: federation
peers and directories, SMTP, AI providers, and web fonts an admin picks.

## Decision

### 1. No automatic request to project services by default

- **No automatic update or usage traffic.** The application sends none to any
  service the project operates. The only exceptions are the two admin choices
  below.
- **Unconfigured installs make no request to the project.** This applies to an
  install with no project-operated host configured and no opt-in turned on.
  Upgrading does not change this.
- **Manually configured integrations are a separate matter.** An operator can
  point an integration at a host the project operates, for example by
  subscribing to a project-run federation directory. That is the operator's
  explicit configuration, not automatic update or usage traffic, and it reaches
  only the host the operator configured.
- **Licensing is unchanged.** This ADR does not change ADR 0017: licensing
  stays offline, with no phone-home and no revocation check.

### 2. Two independent admin choices, both off by default

The update check (#1518) and the install count (#1519) are separate consents.
Agreeing to one never turns on the other.

Each one:
- **Setup:** is an unchecked option in the setup wizard.
- **Admin settings:** has its own toggle.
- **Stored state:** is absent until an admin turns it on. No migration seeds it,
  so absent means off on fresh and upgraded installs alike.
- **Turning off:** takes effect without a restart.

### 3. Environment locks take precedence

Each feature has its own environment variable that forces it off:
`AA_UPDATE_CHECK=off` for the update check and `AA_INSTALL_COUNT=off` for the
install count.

When a lock is set:
- **No traffic:** the feature does not run and sends nothing, whatever the
  stored setting says.
- **Admin toggle:** shows as locked, with a note naming the variable.
- **One direction only:** an environment variable never turns a feature on.
  Turning a feature on is always an admin action.

### 4. Update check (#1518)

- **Payload: the release version only.**
  - The request carries only the build's release version string, for example
    `v0.12.0`.
  - It carries no install ID, hostname, instance URL, user or asset data,
    counts or cookies.
  - It carries no identifying headers beyond what HTTP itself requires.
- **Only released builds check.** Builds without a released version make no
  check:
  - `dev` builds;
  - edge builds (`edge-` plus a commit);
  - CI builds (a commit hash).
- **Timing: at most one attempt per UTC day for the whole install.**
  - The limit holds across every application node.
  - A failed attempt still counts as that day's attempt, and the next one
    happens on the next UTC day.
  - An attempt that started before the admin turned the check off may still
    complete. No new attempt starts after that.
- **Failure is silent.**
  - If the receiver cannot be reached or answers badly, the install logs at
    debug level and stores nothing from the answer.
  - Users see no error.
  - Startup and normal operation never wait on the check or depend on its
    result.
- **The outcome is an admin-only notice.**
  - From a valid answer, the install stores the latest release version and a
    release-notes link.
  - Holders of the administrative configuration capability see a notice in the
    admin area when the running release is older, with that link. Others never
    see the notice or the stored state.
  - An admin can dismiss the notice for that version. A newer release shows it
    again.
  - The notice and its state are served by an admin-only endpoint.
    `GET /build-info` stays anonymous and gains no update information.
- **Storage contract: aggregate requests only.**
  - The receiver keeps daily request counts per release version. It counts
    requests, not installs.
  - An install that uses only the update check sends no identifier, but its
    version-only requests still add to those aggregate daily totals.

### 5. Install count (#1519): planned, separate scope

This section fixes the boundary #1519 builds within. #1519 delivers it, and
it may only narrow what is sent or kept.

- **Separate consent and lock.** It needs its own opt-in, separate from the
  update check, and its own environment lock (section 3).
- **Install ID.**
  - When an admin turns the install count on, the install generates a random
    UUIDv4.
  - The ID is not derived from the hostname, network addresses, domain,
    database or license.
  - The install stores it while the setting is on.
- **Payload: the install ID and the release version, nothing else.**
  - With the update check on and the install count off, no ID is ever sent.
  - With the install count on and update notices off, the daily request is
    still sent.
- **Opt-out forgets the install.**
  - Turning it off sends one forget request carrying only the ID.
  - The receiver deletes that ID, and the install deletes its local ID.
  - Turning it on again generates a new ID.
- **Storage contract: distinct installs from opted-in IDs only.**
  - After this separate consent, the receiver keeps exactly the install ID,
    the version and the last-seen day. That is what it needs to count distinct
    installs.
  - It keeps no IP address and no per-request rows.
  - An install is active if seen in the last 30 days, and IDs not seen for 90
    days are deleted.
- **Publication.** A public page shows only aggregate totals: active installs
  over time and the split by version. It never shows a list of installs or IDs.

### 6. What is stored, and what infrastructure can see

**On the install:**
- the two consent settings;
- for the update check: the latest known release version, its release-notes
  link, the last attempt day and the dismissed version;
- for the install count: the install ID, only while that setting is on;
- the ordinary audit record of admin changes to these settings.

**On the receiver:**
- **For the update check:** only the aggregate daily request counts per
  release version described in section 4. No per-request rows, no IP
  addresses, no device or account identity and no request headers are kept. A
  version label that is not a known release is counted in a single bucket
  rather than stored as sent.
- **For the install count:** only what section 5 lists.

**What infrastructure can observe.** This ADR does not promise what network
or hosting infrastructure does not receive. It separates two groups:

- **Ordinary network intermediaries** (local networks, internet providers,
  transit networks) can observe routing metadata:
  - the source and destination addresses;
  - timing;
  - traffic sizes;
  - possibly TLS handshake metadata such as the server name.

  They cannot read the HTTP request inside TLS.
- **The provider that terminates TLS, and the receiver behind it,** see the
  HTTP request itself:
  - method, path, headers and body;
  - the client address;
  - any headers the provider adds before passing the request on.

**Privacy requirement for the update-check service.** Processing is
unavoidable; retention is not. The service:
- must not read or store the client address or request headers;
- must keep request-level logging and observability off, or configured so
  that no per-request record is retained;
- must be deployed apart from any service path that records client addresses
  (the license service's admin path records them).

The operator documentation names the hosting provider and points to its data
handling.

### 7. Disclosure

A "What Artist Alley sends" page documents:
- the exact request for each feature, with a `curl` equivalent;
- how to turn each one off, including the environment locks;
- what infrastructure can observe, as described in section 6.

#1519 adds its section to the same page.

### 8. Scope of this decision

Implementing #1518 and #1519 within these rules needs no further decision.
Any other automatic request to a service the project operates is a different
decision, recorded by amending this ADR.

## Consequences

**Positive:**
- Air-gapped and audited installs keep their default of no request to the
  project, and the environment locks give them a setting the user interface
  cannot undo.
- Admins can learn about new releases without being counted as an install.
- The project gets aggregate update-check requests per version, and a
  distinct-install count only from installs that separately agreed to it.

**Negative:**
- Both numbers are partial: they cover only installs that opted in. The update
  check's daily totals count requests, not installs.
- The receiver is a new service the project has to run and keep within these
  storage rules.

**Neutral:** ADR 0017's licensing design and ADR 0038's add-on rule are
unchanged.

## Alternatives considered

- **Put update information on `GET /build-info`.** Rejected: that endpoint is
  anonymous, and the notice is for admins only.
- **Send an install ID with the update check.** Rejected: an ID makes an
  install countable, which needs its own consent (#1519).
- **Retry a failed check during the same day.** Rejected: it would break the
  one-attempt-per-day limit and add traffic for no admin-visible benefit.
- **Check from every build, including development and edge builds.** Rejected:
  those versions identify a commit and a much smaller group of installs, and
  there is no release to compare against.

## References

- Issues #1518 (update check), #1519 (install count), #1520 (federation
  directory).
- [ADR 0017](/adr/0017-monetization-and-licensing/),
  [ADR 0024](/adr/0024-privacy-and-consent/),
  [ADR 0038](/adr/0038-premium-add-on-layer/).
- `app/cmd/aa/main.go` (`main.Version`), `app/api/openapi.yaml`
  (`/build-info`, anonymous).
