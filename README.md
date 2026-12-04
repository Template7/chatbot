# Template7 Chatbot

The in-app AI assistant for [Template7](https://github.com/Template7). It answers questions about the signed-in user's wallets, history and deposit/withdraw requests, and it prepares transfers and requests for the user to confirm. It runs on Claude (`claude-opus-5-5` by default) through the Anthropic Go SDK.

```
browser ──/chat──▶ chatbot ──▶ Claude API
   │                  │
   │                  └──(user's own token)──▶ backend /api/v1/...  (read only)
   └──(user confirms a draft)──▶ backend /api/v1/transfer, .../deposit-requests, ...
```

## Safety model

- **No privileges of its own.** The chatbot has no database or admin credentials. Every backend call carries the end user's own access token, so the assistant can only see what that user can see in the app.
- **It never moves money.** The model reads data and *drafts* actions. A draft is streamed to the app, which shows it with Confirm and Discard buttons. Only the user's confirmation sends the real request, from the app, with an idempotency key.
- **Drafts are checked before they're shown.** The wallet must belong to the user, the currency must be supported, the amount must follow the backend's rules (decimal places per currency, upper limit), and transfers and withdrawals must be covered by the balance. Bad drafts go back to the model as errors, so it can fix them or ask the user.
- **Limits.** Each message is capped at 4,000 characters, each user is rate limited, each turn is capped at 8 model calls, and each conversation handles one message at a time.

## API

Every request needs `Authorization: Bearer <access token>`: the same token the app uses for the backend. The chatbot checks it against `GET /api/v1/me` on every request.

### `POST /chat/v1/messages`

```json
{ "conversationId": "optional, omit to start a new one", "message": "how much usd do I have?" }
```

The reply is a `text/event-stream`:

| event | data | meaning |
|---|---|---|
| `conversation` | `{"conversationId": "..."}` | Always first. Send this id with the next message. |
| `text` | `{"type":"text","text":"..."}` | A chunk of the reply. Append chunks in order. |
| `tool` | `{"type":"tool","tool":"list_wallets"}` | The assistant is looking something up (for a status line). |
| `draft` | `{"type":"draft","id","kind","fromWalletId","toWalletId","walletId","currency","amount","note"}` | A proposed action: render Confirm/Discard. |
| `done` | `{}` | The turn finished. |
| `error` | `{"error": "..."}` | The turn failed. The message can be shown to the user. The conversation stays as it was before this message. |

What the app sends when the user confirms a draft:

| `kind` | request |
|---|---|
| `transfer` | `POST /api/v1/transfer` `{fromWalletId, toWalletId, currency, amount, note}` |
| `deposit` | `POST /api/v1/wallets/{walletId}/deposit-requests` `{currency, amount, note}` |
| `withdraw` | `POST /api/v1/wallets/{walletId}/withdraw-requests` `{currency, amount, note}` |

Errors before the stream starts are JSON `{"error": "..."}`, with one of these statuses:

| status | cause |
|---|---|
| 400 | Bad body. |
| 401 | Missing or rejected token. |
| 404 | Unknown conversation, or one that belongs to someone else. |
| 409 | The conversation is still answering. |
| 429 | Rate limited. |
| 502 | Backend unreachable. |

### `DELETE /chat/v1/conversations/{id}`

Forgets a conversation. Returns `204`.

### `GET /healthz`, `GET /readyz`

Liveness and readiness. They always return `200`.

## Tools the model has

| tool | backend call |
|---|---|
| `list_wallets` | `GET /api/v1/me/wallets` |
| `get_wallet_history` | `GET /api/v1/wallets/{id}/history` |
| `list_requests` | `GET /api/v1/me/{deposit,withdraw}-requests` |
| `draft_transfer`, `draft_deposit_request`, `draft_withdraw_request` | checks only (`GET /api/v1/me/wallets`); nothing is sent |

Tools are declared with `strict: true`, and their input is decoded strictly (unknown fields are rejected).

## Run locally

You need Go 1.27 and a running backend (see the backend README; it listens on `localhost:18080` by default).

```sh
ant auth login            # or: export ANTHROPIC_API_KEY=...
go run ./cmd/chatbot      # listens on :8090
```

Try it with a user token:

```sh
TOKEN=$(curl -s localhost:18080/api/v1/login/native -H 'content-type: application/json' \
  -d '{"username":"<user>","password":"<password>"}' | jq -r .data.accessToken)
curl -N localhost:8090/chat/v1/messages -H "Authorization: Bearer $TOKEN" \
  -d '{"message":"What wallets do I have?"}'
```

Docker:

```sh
docker build -t template7-chatbot .
docker run --rm -p 8090:8090 -e ANTHROPIC_API_KEY -e BACKEND_URL=http://host.docker.internal:18080 template7-chatbot
```

## Configuration

| env | default | |
|---|---|---|
| `ANTHROPIC_API_KEY` | none | API key. Not needed after `ant auth login` on a dev machine. |
| `BACKEND_URL` | `http://localhost:18080` | Backend base URL. |
| `LISTEN_ADDR` | `:8090` | Address to listen on. |
| `CHAT_MODEL` | `claude-opus-5-5` | Claude model. |
| `CHAT_EFFORT` | `low` | `low` / `medium` / `high` / `xhigh` / `max`. `low` keeps chat fast and cheap. |
| `CHAT_MAX_STEPS` | `8` | Model calls per message (tool loop limit). |
| `CHAT_RATE_PER_MINUTE` | `10` | Messages per user per minute. `0` turns the limit off. |
| `CHAT_IDLE_MINUTES` | `60` | Forget a conversation after this long without messages. |
| `CHAT_MAX_CONVERSATIONS` | `5` | Conversations kept per user. The oldest is dropped. |

Model requests stream, cache the system prompt, tools and history, and enable server-side refusal fallbacks (`fallbacks: "default"`, beta `server-side-fallback-2026-07-01`).

## Limitations / next steps

- Conversations and rate limits live in memory, so run **one replica** for now. Moving them to Redis allows more replicas.
- There's no chat UI yet. The frontend needs a chat panel that renders `draft` events, plus a `/chat` proxy in Vite and nginx.
- There's no Helm chart yet. It belongs in the deployment repo next to the backend's.

## Development

```sh
go test -race ./...
go vet ./...
```

The tests use a scripted fake model and a fake backend, so they need no API key.

## License

MIT
