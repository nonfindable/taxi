# Driver HTTP / WebSocket client (native / Flutter)

> **Recent contract changes** (see `docs/DRIVER_CLIENT_PROMPT.md` for the client-side brief):
> `POST /driver/online` is new and now the only in-app way to clear a manual OFFLINE;
> trip actions and accept return the trip inline; every 4xx carries a stable `code`;
> arrival is no longer distance-gated; `available-requests` supports `If-None-Match`
> and returns `total_balance` / `promo_balance` / `cash_balance`; WebSocket events
> carry a per-trip `seq`; driver login is single-session.

This document describes the **stable wire contract** for clients that call the same Go API as the Telegram Mini App and driver bot (e.g. native or Flutter driver apps). It is **additive** to **`docs/AUTH.md`** and the main **`README.md`** HTTP table.

## Environment variables (relevant to drivers)

| Variable | Default | Effect |
|----------|---------|--------|
| **`ENABLE_DRIVER_HTTP_LIVE_LOCATION`** | **on** by default (unset or any value except `false` / `0` / `no` / `off`) | When **on**, `POST /driver/location` refreshes **`last_live_location_at`** / **`live_location_active`** (parallel to Telegram live) and can mark the driver online for matching. Set **`false`** so HTTP updates **`last_lat` / `last_lng` / `last_seen_at` / `grid_id` only** and **Telegram** live remains required for dispatch eligibility (see **`README.md`**). |
| **`ENABLE_DRIVER_ID_HEADER`** | off | **Off by default** (`config.go` → `false`). When explicitly enabled (`true`/`1`/`yes`/`on`, local/dev only), `X-Driver-Id` may authenticate drivers on HTTP (and WebSocket when initData is absent). Leave it off in production and attach a driver Bearer token; enabling it lets anyone impersonate a driver by guessing a small sequential id. |
| **`DRIVER_AUTH_DEBUG`** | off | Logs non-sensitive booleans about header paths; never logs header values. |

Production behavior when new vars are **unset** matches existing defaults above.

## Authentication modes

1. **`X-Telegram-Init-Data`** (Mini App): HMAC-validated; maps Telegram user → internal user.
2. **Driver bearer token** (native app; from `POST /auth/verify-code`): send as **`Authorization: Bearer <token>`** or **`X-Driver-Session: <token>`**. On WebSocket routes, where setting headers may be impossible (Flutter web), the same token is accepted as a **`?access_token=<token>`** query parameter. Requires **`drivers.verification_status = approved`**.
3. **`X-Driver-Id`**: Digits only — internal **`users.id`** (same as driver `user_id`) **or** Telegram **`users.telegram_id`**. Resolver requires **`drivers.verification_status = approved`**. Only honored when **`ENABLE_DRIVER_ID_HEADER`** is on; hardened deployments disable it, so **do not rely on this alone** — always attach the bearer token. See **`docs/AUTH.md`** for status codes.

**Route order:** Middleware runs **`TryDriverIDHeader`**, then **`TryDriverBearerAuth`**, then **`RequireDriverAuth`**, so the bearer token satisfies driver routes even when the `X-Driver-Id` header path is disabled.

## CORS (e.g. Flutter web)

Preflight **`OPTIONS`** returns **204**. Allowed methods: **`GET`**, **`POST`**, **`OPTIONS`**. Allowed request headers include:

`Content-Type`, `Authorization`, `X-Telegram-Init-Data`, `X-Driver-Id`

`Access-Control-Allow-Origin` is `*` (clients sending credentials should confirm behavior matches their security model).

---

## `GET /driver/available-requests`

**Auth:** Driver (`X-Driver-Id` and/or initData as above).

**200 JSON** (all keys are **snake_case**):

| Field | Type | Notes |
|-------|------|--------|
| **`assigned_trip`** | object or `null` | If the driver has a trip in **`WAITING`**, **`ARRIVED`**, or **`STARTED`**, `{ "trip_id": "<uuid>", "status": "<status>" }`. Otherwise `null`. |
| **`available_requests`**, **`requests`**, **`pending_requests`**, **`queue`**, **`orders`**, **`jobs`** | array | **The same array** repeated under six aliases; clients may read one field or dedupe by **`request_id`**. |

Each queue item (**`DriverAvailableOffer`**) has:

| Field | Type | Notes |
|-------|------|--------|
| **`request_id`** | string | Stable id for the pending ride request (accept with **`POST /driver/accept-request`**). |
| **`trip_id`** | string | Omitted when empty; usually absent until assigned. |
| **`pickup_lat`**, **`pickup_lng`** | number | Pickup coordinates (map). |
| **`distance_km`** | number | Haversine distance from driver’s last known position to pickup (km); **0** if driver has no `last_lat`/`last_lng`. |
| **`radius_km`** | number | Request search radius. |
| **`expires_at`** | string | Optional; may be empty string if null in DB. |

**Example**

```bash
curl -sS -H "X-Driver-Id: YOUR_INTERNAL_OR_TELEGRAM_ID" \
  "$BASE/driver/available-requests"
```

---

## `POST /driver/accept-request`

**Auth:** Driver.

**Body (JSON):** at least one of **`trip_id`** or **`request_id`** (strings). Whitespace is trimmed.

| Scenario | HTTP | Body (typical) |
|----------|------|------------------|
| Accept pending offer by **`request_id`** | **200** | `{ "ok": true, "trip_id": "<new uuid>", "request_id": "<same>", "assigned": true }` |
| Idempotent check: body has only **`trip_id`**, trip exists, **this driver** is already assigned | **200** | `{ "ok": true, "trip_id": "<id>", "status": "<WAITING|ARRIVED|…>", "result": "already_assigned" }` |
| Request no longer assignable (taken, expired, etc.) | **409** | `{ "ok": false, "error": "request no longer available", "request_id": "<id>" }` |
| **`TryAssign`** returns a domain error (e.g. legal not accepted) | **400** | `{ "ok": false, "error": "<message>", "request_id": "<id>" }` |
| Assignment service unavailable | **503** | `{ "error": "assignment unavailable" }` |
| Trip not found (**`trip_id`**-only path) | **404** | `{ "ok": false, "error": "trip not found", "trip_id": "<id>" }` |
| **`trip_id`**-only but trip belongs to another driver | **403** | `{ "ok": false, "error": "not assigned to this trip" }` |

**Examples**

```bash
# Accept by request id
curl -sS -X POST -H "Content-Type: application/json" \
  -H "X-Driver-Id: YOUR_ID" \
  -d '{"request_id":"REQUEST_UUID"}' \
  "$BASE/driver/accept-request"

# Idempotent: already assigned to this trip
curl -sS -X POST -H "Content-Type: application/json" \
  -H "X-Telegram-Init-Data: <initDataFromTelegram>" \
  -d '{"trip_id":"TRIP_UUID"}' \
  "$BASE/driver/accept-request"
```

---

## `POST /driver/location`

**Auth:** Driver. If the driver has **no** active trip (**`WAITING`/`ARRIVED`/`STARTED`**) and has **not** accepted active legal documents, the handler returns **403** with **`{"error":"LEGAL_ACCEPTANCE_REQUIRED"}`** (see `legal.ErrCodeRequired`).

**Body (JSON)** — only **`lat`** / **`lng`** are required; there is **no** `latitude` / `longitude` alias in the struct (use **`lat`** / **`lng`**).

| Field | Required | Notes |
|-------|----------|--------|
| **`lat`**, **`lng`** | yes | Coordinates. |
| **`accuracy`** | no | Meters; if **> 50**, trip **`AddPoint`** and live **`driver_location_update`** WS are skipped (**200** may include `"ignored": "accuracy too low"` while **STARTED**). **Dispatch / online** columns (`last_seen_at`, `last_live_location_at`, `live_location_active`, `grid_id`, coordinates) still update so poor GPS accuracy does not drop the driver from matching. |
| **`timestamp`** | no | Unix **seconds** (GPS fix time), optional; accepted for clients but **not** used to set `last_seen_at` / `last_live_location_at` (server uses UTC wall clock so GPS lag does not skip updates). |

**200:** `{ "ok": true }`, or `{ "ok": true, "ignored": "<reason>" }` for trip-only issues (e.g. accuracy during **STARTED**, movement too small, etc.).

---

## `POST /driver/online`

**Purpose:** Clears a manual OFFLINE so the driver is eligible for dispatch again.

Location pings deliberately do **not** clear `manual_offline`. A driver app reports
position in the background, so treating any ping as "back on shift" made the OFFLINE
toggle undo itself — a driver who finished work and drove home kept receiving orders.
Going online is an explicit action.

```
POST /driver/online
  200 { "ok": true, "manual_offline": false, "note": "..." }
  401 { "error": "driver auth required" }
```

Idempotent. Going online does not by itself produce offers: the usual dispatch gates
still apply (approved, legal accepted, positive balance, fresh location).

Telegram live-location sharing also clears the flag, so a driver on an older build is
not permanently stuck offline.

## `POST /driver/offline`

**Auth:** Driver.

**Body:** none required (empty JSON `{}` is fine).

**Purpose:** Clears the same dispatch flags as **Telegram live location end** (`is_active = 0`, `live_location_active = 0`, `last_live_location_at = NULL`) **and sets `manual_offline = 1`**, so later location pings do not put the driver back online; only `POST /driver/online` or Telegram live location does. Native/Flutter clients **must** call this when the user toggles **OFFLINE**; otherwise stopping `POST /driver/location` alone leaves the driver “online + live” in admin tools until freshness expires.

**200:** `{ "ok": true }`

**Example**

```bash
curl -sS -X POST -H "X-Driver-Id: YOUR_ID" "$BASE/driver/offline"
```

---

## Trip lifecycle (driver)

All use **`trip_id`** in the JSON body (**no alternate keys** in the handler structs).

| Endpoint | Body |
|----------|------|
| `POST /trip/arrived` | `{ "trip_id": "<uuid>" }` |
| `POST /trip/start` | `{ "trip_id": "<uuid>" }` |
| `POST /trip/finish` | `{ "trip_id": "<uuid>" }` |

**200 success:** `{ "ok": true, "trip_id": "...", "status": "...", "result": "updated" }` or `{ "ok": true, "result": "noop" }` on idempotent no-ops. Error shapes include **`trip_id`** and **`error`** (see `writeTripError` in **`internal/handlers/trip.go`**).

**Examples**

```bash
curl -sS -X POST -H "Content-Type: application/json" -H "X-Driver-Id: YOUR_ID" \
  -d '{"trip_id":"TRIP_UUID"}' "$BASE/trip/arrived"

curl -sS -X POST -H "Content-Type: application/json" -H "X-Driver-Id: YOUR_ID" \
  -d '{"trip_id":"TRIP_UUID"}' "$BASE/trip/start"

curl -sS -X POST -H "Content-Type: application/json" -H "X-Driver-Id: YOUR_ID" \
  -d '{"trip_id":"TRIP_UUID"}' "$BASE/trip/finish"
```

---

## Error codes

Every driver-facing 4xx carries a stable `code` alongside a localized `message`.
**Match on `code`.** `message` is display text and may be reworded at any time; the
legacy `error` field is retained only for older clients.

| `code` | HTTP | Meaning |
|---|---|---|
| `PICKUP_TOO_FAR` | 400 | Too far from pickup. Only `/trip/start` enforces this. |
| `LIVE_LOCATION_INACTIVE` | 400 | Live location not connected. |
| `DRIVER_LOCATION_STALE` | 400 | Last known position is too old. |
| `REQUEST_UNAVAILABLE` | 409 | Another driver took it, or it expired. |
| `DRIVER_HAS_ACTIVE_TRIP` | 409 | Finish or cancel the current trip first. Includes `active_trip_id`. |
| `INVALID_TRANSITION` | 409 | Action does not apply to the current status. |
| `NOT_FOUND` | 404 | Unknown trip. |
| `NOT_ASSIGNED_TO_TRIP` | 403 | Trip belongs to another driver. |
| `AUTH_SESSION_EXPIRED` | 401 | The presented driver session token is expired, revoked, or replaced by a login on another device. Sign the device out. |
| `DRIVER_NOT_APPROVED` | 403 | Valid session but `drivers.verification_status` is not approved (also returned by OTP endpoints for registered-but-pending phones; unknown phones get `DRIVER_NOT_REGISTERED`). |
| `INTERNAL_ERROR` | 500 | Unexpected failure. |

### Pickup proximity

`POST /trip/arrived` is **not** distance-gated for any client. Arrival is the driver's
own claim about their position, and the coordinates checked are self-reported anyway,
so gating it only produced a split-brain state — the app showing ARRIVED while the
server stayed WAITING. Live-location freshness is still required.

`POST /trip/start` keeps the threshold, because that is where the metered fare begins,
and returns `PICKUP_TOO_FAR` when it fires.

## Sessions

Driver login is **single-session**: issuing a token revokes every previous session for
that driver. Logging in on a second device invalidates the first, whose next request
fails authentication — that failure is the signal to log out locally. Previously both
sessions stayed valid and two devices posted location for the same driver.

## `GET /ws?trip_id=<uuid>`

**Auth order** (see **`internal/ws/handler.go`** — **`ServeWsWithAuth`**):

1. Read **`X-Telegram-Init-Data`** header, or query **`init_data`** if the header is empty.
2. If initData is **non-empty**: verify with **driver** bot token, then **rider** bot token; resolve user + role.
3. **Else** read a bearer token from **`Authorization: Bearer`** or query **`?access_token=`**: tried first as a **driver OTP session token**, then as a **native rider JWT**. The query token remains available in hardened mode because browser/Flutter WebSocket APIs may not support custom upgrade headers.
4. **Else** if **`ENABLE_DRIVER_ID_HEADER`** is **true**: require **`X-Driver-Id`** and resolve an **approved** driver (same rules as HTTP).
5. **Else**: **401** `missing init data`.

> **Native driver apps:** when `ENABLE_DRIVER_ID_HEADER` is off (hardened production), `X-Driver-Id` on the upgrade request is ignored and the connection gets **401**. Connect as
> `wss://<host>/ws?trip_id=<uuid>&access_token=<driver bearer token>` (or set the `Authorization` header if your WebSocket client supports it).
>
> A plain HTTP `GET` (no `Connection: Upgrade`) returns **400** with `websocket: the client is not using the websocket protocol` — use a real WebSocket client, not Dio/`http.get`.

Then **`AuthorizeTripAccess`**: only the **assigned driver** or the **rider** for that trip may subscribe.

**Wire format:** Messages are **JSON text frames** with shape **`internal/ws.Event`**:

```json
{
  "type": "string",
  "trip_id": "string",
  "trip_status": "string",
  "emitted_at": "RFC3339",
  "payload": {}
}
```

`trip_id` is duplicated on the object for convenience; **`BroadcastToTrip`** sets it if omitted.

**Event `type` values clients should handle** (non-exhaustive; tolerate unknown types):

| `type` | Notes |
|--------|--------|
| **`trip_started`** | Payload includes `trip_status`, `distance_m`, `distance_km`, `fare`. |
| **`trip_arrived`** | Driver at pickup. |
| **`trip_finished`** | Payload includes `distance_m`, `distance_km`, `fare`, `fare_amount`. |
| **`trip_cancelled`** | Payload includes `by`: `"driver"` or `"rider"` (map shape). |
| **`driver_location_update`** | During **`STARTED`**: payload may include `lat`, `lng`, `distance_km`, `fare`. |

Connection lifecycle: server sends **ping** frames on an interval; clients should respond to **pong** (standard WebSocket). Inbound client messages are read but not interpreted (keep-alive / close only).

**Example**

```bash
# Browser / tool that supports WebSocket; initData from Telegram WebApp
curl -sS -H "Connection: Upgrade" -H "Upgrade: websocket" \
  -H "X-Telegram-Init-Data: <initData>" \
  "$BASE/ws?trip_id=TRIP_UUID"
```

(Use a real WebSocket client in production; `curl` is illustrative only.)

## `GET /ws/driver-dispatch`

Driver-only socket that pokes the client when the dispatch queue changes, so the app can refetch `GET /driver/available-requests` immediately instead of polling.

**Auth:** same middleware chain as other driver HTTP routes (`TryDriverIDHeader` → `TryDriverBearerAuth` → `RequireDriverAuth`). In hardened deployments (`ENABLE_DRIVER_ID_HEADER=false`) the `X-Driver-Id` header is ignored, so attach the driver bearer token:

```text
wss://<host>/ws/driver-dispatch?access_token=<driver bearer token>
```

`Authorization: Bearer` / `X-Driver-Session` headers also work when the WebSocket client can set them. Without a valid token the upgrade request returns **401** `driver auth required`.

**Events** (JSON text frames):

| Message | When |
|---------|------|
| `{ "type": "hello" }` | On connect |
| `{ "type": "dispatch_changed", "emitted_at": "RFC3339" }` | An offer was created / taken / expired — refetch `available-requests` |
| `{ "type": "session_revoked" }` | A login on another device revoked this session; the socket closes right after. Sign out locally (HTTP calls will 401 `AUTH_SESSION_EXPIRED`). Sent on `GET /ws` trip sockets too. |

This socket is best-effort; treat it as a hint and keep the long-poll (`wait_sec=25`) as fallback.

---

## Related

- **`docs/AUTH.md`** — full auth matrix and security notes.
- **`docs/DRIVER_HTTP_API_HANDOFF.md`** — single-page route table and verification checklist for backend / Flutter parity.
- **`README.md`** — deployment, `ENABLE_DRIVER_HTTP_LIVE_LOCATION`, and Mini App URLs.
