package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestVerifySignature(t *testing.T) {
	s := &server{cfg: Config{WebhookSecret: "secret"}}
	body := []byte(`{"ticket":{"id":1}}`)
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte("secret"))
	mac.Write([]byte(timestamp + "." + string(body)))
	req := httptest.NewRequest("POST", "/", nil)
	req.Header.Set("X-RT-Timestamp", timestamp)
	req.Header.Set("X-RT-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	if !s.verifySignature(req, body) {
		t.Fatal("valid signature rejected")
	}
	req.Header.Set("X-RT-Signature", "sha256=invalid")
	if s.verifySignature(req, body) {
		t.Fatal("invalid signature accepted")
	}
}

func TestParseChatEventReadsGoogleChatClickPayload(t *testing.T) {
	body := []byte(`{"type":"CARD_CLICKED","user":{"email":"agent@example.org","displayName":"Agent"},"action":{"actionMethodName":"take_ticket","parameters":[{"key":"ticketId","value":"10482"}]}}`)
	ev, err := parseChatEvent(body)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Function != "take_ticket" || ev.TicketID != "10482" || ev.ActorEmail != "agent@example.org" {
		t.Fatalf("unexpected event: %+v", ev)
	}
}

func TestParseChatEventAcceptsNumericTicketIDAndStatus(t *testing.T) {
	body := []byte(`{"actionMethodName":"update_ticket_status","ticketId":10482,"status":"resolved","actorEmail":"agent@example.org"}`)
	ev, err := parseChatEvent(body)
	if err != nil {
		t.Fatal(err)
	}
	if ev.TicketID != "10482" || ev.Status != "resolved" || ev.Function != "update_ticket_status" {
		t.Fatalf("unexpected event: %+v", ev)
	}
}

func TestParseChatEventReadsPingNonce(t *testing.T) {
	body := []byte(`{"action":{"actionMethodName":"diagnostic_ping","parameters":[{"key":"nonce","value":"abc123"}]}}`)
	ev, err := parseChatEvent(body)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Function != "diagnostic_ping" || ev.Nonce != "abc123" {
		t.Fatalf("unexpected event: %+v", ev)
	}
}

func TestChatCardIncludesActionButtons(t *testing.T) {
	s := &server{}
	card := chatCard(s, Ticket{ID: 10482, Subject: "Printer", Status: "new", RequestorEmail: "user@example.org"})
	encoded, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	for _, function := range []string{"take_ticket", "update_ticket_status"} {
		if !strings.Contains(string(encoded), `"function":"`+function+`"`) {
			t.Fatalf("card missing %s button: %s", function, encoded)
		}
	}
}
