# Squeezarr v2 | Architecture review

**Original design review · 24 December 2026**

This review records the proposal that preceded the isolated implementation. See the [v2 guide](../../v2/README.md), [current parity register](../../v2/docs/parity.md) and [test results](../../v2/docs/validation.md) for implemented behavior and release blockers.

Keep the one-container experience. Give one monitor exclusive authority over the catalog, scheduling and media publication. Workers read sources and write only to isolated staging. If the monitor loses sight of a library, it must hold affected work before another file is selected.

The most important acceptance test already has a baseline. In an isolated container, hiding a directory with 129 queued sources caused the current monitor to fail **129 files with zero worker assignments**. Production records show a similar burst. The original trigger remains unknown. The [incident investigation](incident.md) distinguishes the two and includes the executable test.

## Decisions for review

| Decision           | Recommendation                                                                                                                     | Consequence to accept                                                                                                                                |
| ------------------ | ---------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------- |
| Runtime            | One Linux Go monitor, a local execution slot, optional runner-only instances from the same image, a static React and TypeScript UI | A backend language change. Contract fixtures and behavior tests must protect parity through the transition.                                          |
| Persistence        | Local SQLite for state, job claims, history and publication journals. One monitor writer per installation                          | Local persistent configuration storage is required. The media itself can live on SMB. Migration is an offline, reversible copy.                      |
| Worker permissions | Read-only source mounts, separate per-worker scratch, monitor-only publication into source directories                             | Remote output requires a private copy before acceptance. Account for extra space and network traffic. Prove isolation for the built-in executor too. |
| Failure policy     | Hold on the first credible infrastructure fault. Confirm recovery using real health checks and one limited trial                   | A missing individual file can briefly delay a root. Healthy independent storage stays usable. No automatic replay of historical failures.            |
| Replacement        | Verify an immutable attempt, protect the original, publish without overwriting a competing file, reconcile on restart              | Unsupported filesystems block overwrite. A short gap in pathname availability is possible during the two moves.                                      |
| Profiles           | Preserve all presets, custom rules and disabled states. Keep strict movie and TV policies. Queue changes are previewable           | New installs and migrations start paused. A policy edit cannot silently change an in-flight encode's acceptance criteria.                            |
| Retention          | Honor the preference for no long-term original by default after a verified commit. Allow a positive retention window               | Zero retention still requires a temporary backup. After cleanup only an independent backup can undo that replacement.                                |
| Compatibility      | Keep UI links, environment aliases and bounded legacy HTTP adapters. Upgrade monitor and runners together                          | Old command-executing workers cannot join a v2 monitor. Remote workers need a secure connection and validated path mappings.                         |

## What the first prototype must prove

- A paused, single-container install can display a storage hold after a restart. The first real queue test must turn the 129 missing sources into zero terminal failures and zero assignments while the root is unavailable.
- The built-in encoder cannot modify originals, even through a stale file handle. If the target runtime cannot enforce that isolation, revisit the process boundary before promising single-container support.
- Test publication and rollback on the intended filesystem type using disposable files. If it lacks a required safety primitive, keep overwrite disabled there. Prove the additional staging I/O and verification cost is acceptable on representative hardware.

## Review guide

1. [Existing application audit, configuration inventory and feature parity matrix](baseline.md)
2. [Known failure analysis, evidence limits and isolated reproduction](incident.md)
3. [Technology choices, architecture, lifecycles, media safety and profile policy](architecture.md)
4. [Database schema, transaction boundaries, API and worker contracts](contracts.md)
5. [Test strategy, phased roadmap, isolated deployment, migration and rollback](delivery.md)

**Scope of the review.** The proposed work covers an isolated build. Migration of real data, live service changes, requeues, image publication and production media changes require separate approval. The first milestone is a runnable, paused monitor that can diagnose an unavailable synthetic root. Proving recovery comes before enabling replacement.

## Review boundary

The baseline is the checkout at `f74c90c` plus its local changes, including two untracked test files. The package version is `5.0.1`. “v2” names the rewrite and its new protocol. Use a distinct prerelease image tag and select a forward-moving release version before distribution. Preserve the original checkout and deployed image independently of the Git commit.

The review combines source and history inspection, a fresh isolated suite run, synthetic failure injection, read-only application aggregates and container metadata. No live fault injection, media modification, data migration, UI implementation or production deployment is part of this review. The proposed guarantees below are release criteria until demonstrated.
