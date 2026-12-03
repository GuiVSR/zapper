# Zapper (Go)

A minimal WhatsApp client written in Go, built on [`go.mau.fi/whatsmeow`](https://github.com/tulir/whatsmeow). It connects to WhatsApp via QR code (Linked Devices) and exposes a small HTTP API to check status and read recent messages.

This is the fresh-start rewrite of the original TypeScript app. It currently does two things: **auth** and **read the latest messages**. Everything else (LLM drafting, transcription, DB logging, frontend) can be layered back on top.

---

## Requirements

- Go 1.22+ (tested on 1.27)
- A WhatsApp account with multi-device / Linked Devices enabled
- A C compiler (`gcc`) — required for the SQLite session store

---

## Install & build

```bash
go build -o zapper .
```

Or run directly without a binary:

```bash
go run .
```

---

## Usage

Start the server:

```bash
./zapper
```

The server listens on port `3000` by default (override with the `PORT` env var).

### 1. Authenticate

If no session is stored, scan the QR code:

```bash
curl http://localhost:3000/auth/qr
```

This prints a QR code directly in your terminal. Scan it with:

> WhatsApp → Settings → Linked Devices → Link a Device

The session is saved to `whatsapp.db`, so you only scan once. To re-pair later, delete `whatsapp.db` and restart.

### 2. Check status

```bash
curl http://localhost:3000/status
```

```json
{"connected":true,"has_session":true}
```

### 3. Read the latest messages

```bash
curl http://localhost:3000/messages
```

Returns the 10 most recent received messages (default). Use `?limit=N` to change the count:

```bash
curl "http://localhost:3000/messages?limit=5"
```

```json
{
  "messages": [
    {
      "id": "3EB0...",
      "chat": "5511999999999@c.us",
      "sender": "5511999999999@c.us",
      "from_me": false,
      "is_group": false,
      "timestamp": "2026-12-02T15:30:00Z",
      "type": "text",
      "text": "hello"
    }
  ]
}
```

> Messages are buffered in memory while the server is running (last 100). They are *not* persisted — fetch history from WhatsApp or a database if you need durable storage.

---

## Endpoints

| Method | Path | Description |
|---|---|---|
| `GET` | `/status` | Connection + session status |
| `GET` | `/auth/qr` | ASCII QR code to link a device |
| `GET` | `/messages?limit=N` | Last N received messages (JSON) |

---

## Configuration

| Env var | Default | Description |
|---|---|---|
| `PORT` | `3000` | HTTP listen port |
| `WHATSAPP_DB` | `whatsapp.db` | SQLite file for the WhatsApp session |

---

## Project structure

```
zapper/
├── main.go                       # HTTP server + endpoints
├── internal/
│   └── whatsapp/
│       └── client.go             # whatsmeow wrapper + message buffer
├── go.mod
└── go.sum
```

---

## Documentation

- **whatsmeow (the WhatsApp library)** — full API docs at <https://pkg.go.dev/go.mau.fi/whatsmeow>
- **Working examples** — the whatsmeow repo ships `mdtest` (QR login + message dump) and `echobot` (auto-reply): <https://github.com/tulir/whatsmeow/tree/main/examples>

---

## Important caveats

- whatsmeow uses WhatsApp's **unofficial** web protocol. Like the old `whatsapp-web.js` version, there is a (low) risk of account ban — use a number you don't mind losing.
- The only **official** way to interact with WhatsApp programmatically is the [WhatsApp Business Cloud API](https://developers.facebook.com/docs/whatsapp/cloud-api), which works fine from Go but requires a Meta Business account, a dedicated number, and approval.
- If the session stops working (`connected: false` after a restart), delete `whatsapp.db` and re-scan.
