package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	_ "github.com/mattn/go-sqlite3" // register the "sqlite3" database/sql driver
	"github.com/mdp/qrterminal/v3"
	"github.com/skip2/go-qrcode"

	"github.com/GuiVSR/zapper/internal/store"
	"github.com/GuiVSR/zapper/internal/whatsapp"
)

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "3000"
	}

	dbPath := os.Getenv("WHATSAPP_DB")
	if dbPath == "" {
		dbPath = "whatsapp.db"
	}

	convPath := os.Getenv("CONVERSATIONS_DB")
	if convPath == "" {
		convPath = "conversations.db"
	}
	convs, err := store.Open(convPath)
	if err != nil {
		log.Fatalf("init conversations store: %v", err)
	}
	defer convs.Close()

	wa, err := whatsapp.New(dbPath, convs)
	if err != nil {
		log.Fatalf("init whatsapp: %v", err)
	}
	defer wa.Close()

	if err := wa.Connect(); err != nil {
		log.Printf("initial connect error: %v", err)
	}

	if wa.HasSession() {
		log.Printf("Existing session found — reconnecting automatically.")
	} else {
		log.Printf("No session found — scan a QR code with:")
		log.Printf("    curl http://localhost:%s/auth/qr", port)
	}

	mux := http.NewServeMux()

	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"connected":   wa.IsConnected(),
			"has_session": wa.HasSession(),
			"logged_out":  wa.LoggedOut(),
		})
	})

	mux.HandleFunc("GET /auth/qr", func(w http.ResponseWriter, r *http.Request) {
		code, ok := qrCode(w, r, wa)
		if !ok {
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		qrterminal.Generate(code, qrterminal.M, w)
	})

	mux.HandleFunc("GET /auth/qr.png", func(w http.ResponseWriter, r *http.Request) {
		code, ok := qrCode(w, r, wa)
		if !ok {
			return
		}
		png, err := qrcode.Encode(code, qrcode.Medium, 256)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(png)
	})

	mux.HandleFunc("POST /auth/pair", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case wa.IsConnected():
			writeJSON(w, map[string]any{
				"status":  "connected",
				"message": "Already connected — no pairing code needed.",
			})
			return
		case wa.HasSession():
			writeJSON(w, map[string]any{
				"status":  "reconnecting",
				"message": "Session already linked; reconnecting. Check /status.",
			})
			return
		}

		var req struct {
			Phone string `json:"phone"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
		if req.Phone == "" {
			http.Error(w, "phone is required (international format, e.g. +15551234567)", http.StatusBadRequest)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()

		code, err := wa.PairPhone(ctx, req.Phone)
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, map[string]any{
			"code":    code,
			"message": "On your phone: WhatsApp → Settings → Linked Devices → Link with phone number instead, then enter this code (or approve the push notification).",
		})
	})

	mux.HandleFunc("GET /messages", func(w http.ResponseWriter, r *http.Request) {
		limit := 10
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				limit = n
			}
		}
		writeJSON(w, map[string]any{
			"messages": wa.Messages(limit),
		})
	})

	// GET /conversations lists every known chat (JID, name, last activity),
	// most recently active first. Use the JIDs here as the `users` input to
	// POST /messages/last.
	mux.HandleFunc("GET /conversations", func(w http.ResponseWriter, r *http.Request) {
		chats, err := convs.ListConversations()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if chats == nil {
			chats = []store.Conversation{}
		}
		writeJSON(w, map[string]any{
			"count":         len(chats),
			"conversations": chats,
		})
	})

	// POST /messages/range returns messages stored locally whose timestamp
	// falls within [from, to], optionally filtered to a single chat.
	mux.HandleFunc("POST /messages/range", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Chat string `json:"chat"`
			From string `json:"from"`
			To   string `json:"to"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
		from, to, ok := parseRange(w, req.From, req.To)
		if !ok {
			return
		}
		msgs, err := convs.MessagesBetween(req.Chat, from, to, 0)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{
			"count":    len(msgs),
			"messages": msgs,
		})
	})

	// POST /messages/last returns the most recent messages (up to `limit`) for
	// each chat JID in `users`, read from the local store. Newest first.
	mux.HandleFunc("POST /messages/last", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Users []string `json:"users"`
			Limit int      `json:"limit"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
		if len(req.Users) == 0 {
			http.Error(w, "users is required (list of chat JIDs)", http.StatusBadRequest)
			return
		}
		if req.Limit <= 0 {
			req.Limit = 50
		}
		type userMessages struct {
			User     string          `json:"user"`
			Count    int             `json:"count"`
			Messages []store.Message `json:"messages"`
		}
		results := make([]userMessages, 0, len(req.Users))
		for _, u := range req.Users {
			msgs, err := convs.LastMessages(u, req.Limit)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if msgs == nil {
				msgs = []store.Message{}
			}
			results = append(results, userMessages{User: u, Count: len(msgs), Messages: msgs})
		}
		writeJSON(w, map[string]any{
			"limit":   req.Limit,
			"results": results,
		})
	})

	// POST /messages/download requests older history for one chat from WhatsApp
	// (on-demand history sync) and stores it. This is the only network fetch
	// WhatsApp supports; it pages backwards from the oldest known message.
	mux.HandleFunc("POST /messages/download", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Chat  string `json:"chat"`
			Count int    `json:"count"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
		if req.Chat == "" {
			http.Error(w, "chat is required (JID, e.g. 123456789@s.whatsapp.net)", http.StatusBadRequest)
			return
		}
		if req.Count <= 0 {
			req.Count = 50
		}
		ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
		defer cancel()
		n, err := wa.FetchHistory(ctx, req.Chat, req.Count)
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, map[string]any{
			"chat":   req.Chat,
			"stored": n,
		})
	})

	// PATCH /conversations/refresh re-downloads older history for every locally
	// known chat whose last activity falls within [from, to].
	mux.HandleFunc("PATCH /conversations/refresh", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			From  string `json:"from"`
			To    string `json:"to"`
			Count int    `json:"count"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
		from, to, ok := parseRange(w, req.From, req.To)
		if !ok {
			return
		}
		if req.Count <= 0 {
			req.Count = 50
		}
		chats, err := convs.ConversationsActiveBetween(from, to)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var refreshed []string
		var errs []string
		for _, ch := range chats {
			ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
			_, err := wa.FetchHistory(ctx, ch.Chat, req.Count)
			cancel()
			if err != nil {
				errs = append(errs, ch.Chat+": "+err.Error())
			} else {
				refreshed = append(refreshed, ch.Chat)
			}
		}
		writeJSON(w, map[string]any{
			"refreshed": refreshed,
			"errors":    errs,
		})
	})

	log.Printf("listening on :%s", port)
	if err := http.ListenAndServe(":"+port, mux); err != nil {
		log.Fatal(err)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("write json: %v", err)
	}
}

// parseRange parses RFC3339 from/to strings and writes a 400 response if they
// are invalid or out of order.
func parseRange(w http.ResponseWriter, fromStr, toStr string) (time.Time, time.Time, bool) {
	from, err := time.Parse(time.RFC3339, fromStr)
	if err != nil {
		http.Error(w, "from must be RFC3339 (e.g. 2026-12-01T00:00:00Z)", http.StatusBadRequest)
		return time.Time{}, time.Time{}, false
	}
	to, err := time.Parse(time.RFC3339, toStr)
	if err != nil {
		http.Error(w, "to must be RFC3339 (e.g. 2026-12-02T00:00:00Z)", http.StatusBadRequest)
		return time.Time{}, time.Time{}, false
	}
	if to.Before(from) {
		http.Error(w, "to must not be before from", http.StatusBadRequest)
		return time.Time{}, time.Time{}, false
	}
	return from, to, true
}

// qrCode returns the next QR pairing code, writing a JSON status response and
// returning false if the client is already connected, has a saved session, or
// the QR code could not be fetched.
func qrCode(w http.ResponseWriter, r *http.Request, wa *whatsapp.Client) (string, bool) {
	switch {
	case wa.IsConnected():
		writeJSON(w, map[string]any{
			"status":  "connected",
			"message": "Already connected — no QR code needed.",
		})
		return "", false
	case wa.HasSession():
		writeJSON(w, map[string]any{
			"status":  "reconnecting",
			"message": "Session already linked; reconnecting. Check /status.",
		})
		return "", false
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	code, err := wa.LoginQR(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return "", false
	}
	return code, true
}
