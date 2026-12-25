# Compatibility for v1 REST clients

The monitor serves the v2 UI at `/`, `/dashboard`, the old `/dashbaord` spelling and `/settings`. Existing clients can use the following subset under `/api`. The native API lives under `/api/v2`.

Check both the HTTP status and the JSON envelope. A v1 business error can arrive with HTTP 200. For example, this response means no operation was performed and the client must use the native API or update its request.

```json
{ "success": false, "output": "upgrade_required", "data": { "api": "/api/v2" } }
```

## Sessions and reads

The same 12-hour bearer session works across both APIs. Login limits, logout and restart invalidation are shared. Explicit passwordless mode grants full administrative access to every reachable client. Keep the monitor on a trusted network.

| Legacy request                                               | Behavior                                                                                                                                                                                                                                                                                                                           |
| ------------------------------------------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `GET /health`                                                | Shared v2 readiness check, HTTP 200 or 503.                                                                                                                                                                                                                                                                                        |
| `POST /auth/login`, `GET /auth/session`, `POST /auth/logout` | Login takes a password. Session and logout require a valid session or passwordless mode. Logout takes `{}`.                                                                                                                                                                                                                        |
| `GET /files`                                                 | Accepts `status`, `page` and `limit`. Omit status for all files. The queued bucket includes pending and queued files. The done bucket includes transcoded and replaced files. Stats cover the whole active catalog and total counts matching files.                                                                                |
| `GET /jobs`                                                  | Running jobs first, then open work, unsuccessful jobs and completed jobs. The v1 total counts returned items. The additional `available` field counts all jobs. Waiting and held jobs map to pending. Rejected, cancelled and superseded jobs map to failed. Read `v2Status` for exact state. Progress is a percentage when known. |
| `GET /runners`                                               | The local worker and connected remote workers, newest heartbeat first. Slot and busy counts replace the assumption of a single current file. Use v2 workers and jobs for per-assignment detail.                                                                                                                                    |
| `GET /settings`                                              | Complete effective configuration, numeric revision, processing pause and `readOnly: true`. Rich rules and fallback settings are included.                                                                                                                                                                                          |
| `GET /actions/processing`                                    | Current `paused` boolean.                                                                                                                                                                                                                                                                                                          |
| `GET /stats`                                                 | Library totals and a numbered page of active replacements. `convertedCount` covers every matching replacement. While `hasMore` is true, request the next page.                                                                                                                                                                     |

Files, jobs and stats use one-based `page` and default to 50 rows. The maximum `limit` is 200. Invalid or repeated filters receive HTTP 400. Each response reflects one database snapshot. Active catalog changes can shift subsequent numbered pages. Use native cursor pagination for large catalogs.

Paths use the virtual root or, for a retired mapping, a root ID and relative path. File summaries include the current revision and active result history. Deleted and reversed entries are excluded. Use v2 file details for stream information, history and permitted actions. Historical profile IDs stand in for names when a display name is unavailable.

The adapter returns `upgrade_required` for offsets above 100,000, over 200 active results on one file page, over 200 workers or catalog byte counts beyond JavaScript's exact integer range. Try a smaller file page or use the native API. Legacy savings use replaced input minus output. The estimated original size is current source bytes plus those savings. See `GET /api/v2/system` for retained backups and physical savings, and `GET /api/v2/results` for paged outcomes.

## Commands

Every POST or PUT requires a same-origin browser request with `Content-Type: application/json` and a JSON object. Send `{}` for bodyless actions. Older requests without a JSON content type receive HTTP 415. Commands below require a unique `Idempotency-Key` of 8–128 characters. Reuse a key only with the same method, URL, revision and body. Read-only review catalogs refuse commands.

| Legacy request                            | Additional requirements                                                                                              |
| ----------------------------------------- | -------------------------------------------------------------------------------------------------------------------- |
| `POST /actions/processing`                | A literal `paused` boolean.                                                                                          |
| `POST /actions/scan`                      | An empty object. The response supplies `jobIds` for all roots and `jobId` for a single root.                         |
| `POST /runners/pause`                     | A connected `runnerId` and a literal `paused` boolean.                                                               |
| `POST /files/stop`, `POST /files/requeue` | A `fileId` and an `If-Match` header containing the quoted revision from the file list. Refresh the file on conflict. |

Missing command keys or required revisions produce `upgrade_required`. The following operations always require v2.

- Save profiles through `PUT /api/v2/settings` to preserve the full revisioned policy.
- Deletion and output deletion require a fresh scope from `POST /api/v2/files/{id}/deletion` and explicit confirmation through `POST /api/v2/files/{id}/delete`.
- Replacement requires the exact current result and file revision through `POST /api/v2/results/{id}/replace`.

The adapter never chooses a destructive target from a legacy file, setting or retained ID.
