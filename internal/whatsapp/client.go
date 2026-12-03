package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/GuiVSR/zapper/internal/store"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// ErrAlreadyConnected is returned when a QR code is requested but the client is
// already authenticated and online.
var ErrAlreadyConnected = errors.New("whatsapp client is already connected")

// accountJIDKey is the meta key under which the store remembers the JID of the
// account whose conversations it currently holds.
const accountJIDKey = "account_jid"

// IncomingMessage is a simplified, JSON-friendly view of a received message.
type IncomingMessage struct {
	ID        string    `json:"id"`
	Chat      string    `json:"chat"`
	Sender    string    `json:"sender"`
	FromMe    bool      `json:"from_me"`
	IsGroup   bool      `json:"is_group"`
	Timestamp time.Time `json:"timestamp"`
	Type      string    `json:"type"`
	Text      string    `json:"text"`
}

// Client wraps a whatsmeow client and keeps a small in-memory buffer of
// recently received messages.
type Client struct {
	wac *whatsmeow.Client

	mu         sync.RWMutex
	connected  bool
	hasSession bool
	loggedOut  bool
	qrChan     <-chan whatsmeow.QRChannelItem

	qrReadyOnce sync.Once
	qrReadyCh   chan struct{}

	// convs is an optional conversation store. When set, live messages and
	// history-sync payloads are persisted to it.
	convs *store.Store

	// histMu serializes on-demand history sync requests and histCh carries the
	// on-demand results back to the request that triggered them.
	histMu sync.Mutex
	histCh chan *waHistorySync.HistorySync

	msgMu    sync.Mutex
	messages []IncomingMessage
	maxMsgs  int
}

// New creates a client backed by a SQLite session store at dbPath. The store
// persists the WhatsApp login so you only need to scan the QR code once.
func New(dbPath string, convs *store.Store) (*Client, error) {
	dsn := fmt.Sprintf("file:%s?_foreign_keys=on", dbPath)
	container, err := sqlstore.New(context.Background(), "sqlite3", dsn, nil)
	if err != nil {
		return nil, fmt.Errorf("open session store: %w", err)
	}

	device, err := container.GetFirstDevice(context.Background())
	if err != nil {
		return nil, fmt.Errorf("load device: %w", err)
	}

	c := &Client{
		wac:        whatsmeow.NewClient(device, nil),
		hasSession: device.ID != nil,
		maxMsgs:    100,
		qrReadyCh:  make(chan struct{}),
		convs:      convs,
		histCh:     make(chan *waHistorySync.HistorySync, 1),
	}
	c.registerHandlers()
	if c.convs != nil && device.ID != nil {
		c.noteAccount(device.ID.String())
	}
	return c, nil
}

func (c *Client) registerHandlers() {
	c.wac.AddEventHandler(func(evt interface{}) {
		switch v := evt.(type) {
		case *events.Connected:
			c.mu.Lock()
			c.connected = true
			c.mu.Unlock()
		case *events.Disconnected:
			c.mu.Lock()
			c.connected = false
			c.mu.Unlock()
		case *events.LoggedOut:
			c.mu.Lock()
			c.connected = false
			c.hasSession = false
			c.loggedOut = true
			c.mu.Unlock()
			log.Printf("whatsapp: logged out (device removed from phone) — session cleared; restart or re-link to reconnect")
		case *events.QR:
			c.qrReadyOnce.Do(func() { close(c.qrReadyCh) })
		case *events.PairSuccess:
			c.noteAccount(v.ID.String())
		case *events.Message:
			c.recordMessage(v)
		case *events.HistorySync:
			c.persistHistorySync(v.Data)
			if v.Data != nil && v.Data.GetSyncType() == waHistorySync.HistorySync_ON_DEMAND {
				select {
				case c.histCh <- v.Data:
				default:
				}
			}
		}
	})
}

// noteAccount records that the conversation store now holds data for account
// jid, wiping it first if it previously held a different account's data. It is
// called both at startup (for an existing session) and when a device is linked.
// Remote logout and normal shutdown intentionally do not call it, so they
// preserve the store.
func (c *Client) noteAccount(jid string) {
	if c.convs == nil || jid == "" {
		return
	}
	prev, err := c.convs.GetMeta(accountJIDKey)
	if err != nil {
		log.Printf("whatsapp: read account jid: %v", err)
		return
	}
	if prev != "" && prev != jid {
		log.Printf("whatsapp: account changed (%s -> %s); wiping conversation store", prev, jid)
		if err := c.convs.Wipe(); err != nil {
			log.Printf("whatsapp: wipe conversation store: %v", err)
			return
		}
	}
	if err := c.convs.SetMeta(accountJIDKey, jid); err != nil {
		log.Printf("whatsapp: store account jid: %v", err)
	}
}

func (c *Client) recordMessage(evt *events.Message) {
	msg := IncomingMessage{
		ID:        evt.Info.ID,
		Chat:      evt.Info.Chat.String(),
		Sender:    evt.Info.Sender.String(),
		FromMe:    evt.Info.IsFromMe,
		IsGroup:   evt.Info.IsGroup,
		Timestamp: evt.Info.Timestamp,
		Type:      evt.Info.Type,
		Text:      messageText(evt.Message),
	}

	c.msgMu.Lock()
	c.messages = append(c.messages, msg)
	if len(c.messages) > c.maxMsgs {
		c.messages = c.messages[len(c.messages)-c.maxMsgs:]
	}
	c.msgMu.Unlock()

	if c.convs != nil {
		_ = c.convs.SaveMessage(store.Message{
			ID:        msg.ID,
			Chat:      msg.Chat,
			Sender:    msg.Sender,
			FromMe:    msg.FromMe,
			IsGroup:   msg.IsGroup,
			Timestamp: msg.Timestamp.Unix(),
			Type:      msg.Type,
			Text:      msg.Text,
		})
	}
}

// messageText extracts a human-readable string from a WhatsApp protobuf message.
func messageText(msg *waE2E.Message) string {
	if msg == nil {
		return ""
	}
	if text := msg.GetConversation(); text != "" {
		return text
	}
	if ext := msg.GetExtendedTextMessage(); ext != nil {
		return ext.GetText()
	}
	return ""
}

// messageType derives a short type label from a WhatsApp protobuf message.
func messageType(msg *waE2E.Message) string {
	if msg == nil {
		return "unknown"
	}
	switch {
	case msg.GetConversation() != "" || msg.GetExtendedTextMessage() != nil:
		return "text"
	case msg.GetImageMessage() != nil:
		return "image"
	case msg.GetVideoMessage() != nil:
		return "video"
	case msg.GetAudioMessage() != nil:
		return "audio"
	case msg.GetDocumentMessage() != nil:
		return "document"
	case msg.GetStickerMessage() != nil:
		return "sticker"
	case msg.GetLocationMessage() != nil:
		return "location"
	case msg.GetContactMessage() != nil:
		return "contact"
	default:
		return "other"
	}
}

// webMessageToStore converts a history-sync WebMessageInfo into a store.Message.
func webMessageToStore(chatJID string, webMsg *waWeb.WebMessageInfo) store.Message {
	if webMsg == nil {
		return store.Message{}
	}
	key := webMsg.GetKey()
	if key == nil {
		return store.Message{}
	}
	fromMe := key.GetFromMe()
	sender := ""
	if !fromMe {
		if p := key.GetParticipant(); p != "" {
			sender = p
		} else {
			sender = key.GetRemoteJID()
		}
	}
	msg := webMsg.GetMessage()
	return store.Message{
		ID:        key.GetID(),
		Chat:      chatJID,
		Sender:    sender,
		FromMe:    fromMe,
		IsGroup:   strings.HasSuffix(chatJID, "@g.us"),
		Timestamp: int64(webMsg.GetMessageTimestamp()),
		Type:      messageType(msg),
		Text:      messageText(msg),
	}
}

// persistHistorySync stores all conversations and messages in a history-sync
// payload and returns the number of messages stored.
func (c *Client) persistHistorySync(hs *waHistorySync.HistorySync) int {
	if hs == nil || c.convs == nil {
		return 0
	}
	stored := 0
	for _, conv := range hs.GetConversations() {
		chatJID := conv.GetID()
		if chatJID == "" {
			chatJID = conv.GetNewJID()
		}
		if chatJID == "" {
			continue
		}
		name := conv.GetName()
		var maxTs int64
		for _, hsm := range conv.GetMessages() {
			m := webMessageToStore(chatJID, hsm.GetMessage())
			if m.ID == "" {
				continue
			}
			if m.Timestamp > maxTs {
				maxTs = m.Timestamp
			}
			if err := c.convs.SaveMessage(m); err == nil {
				stored++
			}
		}
		_ = c.convs.SaveConversation(store.Conversation{Chat: chatJID, Name: name, LastActivity: maxTs})
	}
	return stored
}

// FetchHistory requests older message history for the given chat via an
// on-demand history sync, then stores the result. count is how many messages
// to request (whatsmeow recommends 50). It blocks until the response arrives
// and is persisted, or ctx is done.
func (c *Client) FetchHistory(ctx context.Context, chatJID string, count int) (int, error) {
	if c.convs == nil {
		return 0, errors.New("no conversation store attached")
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return 0, fmt.Errorf("parse chat jid: %w", err)
	}
	oldest, err := c.convs.OldestMessage(chatJID)
	if err != nil {
		return 0, fmt.Errorf("find oldest message: %w", err)
	}
	if oldest == nil {
		return 0, errors.New("no stored messages for chat; cannot determine sync cursor")
	}

	c.histMu.Lock()
	defer c.histMu.Unlock()

	// Drain any stale on-demand result left from a previous call.
	select {
	case <-c.histCh:
	default:
	}

	cursor := &types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:     chat,
			IsFromMe: oldest.FromMe,
			IsGroup:  oldest.IsGroup,
		},
		ID:        types.MessageID(oldest.ID),
		Timestamp: time.Unix(oldest.Timestamp, 0),
	}
	if _, err := c.wac.SendPeerMessage(ctx, c.wac.BuildHistorySyncRequest(cursor, count)); err != nil {
		return 0, fmt.Errorf("send history sync request: %w", err)
	}

	select {
	case data := <-c.histCh:
		return c.persistHistorySync(data), nil
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-time.After(30 * time.Second):
		return 0, errors.New("timed out waiting for history sync response")
	}
}

// Connect starts the WhatsApp connection. If no session is stored it begins the
// QR pairing flow; otherwise it reconnects using the saved device.
func (c *Client) Connect() error {
	if c.hasSession {
		return c.wac.Connect()
	}

	ch, err := c.wac.GetQRChannel(context.Background())
	if err != nil {
		return fmt.Errorf("get qr channel: %w", err)
	}
	c.mu.Lock()
	c.qrChan = ch
	c.mu.Unlock()
	return c.wac.Connect()
}

// HasSession reports whether a device session is already stored locally.
func (c *Client) HasSession() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.hasSession
}

// LoggedOut reports whether the device has been unpaired from the phone
// (e.g. removed from Linked Devices). Once true, the local session is gone
// and the client must be re-linked before it can connect again.
func (c *Client) LoggedOut() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.loggedOut
}

// IsConnected reports whether the client is currently authenticated and online.
func (c *Client) IsConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.connected
}

// LoginQR waits for and returns the next QR pairing code. It must only be used
// when there is no saved session. The ctx controls how long to wait.
func (c *Client) LoginQR(ctx context.Context) (string, error) {
	c.mu.RLock()
	ch := c.qrChan
	c.mu.RUnlock()

	if ch == nil {
		return "", errors.New("qr channel not initialized; call Connect first")
	}

	select {
	case evt, ok := <-ch:
		if !ok {
			return "", errors.New("qr channel closed")
		}
		if evt.Event == "code" {
			return evt.Code, nil
		}
		return "", fmt.Errorf("unexpected qr event: %s", evt.Event)
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// PairPhone generates a phone-number pairing code (an 8-character code like
// "ABCD-EFGH") that can be used to link a device without scanning a QR code.
// The phone number must be in full international format (e.g. "+15551234567").
func (c *Client) PairPhone(ctx context.Context, phone string) (string, error) {
	// The pairing code must be requested after the login websocket has delivered
	// its first QR code; otherwise the server rejects it. Wait for that here.
	select {
	case <-c.qrReadyCh:
	case <-time.After(10 * time.Second):
		// Fall through and try anyway; the server may still accept it.
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return c.wac.PairPhone(ctx, phone, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
}

// Messages returns the most recent `limit` buffered messages.
func (c *Client) Messages(limit int) []IncomingMessage {
	c.msgMu.Lock()
	defer c.msgMu.Unlock()
	if limit <= 0 || limit > len(c.messages) {
		limit = len(c.messages)
	}
	out := make([]IncomingMessage, limit)
	copy(out, c.messages[len(c.messages)-limit:])
	return out
}

// Close disconnects the underlying client.
func (c *Client) Close() {
	if c.wac != nil {
		c.wac.Disconnect()
	}
}
