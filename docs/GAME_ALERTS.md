# Game alerts — "a table is looking for players"

Someone who does not open the app has no idea who is looking for players. A user switches a
bell on **per game** (off by default) and picks whose tables count: **everyone's** or only
**friends'** (both follow each other). They may also set **quiet hours** on their own clock.
`piokio_game` signals an open table that has been waiting; package `gamealert` decides who
hears of it and sends the push.

Games: `domino`, `pio`, `durak`, `chess`, `nard`, `mafia` (the lobby sources of piokio_game).

## User endpoints (JWT, `/api/v1`)

| Method | Path | Body | Notes |
|---|---|---|---|
| GET | `/game-alerts` | – | my settings |
| PUT | `/game-alerts/games/:game` | `{ "scope": "all" \| "friends" \| "off", "tz": "Asia/Baku" }` | `off` removes the subscription |
| PUT | `/game-alerts/quiet` | `{ "on": true, "from": 1380, "to": 540, "tz": "Asia/Baku" }` | minutes of the day on the user's clock; the window may cross midnight |

Every answer is the full settings object:

```json
{ "data": {
    "supported": ["domino", "pio", "durak", "chess", "nard", "mafia"],
    "games": { "durak": "friends", "mafia": "all" },
    "quiet": { "on": false, "from": 1380, "to": 540 }
} }
```

A game missing from `games` is off. `tz` is an IANA name sent with every write, so the stored
zone follows the device (daylight saving included). `503 ALERTS_UNAVAILABLE` = the tables are
not there yet — the apps hide the bell.

## piokio_game's signal

`POST /internal/game-alerts/seek` — NOT behind `X-Internal-Secret`; it carries its own signature
with the shared JWT secret (twin: piokio_game `alert/alert.go`):

```
X-Game-Ts:   <unix seconds>            (±90 s)
X-Game-Sign: base64url(HMAC-SHA256(secret, "galert1." + ts + "." + body))
{ "game": "durak", "code": "K7QDM", "uid": 123, "name": "aysel", "mode": "", "seats": 4, "taken": 1 }
```

piokio_game sends it once per table, after the table has waited 20 s in the public lobby.
Code-only and offline tables are never signalled.

## Who gets the push

Subscribers of that game, except: the host; a block either way; scope `friends` without a
mutual follow; inside their quiet hours; paused notifications (`user_notification_pauses`).

Limits per user: **one push per game per hour, five a day** (`game_alert_log`). Per table: one
announcement in 30 minutes, at most 300 people (friends first, then random).

Push data: `route: "game_table"`, `notification_type: "game_seek"`, `game`, `code`. The apps open
that game and join the table by its code; a table that is gone answers as any stale code does.
The text is rendered here in the user's language (7 languages, `text.go`).

## Tables (Laravel migration — see `MIGRATION_game_alerts.md`)

`game_alert_subs (user_id, game, scope)`, `game_alert_prefs (user_id, quiet_on, quiet_from,
quiet_to, tz)`, `game_alert_log (user_id, game, code, created_at)` — the log is trimmed hourly
(rows older than two days).

## Deploy order

Laravel migration → messenger → gateway (`/game-alerts*`) → piokio_game (`GAME_ALERT_URL`) → apps.
