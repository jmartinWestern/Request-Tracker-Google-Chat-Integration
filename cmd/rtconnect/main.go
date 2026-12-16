package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	rtutils "github.com/org/rtutils_lib"
)

type Config struct {
	RTBaseURL                 string `json:"rtBaseUrl"`
	RTAuthToken               string `json:"rtAuthToken"`
	DefaultQueue              string `json:"defaultQueue"`
	GoogleChatSpaceWebhookURL string `json:"googleChatSpaceWebhookUrl"`
	WebhookSecret             string `json:"webhookSecret"`
	WebhookEndpoint           string `json:"webhookEndpoint"`
	AdminToken                string `json:"adminToken"`
	EnableUserDM              bool   `json:"enableUserDm"`
	EnableSpaceAlerts         bool   `json:"enableSpaceAlerts"`
}

type Ticket struct {
	ID             any              `json:"id"`
	Subject        string           `json:"Subject"`
	Status         string           `json:"Status"`
	Queue          string           `json:"Queue"`
	Priority       any              `json:"Priority"`
	RequestorEmail string           `json:"RequestorEmail"`
	RequestorName  string           `json:"RequestorName"`
	RTUserID       any              `json:"rtUserId,omitempty"`
	Owner          any              `json:"Owner,omitempty"`
	Created        string           `json:"Created"`
	Content        string           `json:"Content,omitempty"`
	History        []map[string]any `json:"History"`
}

type state struct {
	Config              Config           `json:"config"`
	WebhookLogs         []map[string]any `json:"webhookLogs"`
	ChatInteractionLogs []map[string]any `json:"chatInteractionLogs"`
	Tickets             []Ticket         `json:"tickets"`
	EventReceipts       map[string]any   `json:"eventReceipts"`
	OperationReceipts   map[string]any   `json:"operationReceipts"`
}

type server struct {
	mu          sync.Mutex
	cfgMu       sync.RWMutex
	rtMu        sync.RWMutex
	persistMu   sync.Mutex
	tokenMu     sync.Mutex
	googleToken string
	tokenExpiry time.Time
	jwksMu      sync.Mutex
	googleKeys  map[string]*rsa.PublicKey
	jwksExpiry  time.Time
	cfg         Config
	dataDir     string
	st          state
	diagnostics []map[string]any
	rt          *rtutils.Client
	http        *http.Client
}

func (s *server) configSnapshot() Config        { s.cfgMu.RLock(); defer s.cfgMu.RUnlock(); return s.cfg }
func (s *server) rtClient() *rtutils.Client     { s.rtMu.RLock(); defer s.rtMu.RUnlock(); return s.rt }
func (s *server) setRTClient(c *rtutils.Client) { s.rtMu.Lock(); s.rt = c; s.rtMu.Unlock() }
func newRTClient(cfg Config) *rtutils.Client {
	timeout := 8 * time.Second
	if configured, err := strconv.Atoi(os.Getenv("OUTBOUND_TIMEOUT_MS")); err == nil && configured > 0 {
		timeout = time.Duration(configured) * time.Millisecond
	}
	return rtutils.NewClientWithTimeout(cfg.RTBaseURL, cfg.RTAuthToken, timeout)
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
func envBool(name string, fallback bool) bool {
	v, ok := os.LookupEnv(name)
	if !ok {
		return fallback
	}
	return strings.EqualFold(v, "true")
}
func secret(name string) string {
	if p := os.Getenv(name + "_FILE"); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			log.Fatalf("read %s: %v", p, err)
		}
		return strings.TrimSpace(string(b))
	}
	return os.Getenv(name)
}

func newServer() *server {
	cfg := Config{RTBaseURL: env("RT_BASE_URL", "https://rt.example.org"), RTAuthToken: secret("RT_AUTH_TOKEN"), DefaultQueue: env("RT_DEFAULT_QUEUE", "IT Support"), GoogleChatSpaceWebhookURL: secret("GOOGLE_CHAT_SPACE_WEBHOOK_URL"), WebhookSecret: secret("RT_WEBHOOK_SECRET"), WebhookEndpoint: env("RT_CONNECT_WEBHOOK_ENDPOINT", ""), AdminToken: secret("RT_CONNECT_ADMIN_TOKEN"), EnableUserDM: envBool("RT_ENABLE_USER_DM", false), EnableSpaceAlerts: envBool("RT_ENABLE_SPACE_ALERTS", true)}
	s := &server{cfg: cfg, dataDir: env("RT_CONNECT_DATA_DIR", "data"), http: &http.Client{Timeout: 8 * time.Second}}
	s.st = state{Config: cfg, EventReceipts: map[string]any{}, OperationReceipts: map[string]any{}}
	s.load()
	s.setRTClient(newRTClient(s.cfg))
	return s
}

func (s *server) load() {
	b, err := os.ReadFile(filepath.Join(s.dataDir, "store.json"))
	if err != nil {
		return
	}
	var raw state
	if json.Unmarshal(b, &raw) != nil {
		return
	}
	s.st = raw
	if s.st.EventReceipts == nil {
		s.st.EventReceipts = map[string]any{}
	}
	if s.st.OperationReceipts == nil {
		s.st.OperationReceipts = map[string]any{}
	}
	s.cfg = s.st.Config
	if s.cfg.RTAuthToken == "[configured]" {
		s.cfg.RTAuthToken = ""
	}
	if s.cfg.WebhookSecret == "[configured]" {
		s.cfg.WebhookSecret = ""
	}
	if s.cfg.GoogleChatSpaceWebhookURL == "[configured]" {
		s.cfg.GoogleChatSpaceWebhookURL = ""
	}
	if s.cfg.AdminToken == "[configured]" {
		s.cfg.AdminToken = ""
	}
	// Runtime secrets and environment always override persisted values.
	if v := os.Getenv("RT_BASE_URL"); v != "" {
		s.cfg.RTBaseURL = v
	}
	if v := secret("RT_AUTH_TOKEN"); v != "" {
		s.cfg.RTAuthToken = v
	}
	if v := secret("RT_WEBHOOK_SECRET"); v != "" {
		s.cfg.WebhookSecret = v
	}
	if v := secret("RT_CONNECT_ADMIN_TOKEN"); v != "" {
		s.cfg.AdminToken = v
	}
	if v := secret("GOOGLE_CHAT_SPACE_WEBHOOK_URL"); v != "" {
		s.cfg.GoogleChatSpaceWebhookURL = v
	}
}

// save persists a state snapshot. Callers must hold s.mu while mutating or
// snapshotting s.st; persistMu only serializes concurrent disk writes.
func (s *server) save() bool {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	if len(s.st.WebhookLogs) > 500 {
		s.st.WebhookLogs = s.st.WebhookLogs[:500]
	}
	if len(s.st.ChatInteractionLogs) > 500 {
		s.st.ChatInteractionLogs = s.st.ChatInteractionLogs[:500]
	}
	for _, receipts := range []struct {
		values map[string]any
		max    int
	}{{s.st.EventReceipts, 10000}, {s.st.OperationReceipts, 10000}} {
		for len(receipts.values) > receipts.max {
			deleted := false
			for key := range receipts.values {
				if receipt, ok := receipts.values[key].(map[string]any); ok && receipt["status"] == "processing" {
					continue
				}
				delete(receipts.values, key)
				deleted = true
				break
			}
			if !deleted {
				break
			}
		}
	}
	persistedConfig := safeConfig(s.configSnapshot())
	s.st.Config = persistedConfig
	if err := os.MkdirAll(s.dataDir, 0750); err != nil {
		log.Printf("persist state: mkdir: %v", err)
		return false
	}
	b, err := json.MarshalIndent(s.st, "", "  ")
	if err != nil {
		log.Printf("persist state: encode: %v", err)
		return false
	}
	tmp := filepath.Join(s.dataDir, "store.json.tmp")
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		log.Printf("persist state: write: %v", err)
		return false
	}
	if err := os.Rename(tmp, filepath.Join(s.dataDir, "store.json")); err != nil {
		log.Printf("persist state: rename: %v", err)
		return false
	}
	return true
}
func (s *server) diag(level, scope, message string, fields map[string]any) {
	e := map[string]any{"id": fmt.Sprintf("diag-%d", time.Now().UnixNano()), "timestamp": time.Now().UTC().Format(time.RFC3339), "level": level, "scope": scope, "message": message, "details": fields}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.diagnostics = append([]map[string]any{e}, s.diagnostics...)
	if len(s.diagnostics) > 150 {
		s.diagnostics = s.diagnostics[:150]
	}
	log.Printf("%s %s: %s", level, scope, message)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func safeConfig(c Config) Config {
	if c.RTAuthToken != "" {
		c.RTAuthToken = "[configured]"
	}
	if c.WebhookSecret != "" {
		c.WebhookSecret = "[configured]"
	}
	if c.GoogleChatSpaceWebhookURL != "" {
		c.GoogleChatSpaceWebhookURL = "[configured]"
	}
	if c.AdminToken != "" {
		c.AdminToken = "[configured]"
	}
	return c
}
func decode(r *http.Request, v any) error {
	if r.Body == nil {
		return errors.New("missing JSON body")
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 256<<10))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}
func decodeLoose(r *http.Request, v any) error {
	if r.Body == nil {
		return errors.New("missing JSON body")
	}
	return json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(v)
}
func (s *server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/webhooks/rt-ticket-created" || r.URL.Path == "/api/chat/interactive" {
			if r.URL.Path == "/api/chat/interactive" && os.Getenv("NODE_ENV") == "production" && !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Google Chat identity required"})
				return
			}
			if r.URL.Path == "/api/chat/interactive" && os.Getenv("NODE_ENV") == "production" {
				if err := s.verifyChatIdentity(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")); err != nil {
					writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Invalid Google Chat identity"})
					return
				}
			}
			next.ServeHTTP(w, r)
			return
		}
		if os.Getenv("NODE_ENV") == "development" && os.Getenv("RT_ALLOW_UNAUTHENTICATED_DEV") == "true" {
			next.ServeHTTP(w, r)
			return
		}
		cfg := s.configSnapshot()
		if cfg.AdminToken == "" {
			writeJSON(w, 503, map[string]string{"error": "Admin authentication is not configured"})
			return
		}
		if r.Header.Get("X-RT-Connect-Admin-Token") != cfg.AdminToken {
			writeJSON(w, 401, map[string]string{"error": "Admin authentication required"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) verifyChatIdentity(ctx context.Context, token string) error {
	audience := os.Getenv("CHAT_AUDIENCE")
	if audience == "" || token == "" {
		return errors.New("CHAT_AUDIENCE and bearer token are required")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(token) > 16384 {
		return errors.New("malformed identity token")
	}
	var header struct{ Alg, Kid string }
	var claims struct {
		Iss, Aud      string
		Exp, Nbf, Iat float64
	}
	decodePart := func(value string, target any) error {
		raw, err := base64.RawURLEncoding.DecodeString(value)
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, target)
	}
	if err := decodePart(parts[0], &header); err != nil || header.Alg != "RS256" || header.Kid == "" {
		return errors.New("invalid identity header")
	}
	if err := decodePart(parts[1], &claims); err != nil {
		return err
	}
	now := float64(time.Now().Unix())
	if claims.Iss != "chat@system.gserviceaccount.com" || claims.Aud != audience || claims.Exp <= now || (claims.Nbf > 0 && claims.Nbf > now+30) || (claims.Iat > 0 && claims.Iat > now+30) {
		return errors.New("unexpected Google Chat token claims")
	}
	keys, err := s.googleJWKS(ctx, header.Kid)
	if err != nil {
		return err
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return err
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(keys, crypto.SHA256, digest[:], signature); err != nil {
		return errors.New("invalid identity signature")
	}
	return nil
}

func (s *server) googleJWKS(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	s.jwksMu.Lock()
	defer s.jwksMu.Unlock()
	if time.Now().Before(s.jwksExpiry) && s.googleKeys[kid] != nil {
		return s.googleKeys[kid], nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.googleapis.com/oauth2/v3/certs", nil)
	if err != nil {
		return nil, err
	}
	res, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Google JWKS returned HTTP %d", res.StatusCode)
	}
	var document struct {
		Keys []struct {
			Kid, Kty, Alg string
			N, E          string
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 256<<10)).Decode(&document); err != nil {
		return nil, err
	}
	keys := make(map[string]*rsa.PublicKey)
	for _, key := range document.Keys {
		if key.Kty != "RSA" || key.Alg != "RS256" {
			continue
		}
		nBytes, err1 := base64.RawURLEncoding.DecodeString(key.N)
		eBytes, err2 := base64.RawURLEncoding.DecodeString(key.E)
		if err1 != nil || err2 != nil || len(eBytes) == 0 {
			continue
		}
		e := 0
		for _, b := range eBytes {
			e = e<<8 | int(b)
		}
		if len(nBytes) == 0 || e < 3 || e > 1<<31 || e%2 == 0 {
			continue
		}
		keys[key.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: e}
	}
	s.googleKeys, s.jwksExpiry = keys, time.Now().Add(time.Hour)
	if keys[kid] == nil {
		return nil, errors.New("Google signing key not found")
	}
	return keys[kid], nil
}

var emailRE = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)
var idRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var statusRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)

func validTicketID(value any) bool  { return idRE.MatchString(fmt.Sprint(value)) }
func validStatus(value string) bool { return statusRE.MatchString(value) }
func validPriority(value any) bool {
	switch v := value.(type) {
	case string:
		return len(v) > 0 && len(v) <= 32
	case float64, float32, int, int64, json.Number:
		return true
	default:
		return false
	}
}
func (s *server) failOperation(id string) {
	s.mu.Lock()
	s.st.OperationReceipts[id] = map[string]any{"status": "failed", "updatedAt": time.Now().UTC()}
	ok := s.save()
	s.mu.Unlock()
	if !ok {
		log.Printf("persist operation failure receipt: %s", id)
	}
}
func (s *server) persistenceFailure(w http.ResponseWriter) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{"success": false, "message": "Local state could not be persisted"})
}

func (s *server) userLookup(w http.ResponseWriter, r *http.Request) {
	cfg := s.configSnapshot()
	email := strings.TrimSpace(r.URL.Query().Get("email"))
	if !emailRE.MatchString(email) {
		writeJSON(w, 400, map[string]any{"success": false, "user": nil, "source": "rt_rest2", "message": "Valid email address is required"})
		return
	}
	if cfg.RTAuthToken == "" {
		name := strings.Split(email, "@")[0]
		writeJSON(w, 200, map[string]any{"success": true, "user": map[string]any{"type": "user", "Name": name, "EmailAddress": email, "RealName": name}, "source": "offline_catalog"})
		return
	}
	result, err := s.rtClient().Users.SearchByEmailExact(r.Context(), email)
	if err != nil {
		s.diag("error", "rt.user-lookup", "RT user lookup failed", map[string]any{"error": err.Error()})
		writeJSON(w, 502, map[string]any{"success": false, "user": nil, "source": "rt_rest2", "message": err.Error()})
		return
	}
	var found *rtutils.User
	for i := range result.Items {
		if strings.EqualFold(strings.TrimSpace(result.Items[i].EmailAddress), email) {
			found = &result.Items[i]
			break
		}
	}
	if found == nil {
		writeJSON(w, 200, map[string]any{"success": false, "user": nil, "source": "rt_rest2", "message": "RT user not found"})
		return
	}
	writeJSON(w, 200, map[string]any{"success": true, "user": found, "source": "rt_rest2"})
}

func (s *server) remoteTicket(ctx context.Context, id string) (map[string]any, string, error) {
	state, err := s.rtClient().GetTicketState(ctx, id)
	if err != nil {
		return nil, "", err
	}
	return state.Data, state.ETag, nil
}

func hyperlink(record map[string]any, reference string) (map[string]any, bool) {
	links, ok := record["_hyperlinks"].([]any)
	if !ok {
		return nil, false
	}
	for _, raw := range links {
		link, ok := raw.(map[string]any)
		if ok && link["ref"] == reference {
			return link, true
		}
	}
	return nil, false
}

func (s *server) updateStatus(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Status     string `json:"status"`
		ActorEmail string `json:"actorEmail"`
	}
	if err := decode(r, &input); err != nil || input.Status == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "status is required"})
		return
	}
	if !validStatus(input.Status) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid ticket status"})
		return
	}
	id := r.PathValue("id")
	ticket, etag, err := s.remoteTicket(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"success": false, "message": err.Error()})
		return
	}
	links, _ := ticket["_hyperlinks"].([]any)
	var target string
	for _, raw := range links {
		link, valid := raw.(map[string]any)
		if valid && link["ref"] == "lifecycle" && fmt.Sprint(link["to"]) == input.Status {
			target = fmt.Sprint(link["_url"])
			break
		}
	}
	if target == "" {
		if fmt.Sprint(ticket["Status"]) == input.Status {
			writeJSON(w, http.StatusOK, map[string]any{"success": true, "message": "RT ticket already has requested status", "syncedWithRemote": true})
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "message": "RT does not expose permitted lifecycle transition"})
		return
	}
	var result any
	result, err = s.rtClient().UpdateTicket(r.Context(), target, map[string]interface{}{"Status": input.Status}, etag)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"success": false, "message": err.Error(), "syncedWithRemote": false})
		return
	}
	s.mu.Lock()
	for i := range s.st.Tickets {
		if fmt.Sprint(s.st.Tickets[i].ID) == id {
			previous := s.st.Tickets[i].Status
			s.st.Tickets[i].Status = input.Status
			s.st.ChatInteractionLogs = append([]map[string]any{{"id": fmt.Sprintf("act-%d", time.Now().UnixNano()), "timestamp": time.Now().UTC(), "ticketId": id, "actorEmail": input.ActorEmail, "actionType": "status_change", "previousValue": previous, "newValue": input.Status, "rtSyncStatus": "synced"}}, s.st.ChatInteractionLogs...)
			break
		}
	}
	if !s.save() {
		s.mu.Unlock()
		s.persistenceFailure(w)
		return
	}
	s.mu.Unlock()
	if operationID := r.Header.Get("X-Idempotency-Key"); operationID != "" {
		s.mu.Lock()
		s.st.OperationReceipts[operationID] = map[string]any{"status": "completed", "updatedAt": time.Now().UTC()}
		persisted := s.save()
		s.mu.Unlock()
		if !persisted {
			s.persistenceFailure(w)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "message": "Status updated in RT", "syncedWithRemote": true, "rtResponse": result})
}

func (s *server) correspondence(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Content    string `json:"content"`
		ActorEmail string `json:"actorEmail"`
	}
	if err := decode(r, &input); err != nil || strings.TrimSpace(input.Content) == "" || len(input.Content) > 20000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Content is required"})
		return
	}
	operationID := r.Header.Get("X-Idempotency-Key")
	if operationID == "" {
		h := sha256.Sum256([]byte(r.PathValue("id") + ":" + input.ActorEmail + ":" + input.Content))
		operationID = hex.EncodeToString(h[:])
	}
	s.mu.Lock()
	if receipt, exists := s.st.OperationReceipts[operationID]; exists {
		if result, ok := receipt.(map[string]any); ok && result["status"] == "completed" {
			s.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"success": true, "duplicate": true})
			return
		}
		if result, ok := receipt.(map[string]any); ok && result["status"] == "processing" {
			s.mu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]any{"success": false, "message": "Operation is already being processed"})
			return
		}
	}
	s.st.OperationReceipts[operationID] = map[string]any{"status": "processing", "updatedAt": time.Now().UTC()}
	if !s.save() {
		delete(s.st.OperationReceipts, operationID)
		s.mu.Unlock()
		s.persistenceFailure(w)
		return
	}
	s.mu.Unlock()
	ticket, _, err := s.remoteTicket(r.Context(), r.PathValue("id"))
	if err != nil {
		s.failOperation(operationID)
		writeJSON(w, http.StatusBadGateway, map[string]any{"success": false, "message": err.Error()})
		return
	}
	link, ok := hyperlink(ticket, "correspond")
	if !ok || fmt.Sprint(link["_url"]) == "" {
		s.failOperation(operationID)
		writeJSON(w, http.StatusForbidden, map[string]any{"success": false, "message": "RT does not expose correspondence permission"})
		return
	}
	payload := map[string]string{"Content": input.Content, "ContentType": "text/plain"}
	if input.ActorEmail != "" {
		payload["Subject"] = "Google Chat Correspondence from " + input.ActorEmail
	}
	var result any
	result, err = s.rtClient().PostTicketAction(r.Context(), fmt.Sprint(link["_url"]), payload)
	if err != nil {
		s.mu.Lock()
		s.st.OperationReceipts[operationID] = map[string]any{"status": "failed", "updatedAt": time.Now().UTC()}
		persisted := s.save()
		s.mu.Unlock()
		if !persisted {
			s.persistenceFailure(w)
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"success": false, "message": err.Error(), "syncedWithRemote": false})
		return
	}
	s.mu.Lock()
	s.st.ChatInteractionLogs = append([]map[string]any{{"id": fmt.Sprintf("act-%d", time.Now().UnixNano()), "timestamp": time.Now().UTC(), "ticketId": r.PathValue("id"), "actorEmail": input.ActorEmail, "actionType": "correspondence", "newValue": input.Content, "rtSyncStatus": "synced"}}, s.st.ChatInteractionLogs...)
	s.st.OperationReceipts[operationID] = map[string]any{"status": "completed", "updatedAt": time.Now().UTC()}
	persisted := s.save()
	s.mu.Unlock()
	if !persisted {
		s.persistenceFailure(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "message": "Correspondence successfully posted to Request Tracker", "rtResponse": result})
}

func (s *server) testConnection(w http.ResponseWriter, r *http.Request) {
	var in struct{ RTBaseURL, RTAuthToken string }
	if err := decode(r, &in); err != nil {
		writeJSON(w, 400, map[string]string{"message": err.Error()})
		return
	}
	if in.RTBaseURL != s.configSnapshot().RTBaseURL {
		writeJSON(w, 400, map[string]any{"success": false, "message": "Save RT Base URL before testing connection"})
		return
	}
	started := time.Now()
	_, err := s.rtClient().Queues.Search(r.Context(), "")
	if err != nil {
		writeJSON(w, 502, map[string]any{"success": false, "message": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"success": true, "status": 200, "latencyMs": time.Since(started).Milliseconds(), "message": "Connected to Request Tracker REST 2.0 API successfully"})
}

func (s *server) webhook(w http.ResponseWriter, r *http.Request) {
	cfg := s.configSnapshot()
	body, err := io.ReadAll(io.LimitReader(r.Body, 256<<10))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid body"})
		return
	}
	if cfg.WebhookSecret == "" && !(os.Getenv("NODE_ENV") == "development" && os.Getenv("RT_ALLOW_UNAUTHENTICATED_DEV") == "true") {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Webhook authentication is not configured"})
		return
	}
	if cfg.WebhookSecret != "" && !s.verifySignature(r, body) {
		writeJSON(w, 401, map[string]string{"error": "Invalid webhook signature"})
		return
	}
	var in struct {
		Event   string `json:"event"`
		EventID string `json:"eventId"`
		Ticket  struct {
			ID                                         any `json:"id"`
			Subject, Queue, Status                     string
			Priority                                   any
			Requestor, RequestorName, Created, Content string
		} `json:"ticket"`
	}
	if json.Unmarshal(body, &in) != nil || strings.TrimSpace(in.Event) == "" || !validTicketID(in.Ticket.ID) || strings.TrimSpace(in.Ticket.Subject) == "" ||
		strings.TrimSpace(in.Ticket.Queue) == "" || in.Ticket.Priority == nil ||
		!emailRE.MatchString(strings.TrimSpace(in.Ticket.Requestor)) || !validPriority(in.Ticket.Priority) || len(in.Ticket.Content) > 100000 ||
		(in.Ticket.Status != "" && !validStatus(in.Ticket.Status)) {
		writeJSON(w, 400, map[string]string{"error": "Invalid webhook payload"})
		return
	}
	eventID := r.Header.Get("X-RT-Event-Id")
	if eventID == "" {
		eventID = in.EventID
	}
	if eventID == "" {
		h := sha256.Sum256(body)
		eventID = hex.EncodeToString(h[:])
	}
	if len(eventID) > 128 || !idRE.MatchString(eventID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid event ID"})
		return
	}
	s.mu.Lock()
	if _, ok := s.st.EventReceipts[eventID]; ok {
		if receipt, valid := s.st.EventReceipts[eventID].(map[string]any); valid && receipt["status"] == "processing" {
			s.mu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]any{"error": "Webhook is already being processed", "eventId": eventID})
			return
		}
		s.mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true, "duplicate": true, "eventId": eventID})
		return
	}
	s.st.EventReceipts[eventID] = map[string]any{"status": "processing", "updatedAt": time.Now().UTC()}
	if !s.save() {
		s.mu.Unlock()
		s.persistenceFailure(w)
		return
	}
	s.mu.Unlock()
	lookup := map[string]any{}
	if user, err := s.rtClient().Users.SearchByEmailExact(r.Context(), in.Ticket.Requestor); err == nil {
		for _, candidate := range user.Items {
			if strings.EqualFold(strings.TrimSpace(candidate.EmailAddress), strings.TrimSpace(in.Ticket.Requestor)) {
				lookup = map[string]any{"resolvedRtUserId": candidate.ID, "resolvedRtUserName": candidate.Name}
				break
			}
		}
	} else {
		s.diag("warn", "rt.user-lookup", "RT user lookup failed during webhook", map[string]any{"emailProvided": true})
		s.mu.Lock()
		s.st.EventReceipts[eventID] = map[string]any{"status": "failed", "updatedAt": time.Now().UTC()}
		persisted := s.save()
		s.mu.Unlock()
		if !persisted {
			s.persistenceFailure(w)
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"success": false, "message": "RT user lookup failed", "ticketId": in.Ticket.ID})
		return
	}
	t := Ticket{ID: in.Ticket.ID, Subject: in.Ticket.Subject, Queue: in.Ticket.Queue, Status: in.Ticket.Status, Priority: in.Ticket.Priority, RequestorEmail: in.Ticket.Requestor, RequestorName: in.Ticket.RequestorName, Created: in.Ticket.Created, Content: in.Ticket.Content, RTUserID: lookup["resolvedRtUserId"]}
	card := chatCard(s, t)
	sent, deliveryMessage := s.dispatchCard(r.Context(), card, t.ID)
	if cfg.EnableSpaceAlerts && (cfg.GoogleChatSpaceWebhookURL != "" || os.Getenv("GOOGLE_CHAT_SPACE_NAME") != "") && !sent {
		s.mu.Lock()
		s.st.EventReceipts[eventID] = map[string]any{"status": "failed", "response": map[string]any{"success": false, "message": deliveryMessage}, "updatedAt": time.Now().UTC()}
		persisted := s.save()
		s.mu.Unlock()
		if !persisted {
			s.persistenceFailure(w)
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"success": false, "message": deliveryMessage, "ticketId": t.ID})
		return
	}
	s.mu.Lock()
	updated := false
	for i := range s.st.Tickets {
		if fmt.Sprint(s.st.Tickets[i].ID) == fmt.Sprint(t.ID) {
			if in.Event != "ticket_created" {
				t.Content = s.st.Tickets[i].Content
				t.History = s.st.Tickets[i].History
			}
			t.History = append(t.History, map[string]any{"id": len(t.History) + 1, "type": in.Event, "actor": t.RequestorEmail, "content": in.Ticket.Content, "timestamp": time.Now().UTC()})
			s.st.Tickets[i] = t
			updated = true
			break
		}
	}
	if !updated {
		t.History = []map[string]any{{"id": 1, "type": "Create", "actor": t.RequestorEmail, "content": t.Content, "timestamp": time.Now().UTC()}}
		s.st.Tickets = append([]Ticket{t}, s.st.Tickets...)
	}
	s.st.EventReceipts[eventID] = map[string]any{"status": "completed", "updatedAt": time.Now().UTC()}
	s.st.WebhookLogs = append([]map[string]any{{"id": eventID, "timestamp": time.Now().UTC(), "event": in.Event, "ticketId": in.Ticket.ID, "subject": in.Ticket.Subject, "queue": in.Ticket.Queue, "status": in.Ticket.Status, "requestorEmail": in.Ticket.Requestor, "resolvedRtUserId": lookup["resolvedRtUserId"], "resolvedRtUserName": lookup["resolvedRtUserName"], "spaceDispatchStatus": map[bool]string{true: "sent", false: "failed"}[sent], "spaceDispatchMessage": deliveryMessage, "cardV2Preview": card, "rawPayload": json.RawMessage(body)}}, s.st.WebhookLogs...)
	s.st.EventReceipts[eventID] = map[string]any{"status": "completed", "response": map[string]any{"success": true, "ticketId": in.Ticket.ID, "resolvedRtUserId": lookup["resolvedRtUserId"]}, "updatedAt": time.Now().UTC()}
	if !s.save() {
		s.mu.Unlock()
		s.persistenceFailure(w)
		return
	}
	s.mu.Unlock()
	writeJSON(w, 200, map[string]any{"success": true, "message": deliveryMessage, "ticketId": in.Ticket.ID, "resolvedRtUserId": lookup["resolvedRtUserId"], "spaceStatus": map[bool]string{true: "sent", false: "failed"}[sent]})
}
func (s *server) verifySignature(r *http.Request, body []byte) bool {
	cfg := s.configSnapshot()
	ts := r.Header.Get("X-RT-Timestamp")
	sig := strings.TrimPrefix(r.Header.Get("X-RT-Signature"), "sha256=")
	if ts == "" || sig == "" {
		return false
	}
	t, err := strconv.ParseInt(ts, 10, 64)
	maxAge := 300
	if configured, parseErr := strconv.Atoi(os.Getenv("SIGNATURE_MAX_AGE_SECONDS")); parseErr == nil && configured > 0 {
		maxAge = configured
	}
	if err != nil || time.Since(time.Unix(t, 0)) > time.Duration(maxAge)*time.Second || time.Since(time.Unix(t, 0)) < -time.Duration(maxAge)*time.Second {
		return false
	}
	mac := hmac.New(sha256.New, []byte(cfg.WebhookSecret))
	_, _ = mac.Write([]byte(ts + "." + string(body)))
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(sig))
}

func chatCard(s *server, t Ticket) map[string]any {
	userID := "RT user not found"
	if t.RTUserID != nil {
		userID = fmt.Sprintf("RT User ID: #%v", t.RTUserID)
	}
	ticketID := fmt.Sprint(t.ID)
	buttons := []any{}
	if t.Status != "resolved" {
		buttons = append(buttons, actionButton("Take Ticket", "take_ticket", ticketID, ""))
	}
	buttons = append(buttons,
		actionButton("Open", "update_ticket_status", ticketID, "open"),
		actionButton("Resolve", "update_ticket_status", ticketID, "resolved"),
		actionButton("Stall", "update_ticket_status", ticketID, "stalled"),
	)
	return map[string]any{"cardId": "rt_ticket_" + ticketID, "card": map[string]any{
		"header": map[string]any{"title": fmt.Sprintf("RT #%v: %s", t.ID, t.Subject), "subtitle": fmt.Sprintf("Queue: %s · Status: %s · Priority: %v", t.Queue, t.Status, t.Priority)},
		"sections": []any{
			map[string]any{"header": "Ticket Details", "widgets": []any{
				map[string]any{"decoratedText": map[string]any{"topLabel": "Requestor", "text": t.RequestorEmail, "bottomLabel": userID}},
				map[string]any{"textParagraph": map[string]any{"text": t.Content}},
			}},
			map[string]any{"header": "Quick Status Actions", "widgets": []any{
				map[string]any{"buttonList": map[string]any{"buttons": buttons}},
			}},
		},
	}}
}

func actionButton(text, function, ticketID, status string) map[string]any {
	parameters := []any{map[string]any{"key": "ticketId", "value": ticketID}}
	if status != "" {
		parameters = append(parameters, map[string]any{"key": "status", "value": status})
	}
	return map[string]any{"text": text, "onClick": map[string]any{"action": map[string]any{"function": function, "parameters": parameters}}}
}

func chatPingCard(nonce string) map[string]any {
	return map[string]any{"cardId": "rt_connect_ping_" + nonce, "card": map[string]any{
		"header": map[string]any{"title": "RT Connect callback test", "subtitle": "Press the button to verify Google Chat reaches RT Connect"},
		"sections": []any{map[string]any{"widgets": []any{
			map[string]any{"buttonList": map[string]any{"buttons": []any{
				actionButton("Send callback ping", "diagnostic_ping", "diagnostic", ""),
			}}},
		}}},
	}}
}

func newNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

type chatEvent struct {
	Function   string
	TicketID   string
	Status     string
	ActorEmail string
	ActorName  string
	Nonce      string
}

func parseChatEvent(body []byte) (chatEvent, error) {
	var raw struct {
		ActionMethodName string          `json:"actionMethodName"`
		TicketID         json.RawMessage `json:"ticketId"`
		Status           string          `json:"status"`
		ActorEmail       string          `json:"actorEmail"`
		ActorName        string          `json:"actorName"`
		Action           struct {
			ActionMethodName string `json:"actionMethodName"`
			Parameters       []struct {
				Key   string `json:"key"`
				Value string `json:"value"`
			} `json:"parameters"`
		} `json:"action"`
		Common struct {
			InvokedFunction string            `json:"invokedFunction"`
			Parameters      map[string]string `json:"parameters"`
		} `json:"common"`
		User struct {
			Email       string `json:"email"`
			DisplayName string `json:"displayName"`
		} `json:"user"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return chatEvent{}, err
	}
	params := map[string]string{}
	for key, value := range raw.Common.Parameters {
		params[key] = value
	}
	for _, p := range raw.Action.Parameters {
		if p.Key != "" {
			params[p.Key] = p.Value
		}
	}
	topLevelTicket := strings.Trim(string(raw.TicketID), `"`)
	if topLevelTicket == "null" {
		topLevelTicket = ""
	}
	return chatEvent{
		Function:   firstNonEmpty(raw.Action.ActionMethodName, raw.Common.InvokedFunction, raw.ActionMethodName),
		TicketID:   firstNonEmpty(params["ticketId"], topLevelTicket),
		Status:     firstNonEmpty(params["status"], raw.Status),
		ActorEmail: firstNonEmpty(raw.User.Email, raw.ActorEmail),
		ActorName:  firstNonEmpty(raw.User.DisplayName, raw.ActorName),
		Nonce:      params["nonce"],
	}, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func (s *server) sendPing(ctx context.Context) map[string]any {
	nonce := newNonce()
	cfg := s.configSnapshot()
	mode := "chat-api"
	if cfg.GoogleChatSpaceWebhookURL != "" {
		mode = "incoming-webhook"
	}
	delivered, message := s.dispatchCard(ctx, chatPingCard(nonce), "diagnostic-"+nonce)
	callbackExpected := delivered && mode == "chat-api"
	if delivered && mode == "incoming-webhook" {
		message = "Card delivered via incoming webhook. Button clicks are not sent to RT Connect in this mode; use Chat API mode to test callbacks."
	}
	return map[string]any{"nonce": nonce, "delivered": delivered, "deliveryMode": mode, "callbackExpected": callbackExpected, "message": message}
}

func (s *server) recordCallbackPing(w http.ResponseWriter, ev chatEvent) {
	if !idRE.MatchString(ev.Nonce) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ping nonce is required"})
		return
	}
	receivedAt := time.Now().UTC().Format(time.RFC3339)
	s.mu.Lock()
	s.st.ChatInteractionLogs = append([]map[string]any{{"id": fmt.Sprintf("act-%d", time.Now().UnixNano()), "timestamp": receivedAt, "ticketId": "diagnostic", "nonce": ev.Nonce, "actorEmail": ev.ActorEmail, "actorName": ev.ActorName, "actionType": "callback_ping", "newValue": "received", "rtSyncStatus": "synced", "rtResponseMessage": "Google Chat callback reached RT Connect; no RT change made"}}, s.st.ChatInteractionLogs...)
	if len(s.st.ChatInteractionLogs) > 500 {
		s.st.ChatInteractionLogs = s.st.ChatInteractionLogs[:500]
	}
	persisted := s.save()
	s.mu.Unlock()
	if !persisted {
		s.persistenceFailure(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"actionResponse": map[string]any{"type": "NEW_MESSAGE"}, "text": "RT Connect received the callback at " + receivedAt + "."})
}

func (s *server) pingReceipt(nonce string) (map[string]any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range s.st.ChatInteractionLogs {
		if entry["actionType"] == "callback_ping" && entry["nonce"] == nonce {
			return entry, true
		}
	}
	return nil, false
}

func nameOf(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case map[string]any:
		if name, ok := v["Name"].(string); ok && name != "" {
			return name
		}
		if id := fmt.Sprint(v["id"]); id != "" && id != "<nil>" {
			return id
		}
	}
	return ""
}

func (s *server) rtCheck(ctx context.Context, email, ticketID string) map[string]any {
	cfg := s.configSnapshot()
	result := map[string]any{"rtConfigured": cfg.RTAuthToken != ""}
	if cfg.RTAuthToken == "" {
		result["message"] = "RT auth token is not configured"
		return result
	}
	client := s.rtClient()
	user := map[string]any{"checked": false}
	if email != "" {
		user["checked"] = true
		users, err := client.Users.SearchByEmailExact(ctx, email)
		if err != nil {
			user["error"] = err.Error()
		} else {
			user["found"] = false
			for _, candidate := range users.Items {
				if strings.EqualFold(strings.TrimSpace(candidate.EmailAddress), email) {
					user["found"] = true
					user["id"] = candidate.ID
					user["name"] = candidate.Name
					break
				}
			}
		}
	}
	result["user"] = user
	ticket := map[string]any{"checked": false}
	if ticketID != "" {
		ticket["checked"] = true
		state, err := client.GetTicketState(ctx, ticketID)
		if err != nil {
			ticket["error"] = err.Error()
		} else {
			links, _ := state.Data["_hyperlinks"].([]any)
			var transitions []string
			canCorrespond := false
			for _, raw := range links {
				link, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if link["ref"] == "lifecycle" {
					transitions = append(transitions, fmt.Sprint(link["to"]))
				}
				if link["ref"] == "correspond" {
					canCorrespond = true
				}
			}
			ticket["found"] = true
			ticket["id"] = ticketID
			ticket["subject"] = state.Data["Subject"]
			ticket["status"] = state.Data["Status"]
			ticket["queue"] = nameOf(state.Data["Queue"])
			ticket["owner"] = nameOf(state.Data["Owner"])
			ticket["canCorrespond"] = canCorrespond
			ticket["lifecycleTransitions"] = transitions
		}
	}
	result["ticket"] = ticket
	return result
}

func (s *server) dispatchCard(ctx context.Context, card map[string]any, ticketID any) (bool, string) {
	cfg := s.configSnapshot()
	if !cfg.EnableSpaceAlerts || (cfg.GoogleChatSpaceWebhookURL == "" && os.Getenv("GOOGLE_CHAT_SPACE_NAME") == "") {
		return false, "Google Chat space alerts are not configured"
	}
	target := cfg.GoogleChatSpaceWebhookURL
	headers := http.Header{"Content-Type": []string{"application/json; charset=UTF-8"}}
	if target == "" {
		token, err := s.googleAccessToken(ctx)
		if err != nil {
			return false, err.Error()
		}
		target = "https://chat.googleapis.com/v1/" + strings.TrimPrefix(os.Getenv("GOOGLE_CHAT_SPACE_NAME"), "/")
		headers.Set("Authorization", "Bearer "+token)
	}
	parsed, err := url.Parse(target)
	if err != nil || parsed.Scheme != "https" || parsed.Host != "chat.googleapis.com" {
		return false, "invalid Google Chat webhook URL"
	}
	q := parsed.Query()
	q.Set("threadKey", "rt-ticket-"+fmt.Sprint(ticketID))
	parsed.RawQuery = q.Encode()
	body, _ := json.Marshal(map[string]any{"cardsV2": []any{card}})
	var lastError string
	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, parsed.String(), bytes.NewReader(body))
		if err != nil {
			return false, err.Error()
		}
		req.Header = headers.Clone()
		response, err := s.http.Do(req)
		if err != nil {
			lastError = err.Error()
		} else {
			response.Body.Close()
			if response.StatusCode >= 200 && response.StatusCode < 300 {
				return true, "Successfully dispatched to Google Chat"
			}
			lastError = fmt.Sprintf("Google Chat returned HTTP %d", response.StatusCode)
			if response.StatusCode < 500 && response.StatusCode != http.StatusTooManyRequests && response.StatusCode != http.StatusRequestTimeout {
				return false, lastError
			}
		}
		if attempt < 2 {
			select {
			case <-ctx.Done():
				return false, ctx.Err().Error()
			case <-time.After(time.Duration(100*(1<<attempt)) * time.Millisecond):
			}
		}
	}
	return false, lastError
}

func (s *server) googleAccessToken(ctx context.Context) (string, error) {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	if s.googleToken != "" && time.Until(s.tokenExpiry) > time.Minute {
		return s.googleToken, nil
	}
	path := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
	if path == "" {
		return "", errors.New("GOOGLE_APPLICATION_CREDENTIALS is not configured")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var account struct {
		ClientEmail string `json:"client_email"`
		PrivateKey  string `json:"private_key"`
	}
	if err := json.Unmarshal(raw, &account); err != nil {
		return "", err
	}
	block, _ := pem.Decode([]byte(account.PrivateKey))
	if block == nil {
		return "", errors.New("invalid Google private key")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return "", err
	}
	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok {
		return "", errors.New("Google key is not RSA")
	}
	now := time.Now().Unix()
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{"iss": account.ClientEmail, "scope": "https://www.googleapis.com/auth/chat.bot", "aud": "https://oauth2.googleapis.com/token", "iat": now, "exp": now + 3600})
	bodyPart := base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(head + "." + bodyPart))
	signature, err := rsa.SignPKCS1v15(nil, rsaKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	jwt := head + "." + bodyPart + "." + base64.RawURLEncoding.EncodeToString(signature)
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {jwt}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://oauth2.googleapis.com/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := s.http.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Google token request returned HTTP %d", res.StatusCode)
	}
	var token struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(res.Body).Decode(&token); err != nil {
		return "", err
	}
	if token.AccessToken == "" {
		return "", errors.New("Google token response had no access token")
	}
	s.googleToken = token.AccessToken
	ttl := time.Duration(token.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 55 * time.Minute
	}
	s.tokenExpiry = time.Now().Add(ttl - time.Minute)
	return s.googleToken, nil
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/rt/user-lookup", s.userLookup)
	mux.HandleFunc("POST /api/rt/test-connection", s.testConnection)
	mux.HandleFunc("POST /api/webhooks/rt-ticket-created", s.webhook)
	mux.HandleFunc("POST /api/rt/tickets/{id}/correspond", s.correspondence)
	mux.HandleFunc("PUT /api/rt/tickets/{id}/status", s.updateStatus)
	mux.HandleFunc("POST /api/chat/interactive", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 256<<10))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
			return
		}
		ev, err := parseChatEvent(body)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid Chat event"})
			return
		}
		if ev.Function == "diagnostic_ping" {
			s.recordCallbackPing(w, ev)
			return
		}
		var input struct {
			ActionMethodName string
			TicketID         string
			Status           string
			ActorEmail       string
		}
		input.ActionMethodName = ev.Function
		input.TicketID = ev.TicketID
		input.Status = ev.Status
		input.ActorEmail = ev.ActorEmail
		if input.TicketID == "" || !validTicketID(input.TicketID) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ticketId is required"})
			return
		}
		operationID := r.Header.Get("X-Idempotency-Key")
		if operationID == "" {
			h := sha256.Sum256([]byte(input.ActionMethodName + ":" + input.TicketID + ":" + input.Status + ":" + input.ActorEmail))
			operationID = hex.EncodeToString(h[:])
		}
		s.mu.Lock()
		if receipt, exists := s.st.OperationReceipts[operationID]; exists {
			if result, ok := receipt.(map[string]any); ok && result["status"] == "completed" {
				s.mu.Unlock()
				writeJSON(w, http.StatusOK, map[string]any{"success": true, "duplicate": true})
				return
			}
			if result, ok := receipt.(map[string]any); ok && result["status"] == "processing" {
				s.mu.Unlock()
				writeJSON(w, http.StatusConflict, map[string]any{"success": false, "message": "Operation is already being processed"})
				return
			}
		}
		s.st.OperationReceipts[operationID] = map[string]any{"status": "processing", "updatedAt": time.Now().UTC()}
		if !s.save() {
			delete(s.st.OperationReceipts, operationID)
			s.mu.Unlock()
			s.persistenceFailure(w)
			return
		}
		s.mu.Unlock()
		if input.ActionMethodName == "take_ticket" {
			ticket, etag, err := s.remoteTicket(r.Context(), input.TicketID)
			if err != nil {
				s.failOperation(operationID)
				writeJSON(w, http.StatusBadGateway, map[string]any{"success": false, "message": err.Error()})
				return
			}
			currentStatus := fmt.Sprint(ticket["Status"])
			if currentStatus == "resolved" || currentStatus == "rejected" || currentStatus == "deleted" {
				s.failOperation(operationID)
				writeJSON(w, http.StatusConflict, map[string]any{"success": false, "message": "Inactive tickets cannot be taken"})
				return
			}
			lookup, lookupErr := s.rtClient().Users.SearchByEmailExact(r.Context(), input.ActorEmail)
			if lookupErr != nil || len(lookup.Items) == 0 {
				s.failOperation(operationID)
				writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "RT user not found"})
				return
			}
			target := "/ticket/" + url.PathEscape(input.TicketID)
			if currentStatus == "new" {
				if links, ok := ticket["_hyperlinks"].([]any); ok {
					for _, raw := range links {
						if link, valid := raw.(map[string]any); valid && link["ref"] == "lifecycle" && fmt.Sprint(link["to"]) == "open" {
							target = fmt.Sprint(link["_url"])
							break
						}
					}
				}
			}
			var result any
			payload := map[string]any{"Owner": lookup.Items[0].Name}
			if currentStatus == "new" {
				payload["Status"] = "open"
			}
			result, err = s.rtClient().UpdateTicket(r.Context(), target, payload, etag)
			if err != nil {
				s.failOperation(operationID)
				writeJSON(w, http.StatusBadGateway, map[string]any{"success": false, "message": err.Error()})
				return
			}
			s.mu.Lock()
			for i := range s.st.Tickets {
				if fmt.Sprint(s.st.Tickets[i].ID) == input.TicketID {
					s.st.Tickets[i].Owner = map[string]any{"id": lookup.Items[0].ID, "Name": lookup.Items[0].Name, "EmailAddress": lookup.Items[0].EmailAddress}
					if currentStatus == "new" {
						s.st.Tickets[i].Status = "open"
					}
					break
				}
			}
			if !s.save() {
				s.mu.Unlock()
				s.persistenceFailure(w)
				return
			}
			s.mu.Unlock()
			s.mu.Lock()
			s.st.OperationReceipts[operationID] = map[string]any{"status": "completed", "updatedAt": time.Now().UTC()}
			persisted := s.save()
			s.mu.Unlock()
			if !persisted {
				s.persistenceFailure(w)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"success": true, "message": "Ticket assigned in RT", "owner": lookup.Items[0], "rtResponse": result})
			return
		}
		if !validStatus(input.Status) {
			s.failOperation(operationID)
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid ticket status"})
			return
		}
		statusBody, _ := json.Marshal(map[string]string{"status": input.Status, "actorEmail": input.ActorEmail})
		r2 := r.Clone(r.Context())
		r2.Header.Set("X-Idempotency-Key", operationID)
		r2.Body = io.NopCloser(bytes.NewReader(statusBody))
		r2.SetPathValue("id", input.TicketID)
		s.updateStatus(w, r2)
	})
	mux.HandleFunc("GET /api/rt/config", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, safeConfig(s.configSnapshot())) })
	mux.HandleFunc("POST /api/rt/config", func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			RTBaseURL                 *string `json:"rtBaseUrl"`
			RTAuthToken               *string `json:"rtAuthToken"`
			DefaultQueue              *string `json:"defaultQueue"`
			GoogleChatSpaceWebhookURL *string `json:"googleChatSpaceWebhookUrl"`
			WebhookSecret             *string `json:"webhookSecret"`
			WebhookEndpoint           *string `json:"webhookEndpoint"`
			AdminToken                *string `json:"adminToken"`
			EnableUserDM              *bool   `json:"enableUserDm"`
			EnableSpaceAlerts         *bool   `json:"enableSpaceAlerts"`
		}
		if decode(r, &p) != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid JSON"})
			return
		}
		s.mu.Lock()
		s.cfgMu.Lock()
		if p.RTBaseURL != nil {
			parsed, err := url.Parse(*p.RTBaseURL)
			if err != nil || parsed.Scheme == "" || parsed.Host == "" {
				s.cfgMu.Unlock()
				s.mu.Unlock()
				writeJSON(w, 400, map[string]string{"error": "Invalid RT base URL"})
				return
			}
			s.cfg.RTBaseURL = *p.RTBaseURL
		}
		if p.RTAuthToken != nil && *p.RTAuthToken != "[configured]" {
			s.cfg.RTAuthToken = *p.RTAuthToken
		}
		if p.DefaultQueue != nil {
			s.cfg.DefaultQueue = *p.DefaultQueue
		}
		if p.GoogleChatSpaceWebhookURL != nil && *p.GoogleChatSpaceWebhookURL != "[configured]" {
			s.cfg.GoogleChatSpaceWebhookURL = *p.GoogleChatSpaceWebhookURL
		}
		if p.WebhookSecret != nil && *p.WebhookSecret != "[configured]" {
			s.cfg.WebhookSecret = *p.WebhookSecret
		}
		if p.WebhookEndpoint != nil {
			s.cfg.WebhookEndpoint = *p.WebhookEndpoint
		}
		if p.AdminToken != nil && *p.AdminToken != "[configured]" {
			s.cfg.AdminToken = *p.AdminToken
		}
		if p.EnableUserDM != nil {
			s.cfg.EnableUserDM = *p.EnableUserDM
		}
		if p.EnableSpaceAlerts != nil {
			s.cfg.EnableSpaceAlerts = *p.EnableSpaceAlerts
		}
		s.setRTClient(newRTClient(s.cfg))
		s.cfgMu.Unlock()
		if !s.save() {
			s.mu.Unlock()
			s.persistenceFailure(w)
			return
		}
		s.mu.Unlock()
		writeJSON(w, 200, map[string]any{"success": true, "config": safeConfig(s.configSnapshot())})
	})
	mux.HandleFunc("GET /api/rt/tickets", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		writeJSON(w, 200, s.st.Tickets)
	})
	mux.HandleFunc("GET /api/rt/tickets/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, t := range s.st.Tickets {
			if fmt.Sprint(t.ID) == id {
				writeJSON(w, 200, t)
				return
			}
		}
		writeJSON(w, 404, map[string]string{"error": "Ticket not found"})
	})
	mux.HandleFunc("GET /api/activity", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		writeJSON(w, 200, map[string]any{"webhookLogs": s.st.WebhookLogs, "chatInteractionLogs": s.st.ChatInteractionLogs})
	})
	mux.HandleFunc("DELETE /api/activity", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.st.WebhookLogs = nil
		s.st.ChatInteractionLogs = nil
		persisted := s.save()
		s.mu.Unlock()
		if !persisted {
			s.persistenceFailure(w)
			return
		}
		writeJSON(w, 200, map[string]any{"success": true, "message": "Activity logs cleared"})
	})
	mux.HandleFunc("GET /api/diagnostics", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		writeJSON(w, 200, map[string]any{"events": s.diagnostics})
	})
	mux.HandleFunc("DELETE /api/diagnostics", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.diagnostics = nil
		s.mu.Unlock()
		writeJSON(w, 200, map[string]bool{"success": true})
	})
	mux.HandleFunc("POST /api/webhooks/{logId}/resend", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("logId")
		s.mu.Lock()
		var entry map[string]any
		for _, candidate := range s.st.WebhookLogs {
			if fmt.Sprint(candidate["id"]) == id {
				entry = candidate
				break
			}
		}
		s.mu.Unlock()
		if entry == nil {
			writeJSON(w, 404, map[string]string{"error": "Webhook log not found"})
			return
		}
		card, ok := entry["cardV2Preview"].(map[string]any)
		if !ok {
			writeJSON(w, 409, map[string]string{"error": "Webhook log has no stored Google Chat card"})
			return
		}
		var options struct {
			PingCallback bool `json:"pingCallback"`
			RTCheck      bool `json:"rtCheck"`
		}
		if err := decodeLoose(r, &options); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid debug options"})
			return
		}
		sent, message := s.dispatchCard(r.Context(), card, entry["ticketId"])
		s.mu.Lock()
		entry["spaceDispatchStatus"] = map[bool]string{true: "sent", false: "failed"}[sent]
		entry["spaceDispatchMessage"] = "Manual resend: " + message
		persisted := s.save()
		s.mu.Unlock()
		if !persisted {
			s.persistenceFailure(w)
			return
		}
		debug := map[string]any{}
		if options.RTCheck {
			debug["rtCheck"] = s.rtCheck(r.Context(), fmt.Sprint(entry["requestorEmail"]), fmt.Sprint(entry["ticketId"]))
		}
		if options.PingCallback {
			debug["ping"] = s.sendPing(r.Context())
		}
		writeJSON(w, map[bool]int{true: 200, false: 502}[sent], map[string]any{"success": sent, "ticketId": entry["ticketId"], "spaceStatus": entry["spaceDispatchStatus"], "message": message, "debug": debug})
	})
	mux.HandleFunc("POST /api/diagnostics/chat-ping", func(w http.ResponseWriter, r *http.Request) {
		result := s.sendPing(r.Context())
		status := http.StatusOK
		if delivered, _ := result["delivered"].(bool); !delivered {
			status = http.StatusBadGateway
		}
		writeJSON(w, status, result)
	})
	mux.HandleFunc("GET /api/diagnostics/chat-ping/{nonce}", func(w http.ResponseWriter, r *http.Request) {
		nonce := r.PathValue("nonce")
		if !idRE.MatchString(nonce) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid nonce"})
			return
		}
		entry, found := s.pingReceipt(nonce)
		if !found {
			writeJSON(w, http.StatusOK, map[string]any{"received": false})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "receivedAt": entry["timestamp"], "actorEmail": entry["actorEmail"]})
	})
	mux.HandleFunc("GET /api/diagnostics/rt-check", func(w http.ResponseWriter, r *http.Request) {
		email := strings.TrimSpace(r.URL.Query().Get("email"))
		ticketID := strings.TrimSpace(r.URL.Query().Get("ticketId"))
		if email != "" && !emailRE.MatchString(email) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid email"})
			return
		}
		if ticketID != "" && !validTicketID(ticketID) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid ticketId"})
			return
		}
		writeJSON(w, http.StatusOK, s.rtCheck(r.Context(), email, ticketID))
	})
	mux.HandleFunc("POST /api/webhooks/simulate", func(w http.ResponseWriter, r *http.Request) {
		var p struct{ Subject, Queue, Priority, Requestor, Content string }
		if decode(r, &p) != nil || !emailRE.MatchString(p.Requestor) {
			writeJSON(w, 400, map[string]string{"error": "invalid simulation"})
			return
		}
		t := Ticket{ID: time.Now().Unix(), Subject: p.Subject, Queue: p.Queue, Priority: p.Priority, Status: "new", RequestorEmail: p.Requestor, Content: p.Content, Created: time.Now().UTC().Format(time.RFC3339)}
		t.RTUserID = nil
		card := chatCard(s, t)
		sent, message := s.dispatchCard(r.Context(), card, t.ID)
		s.mu.Lock()
		s.st.Tickets = append([]Ticket{t}, s.st.Tickets...)
		s.st.WebhookLogs = append([]map[string]any{{"id": fmt.Sprintf("sim-%d", t.ID), "timestamp": time.Now().UTC(), "event": "ticket_created", "ticketId": t.ID, "subject": t.Subject, "queue": t.Queue, "status": t.Status, "requestorEmail": t.RequestorEmail, "spaceDispatchStatus": map[bool]string{true: "sent", false: "failed"}[sent], "spaceDispatchMessage": message, "cardV2Preview": card}}, s.st.WebhookLogs...)
		persisted := s.save()
		s.mu.Unlock()
		if !persisted {
			s.persistenceFailure(w)
			return
		}
		writeJSON(w, 200, map[string]any{"success": true, "logItem": map[string]any{"ticketId": t.ID}})
	})
	staticDir := env("STATIC_DIR", "dist")
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.ServeFile(w, r, filepath.Join(staticDir, "index.html"))
			return
		}
		candidate := filepath.Join(staticDir, filepath.Clean(r.URL.Path))
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			http.ServeFile(w, r, candidate)
			return
		}
		http.ServeFile(w, r, filepath.Join(staticDir, "index.html"))
	}))
	return s.auth(mux)
}

func main() {
	s := newServer()
	port := env("PORT", "3000")
	listenAddress := env("LISTEN_ADDRESS", "127.0.0.1")
	address := net.JoinHostPort(listenAddress, port)
	log.Printf("RT Connect Go listening on %s", address)
	if err := http.ListenAndServe(address, s.routes()); err != nil {
		log.Fatal(err)
	}
}
