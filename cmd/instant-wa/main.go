// Command instant-wa is a small HTTP wrapper around whatsmeow so Instant can
// treat a self-hosted WhatsApp session like the Evolution API provider.
package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

type config struct {
	port       string
	dbPath     string
	webhookURL string
	instanceID string
	apiKey     string
}

var (
	cfg       config
	client    *whatsmeow.Client
	stateMu   sync.Mutex
	lastQR    string
	qrExpiry  time.Time
	connected bool
	myJID     string
	nonDigit  = regexp.MustCompile(`\D`)
)

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// postWebhook delivers an event to Instant. It never blocks the client loop:
// failures are logged and retried twice.
func postWebhook(event string, data map[string]any) {
	if cfg.webhookURL == "" {
		return
	}
	payload := map[string]any{
		"event":       event,
		"instance_id": cfg.instanceID,
		"timestamp":   time.Now().Unix(),
		"data":        data,
	}
	body, _ := json.Marshal(payload)
	for attempt := 1; attempt <= 3; attempt++ {
		req, err := http.NewRequest("POST", cfg.webhookURL, bytes.NewReader(body))
		if err != nil {
			log.Printf("webhook build failed: %v", err)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err == nil && resp.StatusCode < 300 {
			resp.Body.Close()
			return
		}
		if resp != nil {
			resp.Body.Close()
		}
		log.Printf("webhook %s attempt %d failed: %v", event, attempt, err)
		time.Sleep(time.Duration(attempt) * time.Second)
	}
}

func messageText(m *waE2E.Message) (string, string) {
	if m == nil {
		return "", "unknown"
	}
	if t := m.GetConversation(); t != "" {
		return t, "text"
	}
	if e := m.GetExtendedTextMessage(); e != nil && e.GetText() != "" {
		return e.GetText(), "text"
	}
	if i := m.GetImageMessage(); i != nil {
		return i.GetCaption(), "image"
	}
	if v := m.GetVideoMessage(); v != nil {
		return v.GetCaption(), "video"
	}
	if a := m.GetAudioMessage(); a != nil {
		return "", "audio"
	}
	if d := m.GetDocumentMessage(); d != nil {
		return d.GetFileName(), "document"
	}
	return "", "other"
}

func handler(evt any) {
	switch v := evt.(type) {
	case *events.Message:
		text, kind := messageText(v.Message)
		to := ""
		if v.Info.IsFromMe {
			to = v.Info.Chat.String()
		}
		postWebhook("message", map[string]any{
			"id":        string(v.Info.ID),
			"from":      v.Info.Sender.String(),
			"to":        to,
			"body":      text,
			"type":      kind,
			"timestamp": v.Info.Timestamp.Unix(),
			"from_me":   v.Info.IsFromMe,
			"chat":      v.Info.Chat.String(),
			"push_name": v.Info.PushName,
		})
	case *events.Receipt:
		for _, id := range v.MessageIDs {
			postWebhook("message_ack", map[string]any{
				"id":     string(id),
				"status": string(v.Type),
			})
		}
	case *events.Connected:
		stateMu.Lock()
		connected = true
		if client.Store != nil && client.Store.ID != nil {
			myJID = client.Store.ID.String()
		}
		stateMu.Unlock()
		log.Printf("connected as %s", myJID)
		postWebhook("connection_update", map[string]any{"status": "connected", "jid": myJID})
	case *events.Disconnected:
		stateMu.Lock()
		connected = false
		stateMu.Unlock()
		log.Printf("disconnected")
		postWebhook("connection_update", map[string]any{"status": "disconnected"})
	case *events.LoggedOut:
		stateMu.Lock()
		connected = false
		myJID = ""
		stateMu.Unlock()
		postWebhook("connection_update", map[string]any{"status": "logged_out"})
	}
}

func authorized(r *http.Request) bool {
	if cfg.apiKey == "" {
		return true
	}
	return strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer")) == cfg.apiKey
}

func setup() error {
	ctx := context.Background()
	if err := os.MkdirAll(filepathDir(cfg.dbPath), 0o755); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)", cfg.dbPath))
	if err != nil {
		return err
	}
	container := sqlstore.NewWithDB(db, "sqlite3", waLog.Stdout("DB", "WARN", true))
	// NewWithDB wraps the connection but runs no migrations; without this the
	// first query fails with "no such table: whatsmeow_device".
	if err := container.Upgrade(ctx); err != nil {
		return fmt.Errorf("database upgrade: %w", err)
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return err
	}
	client = whatsmeow.NewClient(device, waLog.Stdout("WA", "INFO", true))
	client.AddEventHandler(handler)

	qrChan, err := client.GetQRChannel(ctx)
	if err != nil {
		return err
	}
	if err := client.Connect(); err != nil {
		return err
	}
	go func() {
		for item := range qrChan {
			switch item.Event {
			case "code":
				stateMu.Lock()
				lastQR = item.Code
				qrExpiry = time.Now().Add(60 * time.Second)
				stateMu.Unlock()
				// Written to shared storage so the QR can be rendered and scanned
				// without a terminal that can draw it.
				if f := os.Getenv("WA_QR_FILE"); f != "" {
					_ = os.WriteFile(f, []byte(item.Code), 0o644)
				}
				postWebhook("qr", map[string]any{"code": item.Code})
				log.Printf("QR ready (scan within 60s)")
			case "success":
				stateMu.Lock()
				lastQR = ""
				connected = true
				if f := os.Getenv("WA_QR_FILE"); f != "" {
					_ = os.Remove(f)
				}
				if client.Store != nil && client.Store.ID != nil {
					myJID = client.Store.ID.String()
				}
				stateMu.Unlock()
				log.Printf("pairing succeeded as %s", myJID)
			case "timeout":
				log.Printf("QR timed out")
			}
		}
	}()
	return nil
}

func filepathDir(p string) string {
	if i := strings.LastIndex(p, "/"); i > 0 {
		return p[:i]
	}
	return "."
}

func main() {
	cfg = config{
		port:       env("WA_PORT", "8088"),
		dbPath:     env("WA_DB", "wa.db"),
		webhookURL: env("INSTANT_WEBHOOK", ""),
		instanceID: env("INSTANT_INSTANCE_ID", ""),
		apiKey:     env("WA_API_KEY", ""),
	}
	log.SetFlags(log.LstdFlags | log.LUTC)
	if cfg.webhookURL == "" || cfg.instanceID == "" {
		log.Printf("WARNING: INSTANT_WEBHOOK / INSTANT_INSTANCE_ID not set - events will not reach Instant")
	}
	if err := setup(); err != nil {
		log.Fatalf("startup failed: %v", err)
	}

	mux := http.NewServeMux()

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			writeJSON(w, 401, map[string]any{"error": "unauthorized"})
			return
		}
		stateMu.Lock()
		c, jid, hasQR := connected, myJID, lastQR != "" && time.Now().Before(qrExpiry)
		stateMu.Unlock()
		status := "disconnected"
		if c {
			status = "connected"
		}
		writeJSON(w, 200, map[string]any{
			"status":      status,
			"connected":   c,
			"jid":         jid,
			"has_qr":      hasQR,
			"instance_id": cfg.instanceID,
			"logged_in":   client.Store != nil && client.Store.ID != nil,
		})
	})

	mux.HandleFunc("/qr", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			writeJSON(w, 401, map[string]any{"error": "unauthorized"})
			return
		}
		stateMu.Lock()
		code, exp := lastQR, qrExpiry
		stateMu.Unlock()
		if code == "" || time.Now().After(exp) {
			writeJSON(w, 404, map[string]any{"error": "no QR available - session may already be paired", "qr_code": ""})
			return
		}
		writeJSON(w, 200, map[string]any{"qr_code": code, "expires_at": exp.Format(time.RFC3339)})
	})

	mux.HandleFunc("/send", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			writeJSON(w, 401, map[string]any{"error": "unauthorized"})
			return
		}
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"error": "POST required"})
			return
		}
		var body struct {
			To      string `json:"to"`
			Message string `json:"message"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]any{"error": "invalid JSON"})
			return
		}
		digits := nonDigit.ReplaceAllString(body.To, "")
		if len(digits) < 8 || strings.TrimSpace(body.Message) == "" {
			writeJSON(w, 400, map[string]any{"error": "to (phone) and message are required"})
			return
		}
		if client.Store == nil || client.Store.ID == nil {
			writeJSON(w, 409, map[string]any{"error": "not paired yet - scan the QR first"})
			return
		}
		jid := types.NewJID(digits, types.DefaultUserServer)
		resp, err := client.SendMessage(context.Background(), jid, &waE2E.Message{Conversation: proto.String(body.Message)})
		if err != nil {
			log.Printf("send failed: %v", err)
			writeJSON(w, 502, map[string]any{"error": err.Error()})
			return
		}
		postWebhook("message", map[string]any{
			"id": string(resp.ID), "from": myJID, "to": jid.String(), "body": body.Message,
			"type": "text", "timestamp": resp.Timestamp.Unix(), "from_me": true,
		})
		writeJSON(w, 200, map[string]any{"message_id": string(resp.ID), "timestamp": resp.Timestamp.Unix()})
	})

	mux.HandleFunc("/logout", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			writeJSON(w, 401, map[string]any{"error": "unauthorized"})
			return
		}
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"error": "POST required"})
			return
		}
		if err := client.Logout(context.Background()); err != nil {
			writeJSON(w, 500, map[string]any{"error": err.Error()})
			return
		}
		stateMu.Lock()
		connected, myJID, lastQR = false, "", ""
		stateMu.Unlock()
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	log.Printf("listening on :%s (instance %s)", cfg.port, cfg.instanceID)
	// Loopback only: the tunnel (cloudflared) is what exposes it.
	if err := http.ListenAndServe("127.0.0.1:"+cfg.port, mux); err != nil {
		log.Fatalf("server stopped: %v", err)
	}
}
