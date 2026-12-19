// Command instant-wa is the multi-tenant WhatsApp bridge for Instant.
//
// Businesses do not host this: we do. Each business gets its own device inside
// this single process, its own pairing QR and its own session, exposed as
// /instances + ?instance=<id> on every other endpoint.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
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
	"go.mau.fi/whatsmeow/store"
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
	apiKey     string
}

// instance is one business's WhatsApp session.
type instance struct {
	id            string
	integrationID string
	client        *whatsmeow.Client
	mu            sync.RWMutex
	qr            string
	qrAt          time.Time
	online        bool
}

var (
	cfg       config
	container *sqlstore.Container
	instMu    sync.RWMutex
	instances = map[string]*instance{}
)

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// authed rejects callers that do not present the bridge key.
func authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if cfg.apiKey != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if got != cfg.apiKey {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
		}
		next(w, r)
	}
}

// postWebhook forwards an event for one instance to Instant.
func postWebhook(instanceID, event string, data map[string]any) {
	if cfg.webhookURL == "" {
		return
	}
	body, _ := json.Marshal(map[string]any{
		"event":       event,
		"instance_id": instanceID,
		"timestamp":   time.Now().Unix(),
		"data":        data,
	})
	go func() {
		for attempt := 1; attempt <= 3; attempt++ {
			req, _ := http.NewRequest(http.MethodPost, cfg.webhookURL, strings.NewReader(string(body)))
			req.Header.Set("Content-Type", "application/json")
			// The webhook rejects unsigned calls; only the bridge knows this.
			if secret := os.Getenv("WA_WEBHOOK_SECRET"); secret != "" {
				req.Header.Set("x-meow-secret", secret)
			}
			resp, err := http.DefaultClient.Do(req)
			if err == nil && resp.StatusCode < 400 {
				resp.Body.Close()
				return
			}
			if resp != nil {
				out, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				// Report the status: a 401 looked identical to a network failure.
				log.Printf("webhook %s attempt %d -> %s %s", event, attempt, resp.Status, string(out))
			} else {
				log.Printf("webhook %s attempt %d failed: %v", event, attempt, err)
			}
			time.Sleep(time.Duration(attempt) * 2 * time.Second)
		}
	}()
} // handleEvents attaches the webhook feed for one instance.
func handleEvents(inst *instance, evt any) {
	switch ev := evt.(type) {
	case *events.Message:
		if ev.Info.IsFromMe && ev.Info.Chat.Server == types.DefaultUserServer && !ev.Info.IsGroup {
			return // our own sends are logged by the API call
		}
		text := ev.Message.GetConversation()
		if text == "" {
			text = ev.Message.GetExtendedTextMessage().GetText()
		}
		postWebhook(inst.id, "message", map[string]any{
			"id":        ev.Info.ID,
			"from":      ev.Info.Chat.String(),
			"from_me":   ev.Info.IsFromMe,
			"to":        ev.Info.Chat.String(),
			"body":      text,
			"type":      "text",
			"timestamp": ev.Info.Timestamp.Unix(),
		})

	case *events.Receipt:
		for _, id := range ev.MessageIDs {
			postWebhook(inst.id, "message_ack", map[string]any{
				"id":     id,
				"status": string(ev.Type),
			})
		}

	case *events.Connected:
		if inst.integrationID != "" && inst.client.Store.ID != nil {
			// Now the device has an ID: report it so outbox rows can be matched.
			inst.mu.Lock()
			inst.id = inst.client.Store.ID.String()
			inst.mu.Unlock()
			postWebhook(inst.integrationID, "instance_ready", map[string]any{
				"bridge_instance": inst.client.Store.ID.String(),
			})
		}
		inst.mu.Lock()
		inst.online = true
		inst.qr = ""
		inst.mu.Unlock()
		jid := ""
		if inst.client.Store.ID != nil {
			jid = inst.client.Store.ID.String()
		}
		postWebhook(inst.id, "connection_update", map[string]any{"status": "connected", "jid": jid})

	case *events.Disconnected:
		inst.mu.Lock()
		inst.online = false
		inst.mu.Unlock()
		postWebhook(inst.id, "connection_update", map[string]any{"status": "disconnected"})
	}
}

// pairFor starts the QR flow for an unlinked device.
func pairFor(inst *instance) {
	ch, err := inst.client.GetQRChannel(contextBackground())
	if err != nil {
		log.Printf("instance %s: qr channel: %v", inst.id, err)
		return
	}
	if err := inst.client.Connect(); err != nil {
		log.Printf("instance %s: connect: %v", inst.id, err)
		return
	}
	go func() {
		for item := range ch {
			switch item.Event {
			case "code":
				inst.mu.Lock()
				inst.qr = item.Code
				inst.qrAt = time.Now()
				inst.mu.Unlock()
				if f := os.Getenv("WA_QR_FILE"); f != "" && len(instances) == 1 {
					_ = os.WriteFile(f, []byte(item.Code), 0o644)
				}
				postWebhook(webhookTarget(inst), "qr", map[string]any{"code": item.Code})
			case "success":
				inst.mu.Lock()
				inst.qr = ""
				inst.mu.Unlock()
			case "timeout":
				postWebhook(inst.id, "connection_update", map[string]any{"status": "timeout"})
			}
		}
	}()
} // attach builds a client for one device and registers it.
func attach(device *store.Device, integrationID string) *instance {
	id := ""
	if device.ID != nil {
		id = device.ID.String()
	}
	cl := whatsmeow.NewClient(device, waLog.Stdout("WA", "WARN", true))
	inst := &instance{id: id, integrationID: integrationID, client: cl}
	cl.AddEventHandler(func(evt any) { handleEvents(inst, evt) })
	instMu.Lock()
	instances[id] = inst
	instMu.Unlock()
	go drainOutbox(inst)
	return inst
}

func findInstance(w http.ResponseWriter, r *http.Request) *instance {
	id := r.URL.Query().Get("instance")
	instMu.RLock()
	inst := instances[id]
	instMu.RUnlock()
	if inst == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown instance"})
		return nil
	}
	return inst
}

func createInstance(w http.ResponseWriter, r *http.Request) {
	device := container.NewDevice()
	inst := attach(device, "")
	go pairFor(inst)
	writeJSON(w, http.StatusOK, map[string]any{"instance_id": inst.id, "status": "pairing"})
}

func instanceQR(w http.ResponseWriter, r *http.Request) {
	inst := findInstance(w, r)
	if inst == nil {
		return
	}
	inst.mu.RLock()
	code := inst.qr
	fresh := time.Since(inst.qrAt) < 55*time.Second
	inst.mu.RUnlock()
	if code == "" || !fresh {
		writeJSON(w, http.StatusOK, map[string]any{"qr_code": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"qr_code": code})
}

func instanceStatus(w http.ResponseWriter, r *http.Request) {
	inst := findInstance(w, r)
	if inst == nil {
		return
	}
	inst.mu.RLock()
	online := inst.online
	hasQR := inst.qr != ""
	inst.mu.RUnlock()
	jid := ""
	if inst.client.Store.ID != nil {
		jid = inst.client.Store.ID.String()
	}
	state := "pairing"
	if online {
		state = "connected"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"instance_id": inst.id,
		"status":      state,
		"connected":   online,
		"jid":         jid,
		"has_qr":      hasQR,
	})
}

func sendMessage(w http.ResponseWriter, r *http.Request) {
	inst := findInstance(w, r)
	if inst == nil {
		return
	}
	if inst.client.Store.ID == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this instance is not paired yet"})
		return
	}
	var body struct {
		To      string `json:"to"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.To == "" || body.Message == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "to and message are required"})
		return
	}
	number := regexp.MustCompile(`\D`).ReplaceAllString(body.To, "")
	if number == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "to must contain the phone number"})
		return
	}
	target := types.NewJID(number, types.DefaultUserServer)
	resp, err := inst.client.SendMessage(contextBackground(), target, &waE2E.Message{
		Conversation: proto.String(body.Message),
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	postWebhook(inst.id, "message_sent", map[string]any{
		"id":   resp.ID,
		"to":   number,
		"body": body.Message,
	})
	writeJSON(w, http.StatusOK, map[string]any{"message_id": string(resp.ID), "to": number})
}

func logout(w http.ResponseWriter, r *http.Request) {
	inst := findInstance(w, r)
	if inst == nil {
		return
	}
	if err := inst.client.Logout(contextBackground()); err != nil {
		log.Printf("instance %s logout: %v", inst.id, err)
	}
	instMu.Lock()
	delete(instances, inst.id)
	instMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"disconnected": true})
}

func contextBackground() context.Context { return context.Background() }

func main() {
	cfg = config{
		port:       env("WA_PORT", "8088"),
		dbPath:     env("WA_DB", "wa.db"),
		webhookURL: env("INSTANT_WEBHOOK", ""),
		apiKey:     env("WA_API_KEY", ""),
	}
	log.SetFlags(log.LstdFlags | log.LUTC)

	db, err := sql.Open("sqlite", "file:"+cfg.dbPath+"?_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)")
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	container = sqlstore.NewWithDB(db, "sqlite3", waLog.Stdout("DB", "WARN", true))
	if err := container.Upgrade(contextBackground()); err != nil {
		log.Fatalf("database upgrade: %v", err)
	}

	// Resume every business already linked on this bridge.
	devices, err := container.GetAllDevices(contextBackground())
	if err != nil {
		log.Fatalf("load devices: %v", err)
	}
	for _, device := range devices {
		if device.ID == nil {
			continue
		}
		inst := attach(device, "")
		if err := inst.client.Connect(); err != nil {
			log.Printf("resume %s: %v", inst.id, err)
		} else {
			log.Printf("resumed %s", inst.id)
		}
	}

	mux := http.NewServeMux()
	go pollInstanceRequests()
	go pollLogout()

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "instances": len(instances)})
	})
	mux.HandleFunc("/instances", authed(createInstance))
	mux.HandleFunc("/qr", authed(instanceQR))
	mux.HandleFunc("/status", authed(instanceStatus))
	mux.HandleFunc("/send", authed(sendMessage))
	mux.HandleFunc("/logout", authed(logout))

	log.Printf("bridge listening on 127.0.0.1:%s (%d instances)", cfg.port, len(instances))
	if err := http.ListenAndServe("127.0.0.1:"+cfg.port, mux); err != nil {
		log.Fatalf("serve: %v", err)
	}
}

// drainOutbox pulls queued messages from Supabase every few seconds. This is
// what removes the need for a tunnel: the phone asks, instead of being called.
func drainOutbox(inst *instance) {
	base := strings.TrimRight(os.Getenv("WA_SUPABASE_URL"), "/")
	anon := os.Getenv("WA_SUPABASE_ANON")
	if base == "" || anon == "" {
		log.Printf("outbox polling disabled (WA_SUPABASE_URL / WA_SUPABASE_ANON unset)")
		return
	}
	rpc := func(fn string, payload map[string]any) (string, error) {
		body, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, base+"/rest/v1/rpc/"+fn, strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("apikey", anon)
		req.Header.Set("Authorization", "Bearer "+anon)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		buf := new(strings.Builder)
		_, _ = io.Copy(buf, resp.Body)
		if resp.StatusCode >= 400 {
			return "", fmt.Errorf("%s: %s", resp.Status, buf.String())
		}
		return buf.String(), nil
	}

	for range time.Tick(5 * time.Second) {
		if inst.client.Store.ID == nil {
			continue
		}
		raw, err := rpc("claim_whatsapp_outbox", map[string]any{
			"p_key": cfg.apiKey, "p_bridge_instance": inst.id, "p_limit": 10,
		})
		if err != nil {
			log.Printf("outbox claim failed: %v", err)
			continue
		}
		var jobs []struct {
			ID   string `json:"id"`
			To   string `json:"to"`
			Body string `json:"body"`
		}
		if err := json.Unmarshal([]byte(raw), &jobs); err != nil || len(jobs) == 0 {
			continue
		}
		for _, job := range jobs {
			number := regexp.MustCompile(`\D`).ReplaceAllString(job.To, "")
			_, sendErr := inst.client.SendMessage(contextBackground(),
				types.NewJID(number, types.DefaultUserServer),
				&waE2E.Message{Conversation: proto.String(job.Body)})
			_, _ = rpc("finish_whatsapp_outbox", map[string]any{
				"p_key": cfg.apiKey, "p_id": job.ID, "p_ok": sendErr == nil, "p_error": errText(sendErr),
			})
			log.Printf("outbox %s -> %s ok=%v", job.ID, number, sendErr == nil)
		}
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// pollInstanceRequests creates a device for every tenant that asked for one.
func pollInstanceRequests() {
	base := strings.TrimRight(os.Getenv("WA_SUPABASE_URL"), "/")
	anon := os.Getenv("WA_SUPABASE_ANON")
	if base == "" || anon == "" {
		return
	}
	rpc := func(fn string, payload map[string]any) (string, error) {
		body, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, base+"/rest/v1/rpc/"+fn, strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("apikey", anon)
		req.Header.Set("Authorization", "Bearer "+anon)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		buf := new(strings.Builder)
		_, _ = io.Copy(buf, resp.Body)
		if resp.StatusCode >= 400 {
			return "", fmt.Errorf("%s: %s", resp.Status, buf.String())
		}
		return buf.String(), nil
	}

	for range time.Tick(5 * time.Second) {
		raw, err := rpc("claim_instance_requests", map[string]any{"p_key": cfg.apiKey, "p_limit": 3})
		if err != nil {
			continue
		}
		var wanted []string
		if err := json.Unmarshal([]byte(raw), &wanted); err != nil || len(wanted) == 0 {
			continue
		}
		for _, integrationID := range wanted {
			device := container.NewDevice()
			inst := attach(device, integrationID)
			go pairFor(inst)
			log.Printf("created device %s for integration %s", inst.id, integrationID)
		}
	}
}

// webhookTarget prefers the tenant row id: the device id does not exist until
// pairing finishes, but the QR and messages belong to the tenant from the start.
func webhookTarget(inst *instance) string {
	if inst.integrationID != "" {
		return inst.integrationID
	}
	return inst.id
}

// pollLogout requests: a disconnect in Instant must actually unlink the phone.
func pollLogout() {
	base := strings.TrimRight(os.Getenv("WA_SUPABASE_URL"), "/")
	anon := os.Getenv("WA_SUPABASE_ANON")
	if base == "" || anon == "" {
		return
	}
	rpc := func(fn string, payload map[string]any) (string, error) {
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, base+"/rest/v1/rpc/"+fn, strings.NewReader(string(b)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("apikey", anon)
		req.Header.Set("Authorization", "Bearer "+anon)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		out := new(strings.Builder)
		_, _ = io.Copy(out, resp.Body)
		if resp.StatusCode >= 400 {
			return "", fmt.Errorf("%s: %s", resp.Status, out.String())
		}
		return out.String(), nil
	}

	for range time.Tick(5 * time.Second) {
		raw, err := rpc("claim_logout_requests", map[string]any{"p_key": cfg.apiKey, "p_limit": 5})
		if err != nil {
			continue
		}
		var ids []string
		if err := json.Unmarshal([]byte(raw), &ids); err != nil || len(ids) == 0 {
			continue
		}
		for _, integrationID := range ids {
			instMu.RLock()
			var target *instance
			for _, cand := range instances {
				if cand.integrationID == integrationID {
					target = cand
					break
				}
			}
			instMu.RUnlock()
			if target != nil {
				if err := target.client.Logout(contextBackground()); err != nil {
					log.Printf("logout %s: %v", integrationID, err)
				}
				_ = container.DeleteDevice(contextBackground(), target.client.Store)
				instMu.Lock()
				delete(instances, target.id)
				instMu.Unlock()
				log.Printf("logged out %s", integrationID)
			}
			_, _ = rpc("complete_logout", map[string]any{"p_key": cfg.apiKey, "p_integration": integrationID})
		}
	}
}
