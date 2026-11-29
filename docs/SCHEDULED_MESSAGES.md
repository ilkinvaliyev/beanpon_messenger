# Scheduled messages ("Mesajı planla", Premium, 2026-11-29)

`handlers/scheduled_message_handler.go` + `models/scheduled_message.go`; table `scheduled_messages`
(Laravel migration `2026_11_29_500000`). A Premium (`users.is_verified`) sender writes a DM text now
and the server sends it at `send_at`. Text only (media uploads are not kept alive that long).

## API (JWT, `/api/v1`; refusals `{success:false, code}`)

- `GET /messages/scheduled?receiver_id=` → `{success, data:[{id, receiver_id, text, send_at, status
  (pending|failed), fail_reason, reply_to_message_id, created_at}], meta:{max}}` — my own rows, soonest first.
- `POST /messages/scheduled {receiver_id, text, send_at (RFC 3339), reply_to_message_id?}` → 201 `{data}`.
  PREMIUM_REQUIRED 403 · TEXT_INVALID / SCHEDULE_INVALID (1 min … 30 days ahead) / SCHEDULE_LIMIT
  (+`max` 50) 422 · BLOCKED 403 · NOT_FOUND 404 (hidden mode). The limit is counted under
  `pg_advisory_xact_lock(7320, sender)`.
- `PUT /messages/scheduled/:id {text?, send_at?}` — a new time needs Premium and puts a failed row back
  in the queue; a failed row changes only together with a new time. SENDING 409, NOT_FOUND 404.
- `DELETE /messages/scheduled/:id` (pending / failed; SENDING 409).
- `POST /messages/scheduled/:id/send-now` — claims the row and sends it at once (409 + code on a refusal).

## Worker (every 15 s, started from `main.go`)

- A row left `sending` for 5 min goes back to pending (its id makes a resend a duplicate).
- Due pending rows are claimed with `UPDATE … WHERE id IN (… FOR UPDATE SKIP LOCKED) RETURNING *`
  (safe with several instances) and sent through `MessageHandler.SendMessage` itself (in-process,
  `sendAs`) with `client_message_id` = the row id — so every DM gate applies (block, hidden mode, spam
  bans, conversation permission, push, chat streak, WS echo to both sides).
- 2xx → `sent` (+ `message_id`) and WS `scheduled_message_sent {id, receiver_id, message_id}` to the sender.
- 403 / 404 / 429 / 400 / 409 → `failed` (`NOT_ALLOWED` / `NOT_FOUND` / `RESTRICTED` / `INVALID`) and WS
  `scheduled_message_failed {id, receiver_id, code}`.
- 5xx → retried a minute per attempt later, `SEND_FAILED` after 5 attempts; a deleted sender → `SENDER_GONE`.
- A lapsed Premium does not stop what is already waiting. The gateway already routes `/messages*` here.

Deploy: Laravel migration → messenger → apps.
