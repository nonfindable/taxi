# Authentication and Authorization

## 1. File-by-file plan

| File | Purpose |
|------|---------|
| **internal/auth/verify.go** | `VerifyMiniAppInitData(botToken, initData)` — HMAC-SHA256 verification of Telegram initData; returns `telegram_user_id`. |
| **internal/auth/context.go** | `User` struct (user_id, telegram_user_id, role); `WithUser` / `UserFromContext` for request context. |
| **internal/auth/resolve.go** | `ResolveUserFromTelegramID(ctx, db, telegramID)` → (user_id, role); `AuthorizeTripAccess(ctx, db, userID, tripID, role)` → true if user is driver or rider of trip. |
| **internal/auth/middleware.go** | `RequireMiniAppAuth(db, botToken)`; `RequireDriverAuth(...)` — if user already driver in context (from `TryDriverIDHeader`), continues; else **Telegram initData only** (X-Driver-Id is handled only in `TryDriverIDHeader`). `RequireRiderAuth` uses rider bot token only. |
| **internal/auth/driver_x_header.go** | `ResolveDriverUserForXDriverID` — single resolver for HTTP + WS: tries internal **`users.id`** then **`users.telegram_id`**, requires **`drivers.verification_status = approved`**. `TryDriverIDHeader(db, opts)` runs first on driver routes; optional `DRIVER_AUTH_DEBUG` logs only booleans (never the header value). |
| **internal/handlers/trip.go** | Trip handlers take `db`; get `User` from context; use `auth.AuthorizeTripAccess`; call services with `u.UserID` (no driver_id/rider_id from body). Request bodies: only `trip_id`. |
| **internal/handlers/driver_location.go** | Get driver from context; body `lat`, `lng`, optional `accuracy` (>50m skips trip **AddPoint** only, not dispatch freshness), optional **`timestamp`** (Unix **seconds**; optional). |
| **internal/handlers/driver_offline.go** | `POST /driver/offline` — clears **`is_active`** / **`live_location_active`** / **`last_live_location_at`** (Telegram live end parity); native **OFFLINE** toggle. |
| **internal/ws/handler.go** | `ServeWsWithAuth(hub, db, driverToken, riderToken, enableDriverIDHeader, w, r)` — before upgrade: initData (driver or rider token) **or**, when `enableDriverIDHeader` and initData absent, `X-Driver-Id` for assigned driver; then `AuthorizeTripAccess`; 401/403 on failure; upgrade. |
| **internal/server/server.go** | Apply `tryDriverID` then `driverAuth` on driver routes; `riderAuth` on rider cancel; GET /ws → `ServeWsWithAuth`. CORS allows `Authorization`, `X-Telegram-Init-Data`, `X-Driver-Id`. |

## 2. Helper functions

- **ResolveUserFromTelegramID** — `internal/auth/resolve.go`
- **VerifyMiniAppInitData** — `internal/auth/verify.go`
- **AuthorizeTripAccess** — `internal/auth/resolve.go`

## 3. Protected endpoints

- `POST /trip/start` — driver auth; body `{ "trip_id" }`; driver may only start their assigned trip.
- `POST /trip/finish` — driver auth; body `{ "trip_id" }`; driver may only finish their assigned trip.
- `POST /trip/cancel/driver` — driver auth; body `{ "trip_id" }`.
- `POST /trip/cancel/rider` — rider auth; body `{ "trip_id" }`.
- `POST /driver/location` — driver auth; body `{ "lat", "lng", "accuracy?", "timestamp?" }` where **`timestamp`** is optional Unix **seconds** (integer), not ISO-8601.
- `POST /driver/offline` — driver auth; no body required; clears **`is_active`** / **`live_location_active`** / **`last_live_location_at`** (same idea as Telegram live end). Native app **OFFLINE** toggle should call this.
- `GET /driver/promo-program` — driver auth; JSON promo program status (`promo_balance`, signup flag, first-three trip bonus progress).
- `GET /driver/referral-status` — driver auth; JSON for referred drivers: inviter id, finished trip count, threshold 3, whether inviter reward was already granted.
- `GET /driver/available-requests` — driver auth; JSON with optional `assigned_trip` and queue arrays (see README).
- `GET /driver/trips` — driver auth; read-only JSON `{ "trips": [...] }` for finished/cancelled trips (native **Safarlar tarixi**); see `docs/DRIVER_HTTP_API_HANDOFF.md`.
- `POST /driver/accept-request` — driver auth; body `{ "request_id" }` and/or `{ "trip_id" }` (idempotent “already assigned” when only `trip_id` matches); uses **`AssignmentService.TryAssign`** (same as driver bot).
- `GET /ws?trip_id=...` — **initData** in the header (the `init_data` query parameter is accepted only when `ENABLE_DRIVER_ID_HEADER` or `DRIVER_AUTH_DEBUG` is on, so browser Mini Apps must poll `GET /trip/:id`), a driver/rider **Bearer** or `?access_token=`, **or** `X-Driver-Id` when **`ENABLE_DRIVER_ID_HEADER`** (driver on trip only); only rider or assigned driver may connect.

### Standalone / Flutter driver app (additive)

- **Header (exact name):** `X-Driver-Id` — digits only: either internal **`users.id`** (same as `drivers.user_id`, admin dashboard user id) **or** the driver’s **Telegram numeric user id** (`users.telegram_id`). Lookup tries internal id first, then Telegram id. **`drivers.verification_status` must be `approved`** or the API returns **403** `{"error":"driver not approved"}` (not the initData error).
- **Env:** **`X-Driver-Id` is OFF by default.** Set **`ENABLE_DRIVER_ID_HEADER=true`** (or `1`, `yes`, `on`) to enable it for local/dev only — `internal/config/config.go` defaults it to `false`. This document previously claimed the opposite; the code is authoritative, and enabling it in production would let anyone impersonate a driver by guessing a small sequential integer. Set **`ENABLE_DRIVER_ID_HEADER=false`** (or **`0`**, **`no`**, **`off`**) on the server to require Telegram initData only. Optional **`DRIVER_AUTH_DEBUG=true`** logs `driver_header_path_enabled` and `x_driver_id_header_present` per request path only.
- **curl (approved driver, with `ENABLE_DRIVER_ID_HEADER=true`):** `curl -sS -H "X-Driver-Id: YOUR_ID" "$BASE/driver/promo-program"` → **200** JSON. **Header mode disabled** (the default) with only header → **401** `missing or invalid Telegram init data`. **Unknown id** → **401** `unknown driver id...`. **Wrong format** → **401** `invalid X-Driver-Id...`.
- **Telegram-only hardening:** set **`ENABLE_DRIVER_ID_HEADER=false`** so `X-Driver-Id` is ignored; Mini App / WebView must send **`X-Telegram-Init-Data`**.
- **Security:** with header mode on, anyone who can guess or leak ids could impersonate a driver — use HTTPS, app attestation, network rules, monitoring, and edge rate limits where needed.
- **`Authorization: Bearer ...`:** on driver routes, the session token from `POST /auth/verify-code` (see DRIVER_CLIENT.md); on `/v1/rider/*`, the rider JWT; on `/admin/*`, `ADMIN_API_TOKEN`.
- **Dispatch eligibility:** **`POST /driver/location`** (by default) updates **`last_live_location_at`** / **`live_location_active`** the same way Telegram live sharing does, so native/Mini App clients can be matched without the bot. Set **`ENABLE_DRIVER_HTTP_LIVE_LOCATION=false`** (or **`0`**, **`no`**, **`off`**) to restore **Telegram-only** live: HTTP then updates **`last_seen_at`** / grid only, not **`live_location_*`**. When HTTP live is on, if Telegram **`Send`** fails for an offer, a **`request_notifications`** row may still be written so **`GET /driver/available-requests`** works for polling clients.

## 4. Example request flow

**Driver starts trip – “Safarni boshlash” (Mini App)**

The backend sets the driver in the auth context so trip start/location/finish/cancel work. Two options:

**Option 1: Telegram initData (recommended)**

1. Mini App has `Telegram.WebApp.initData` (from Telegram when the app is opened).
2. Client sends `POST /trip/start` with header **`X-Telegram-Init-Data: <initData>`** and body `{ "trip_id": "uuid" }`.
3. **Middleware** reads initData, validates it with the **driver bot token** (HMAC-SHA256), gets Telegram `user.id`, maps it to internal `user_id` via `users.telegram_id`, and sets context `User{ user_id, telegram_user_id, role: "driver" }`.
4. Handler gets `User` from context; `AuthorizeTripAccess`; then `tripSvc.StartTrip(ctx, trip_id, user_id)`.
5. Response 200 with trip result. If the Mini App does not send `X-Telegram-Init-Data`, requests return 401 until initData is sent.

**Option 2: X-Driver-Id (optional, only if you trust the client)**

1. Header mode is **off by default** (`config.go` defaults `ENABLE_DRIVER_ID_HEADER=false`); set it **`true`** only for local/dev. This matches the note above at line 42.
2. Client sends header **`X-Driver-Id`** (digits only): internal **`users.id`** or Telegram **`users.telegram_id`**, resolved in that order; driver must be **`verification_status = approved`**.
3. **`TryDriverIDHeader`** runs before **`RequireDriverAuth`** on driver routes; if the header is present and invalid/unknown, the request fails with a specific **401/403** JSON error (not the generic initData string).
4. Use this only from a trusted origin (HTTPS native app or Mini App). Do not enable in untrusted environments.

**Rider cancels trip**

1. Client (rider) sends `POST /trip/cancel/rider` with `X-Telegram-Init-Data` and body `{ "trip_id": "uuid" }`.
2. Middleware verifies with **rider** bot token, resolves rider user, sets context.
3. Handler checks role is rider and `AuthorizeTripAccess` for (user_id, trip_id, "rider"); then `CancelByRider(ctx, trip_id, user_id)`.

**WebSocket subscribe**

1. Client connects to `GET /ws?trip_id=uuid` with **`X-Telegram-Init-Data`** (`init_data=...` in the query is refused in production), a **Bearer** / `?access_token=`, **or** with **`X-Driver-Id`** when header mode is enabled (off by default; driver must be assigned to that trip).
2. **Before upgrade**: verify initData with driver then rider token, **or** resolve driver from `X-Driver-Id`; then `AuthorizeTripAccess(user_id, trip_id, role)`.
3. If allowed, upgrade to WebSocket and register client for that trip_id; otherwise 401/403 and connection not upgraded.

**Driver location**

1. `POST /driver/location` with header `X-Telegram-Init-Data` and/or **`X-Driver-Id`** (same as other driver routes) and body `{ "lat": 41.2, "lng": 69.3 }`.
2. Optional: **`"timestamp": 1730000000`** (Unix **seconds**, GPS fix time). The server stores **`last_seen_at`** / **`last_live_location_at`** using **UTC wall clock** so a slightly old GPS timestamp cannot block updates.
3. Middleware sets driver in context; handler uses `u.UserID` for DB update and AddPoint.


## Driver sessions (single active session)

Issuing a driver token revokes every previous session for that driver, so logging in
on a second device invalidates the first. The old device's next request fails
authentication; clients treat that as "log out locally". Before this, both sessions
stayed valid and two devices posted location for the same driver with neither aware of
the other.

Rider refresh tokens rotate: `POST /v1/rider/auth/refresh` revokes the presented token
and returns a new pair, so the client must persist the new refresh token.

## Rider access tokens: signing key and revocation

- **`RIDER_JWT_SECRET`** (env, **at least 32 bytes**, e.g. `openssl rand -hex 32`) signs
  native rider access JWTs. A shorter value fails startup. When unset, the server falls
  back to the legacy key derived from `RIDER_BOT_TOKEN` and logs a `SECURITY WARNING` at
  startup — set it in production so JWT signing is not tied to a Telegram bot token.
  Setting or rotating it invalidates outstanding **access** tokens only; refresh tokens
  are DB-backed and keep working, so the apps recover with one
  `POST /v1/rider/auth/refresh`.
- **Revocation.** Each access token carries `ver` = `users.rider_token_version`
  (migration 069). `POST /v1/rider/auth/logout` and `DELETE /v1/rider/account` revoke
  all refresh tokens, bump the version (every outstanding access token is rejected
  immediately — HTTP, optional `GET /trip/:id` Bearer and `GET /ws` upgrade), close the
  rider's live trip WebSockets (`{"type":"session_revoked"}`) and drop unredeemed WS
  tickets. Deleted (anonymized, `telegram_id < 0`) accounts always fail rider auth.

## Login rate limits

In-process, per-instance limits (`internal/auth/ratelimit.go`) on top of the DB-backed
per-code 5-attempt lockout and per-phone code caps:

| Endpoint | Limit | Refusal |
|---|---|---|
| `POST /auth/request-code` (driver) | 20 / 10 min per IP | 429 `RATE_LIMITED` + `Retry-After` |
| `POST /auth/verify-code` (driver) | 30 / 10 min per IP, 15 / 10 min per phone | 429 `RATE_LIMITED` + `Retry-After` |
| `POST /v1/rider/auth/request-code` | 20 / 10 min per IP | 429 `code_recently_sent` + `Retry-After` (documented shape) |
| `POST /v1/rider/auth/verify-code` | 30 / 10 min per IP, 15 / 10 min per phone | 400 `too_many_attempts` + `Retry-After` (documented shape) |
| Admin API (`Authorization: Bearer`) | 10 failed attempts / 15 min per IP | 429 |

Driver `verify-code` answers unknown / not-approved phones with the same
`400 INVALID_CODE` as a wrong code (no registration oracle); `request-code` still
returns `DRIVER_NOT_REGISTERED` / `DRIVER_NOT_APPROVED`, which the app routes on.
Driver OTPs are stored as salted SHA-256 (`s1$<salt>$<digest>`), never in plaintext.

`ADMIN_API_TOKEN` shorter than 32 characters disables the admin API (logged at startup).
