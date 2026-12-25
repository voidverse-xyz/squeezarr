# Squeezarr browser regression suite

Run the suite inside a disposable, non-root Linux test container with no external network or host media. It controls a real monitor and changes the test database.

## Run with Docker

From the v2 directory, build the local runtime followed by the separate browser image. Node and Chromium are used only by the test image. The build downloads the pinned Playwright package and its browser dependencies. Runtime networking stays off.

```sh
docker build -f Containerfile -t squeezarr-v2:lab .
docker build -f tests/browser/Containerfile -t squeezarr-v2:browser tests/browser
docker run --rm --network none --cap-drop ALL --security-opt no-new-privileges --shm-size=192m squeezarr-v2:browser
```

The default command runs `lab.mjs`. It requires an empty fixture path, generates 52 clips and starts a fresh monitor for each authentication mode. It then runs `publication.mjs` against its own two synthetic files and controlled-mode catalog. This last suite checks replacement, a byte-exact rollback, displaced-copy retention, cancelling a deletion preview, output-only deletion and confirmed source deletion. It verifies neighboring files remain intact.

For the larger catalog, leave more than 2,000 MiB free inside the disposable container. This is a separate run. It generates a v1 export with 50,000 files and 250,000 historical jobs. It compares the dry-run and apply manifests, checks the paused review restriction, measures cursor pages and tests PB formatting, search and navigation in Chromium.

```sh
docker run --rm --network none --cap-drop ALL --security-opt no-new-privileges --shm-size=192m squeezarr-v2:browser scale.mjs
```

The remaining instructions describe the lower-level smoke suite for separate investigations.

## Prepare the fixture

Use Node 22 and Chromium for Playwright 1.66.1. In the isolated image build, install this directory's pinned packages with `npm ci --ignore-scripts --no-audit --no-fund`. Include the matching Playwright Chromium executable and its system libraries. The runtime opens Chromium without the browser sandbox inside the isolated lab.

Start a fresh v2 monitor with its built web client on loopback port 5000. Leave processing paused and publication disabled. Use the default profiles, one unpaused local worker named `v2-browser`, and the default root ID `media`, label `Media` and virtual path `/data`.

Set the fixture root to `/tmp/media`. Its `.squeezarr-root` file must contain `v2-browser` followed by a newline. Configure the same root marker on the monitor. Place a short, synthetic, probeable H.264 clip at `/tmp/media/Movies/Example.mkv`. Use only disposable secrets for the lab.

## Run

Choose the command for the monitor's authentication mode. For password mode, provide the test-only password in `SQUEEZARR_TEST_PASSWORD` through the lab environment. Keep credentials out of command arguments and logs.

```sh
npm test -- --passwordless
npm test -- --password
```

Add `--expect-files=N` when the synthetic root contains additional videos. The expected count includes the unique example and triggers paging checks above 50 files. Add `--screenshots` to save three authenticated fixture views under `/tmp/browser/screenshots/`. No screenshots, traces, session tokens or response bodies are saved by default.

## Coverage and cleanup

The smoke suite exercises desktop, tablet and mobile layouts in English and Spanish, login and expiry, strict content security policy, interrupted reads, a dropped write reply, pause and scan, filters, metadata, file actions, batch conflicts, profile preview and edits, and the event log. It checks the fixture identity before allowing administrative changes. Publication, rollback and deletion commands are excluded from the smoke suite's request allowlist.

A successful run leaves the monitor paused, resumes the local worker, removes its temporary profile and preserves synthetic job and event history. Discard the disposable database after testing, especially if a check fails. Never point the lab at a real media library.
