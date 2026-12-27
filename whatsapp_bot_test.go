package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func resetBotStateForTest() {
	waSessionsMu.Lock()
	waSessions = make(map[string]*userSession)
	waSessionsMu.Unlock()
}

func TestHandleHealth(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	handleHealth(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
}

func TestHandleWhatsAppVerify(t *testing.T) {
	t.Setenv("WHATSAPP_VERIFY_TOKEN", "my_secret_token")

	// Valid verification
	req := httptest.NewRequest(http.MethodGet, "/whatsapp-webhook?hub.mode=subscribe&hub.verify_token=my_secret_token&hub.challenge=123456", nil)
	rec := httptest.NewRecorder()
	handleWhatsAppWebhook(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "123456" {
		t.Fatalf("expected 200 and challenge '123456', got %d %q", rec.Code, rec.Body.String())
	}

	// Invalid token
	reqBad := httptest.NewRequest(http.MethodGet, "/whatsapp-webhook?hub.mode=subscribe&hub.verify_token=wrong&hub.challenge=123456", nil)
	recBad := httptest.NewRecorder()
	handleWhatsAppWebhook(recBad, reqBad)
	if recBad.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", recBad.Code)
	}
}

func TestWhatsAppBot3StepAndConfirmedLead(t *testing.T) {
	resetBotStateForTest()

	var (
		mu             sync.Mutex
		geminiCalls    int
		waSentMessages []map[string]interface{}
		tgSentMessages []map[string]string
	)

	// Mock Gemini server
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		geminiCalls++
		callNum := geminiCalls
		mu.Unlock()

		bodyBytes, _ := io.ReadAll(r.Body)
		var gReq geminiRequest
		if err := json.Unmarshal(bodyBytes, &gReq); err != nil {
			t.Fatalf("bad gemini request: %v", err)
		}
		if len(gReq.Contents) > maxHistoryMessages {
			t.Fatalf("history exceeded max %d: got %d", maxHistoryMessages, len(gReq.Contents))
		}

		reply := "Namaste! Aapko daant mein kya takleef ho rahi hai?"
		if callNum == 2 {
			reply = "CONFIRMED_LEAD|Ji bilkul, aapka 2-minute confirmation call shaam 5 PM ke liye schedule ho gaya hai!"
		}

		resp := map[string]interface{}{
			"candidates": []interface{}{
				map[string]interface{}{
					"content": map[string]interface{}{
						"parts": []interface{}{
							map[string]string{"text": reply},
						},
					},
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	}))
	defer geminiSrv.Close()

	// Mock WhatsApp Graph API server
	waSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		var msg map[string]interface{}
		_ = json.Unmarshal(bodyBytes, &msg)
		mu.Lock()
		waSentMessages = append(waSentMessages, msg)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"messages":[{"id":"wamid.123"}]}`))
	}))
	defer waSrv.Close()

	// Mock Telegram API server
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		var msg map[string]string
		_ = json.Unmarshal(bodyBytes, &msg)
		mu.Lock()
		tgSentMessages = append(tgSentMessages, msg)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer tgSrv.Close()

	origGemini := geminiEndpointBase
	origWA := waGraphAPIBase
	origTG := telegramAPIBase
	geminiEndpointBase = geminiSrv.URL
	waGraphAPIBase = waSrv.URL
	telegramAPIBase = tgSrv.URL
	defer func() {
		geminiEndpointBase = origGemini
		waGraphAPIBase = origWA
		telegramAPIBase = origTG
	}()

	t.Setenv("GEMINI_API_KEY", "test-gemini-key")
	t.Setenv("WHATSAPP_TOKEN", "test-wa-token")
	t.Setenv("WHATSAPP_PHONE_NUMBER_ID", "123456789")
	t.Setenv("TELEGRAM_BOT_TOKEN", "tg-token")
	t.Setenv("TELEGRAM_CHAT_ID", "999999")
	t.Setenv("ALERT_PRIMARY_WA", "919800000000")

	patient := "919811112222"

	// Turn 1: patient says tooth pain
	processIncomingWhatsAppMessage(patient, "Daant mein dard hai")

	// Turn 2: patient gives preferred time -> triggers CONFIRMED_LEAD|
	processIncomingWhatsAppMessage(patient, "Shaam 5 PM call kar lijiye")

	// Turn 3: confirmed user sends another message -> should NOT call Gemini or send Telegram alert again
	processIncomingWhatsAppMessage(patient, "Thank you")

	mu.Lock()
	defer mu.Unlock()

	if geminiCalls != 2 {
		t.Fatalf("expected 2 gemini calls (3rd should be skipped after confirmation), got %d", geminiCalls)
	}
	if len(tgSentMessages) != 1 {
		t.Fatalf("expected 1 telegram alert, got %d", len(tgSentMessages))
	}
	if !strings.Contains(tgSentMessages[0]["text"], patient) {
		t.Fatalf("telegram alert missing patient phone: %s", tgSentMessages[0]["text"])
	}
	// Expected WA messages: Turn 1 reply, Turn 2 clean confirmation, Turn 2 ALERT_PRIMARY_WA, Turn 3 static confirmed note = 4
	if len(waSentMessages) != 4 {
		t.Fatalf("expected 4 whatsapp API calls, got %d", len(waSentMessages))
	}
	confirmBody := waSentMessages[1]["text"].(map[string]interface{})["body"].(string)
	if strings.Contains(confirmBody, confirmedPrefix) {
		t.Fatalf("patient confirmation message should not contain prefix %q, got %q", confirmedPrefix, confirmBody)
	}
	if waSentMessages[2]["to"] != "919800000000" {
		t.Fatalf("expected primary WA alert to 919800000000, got %v", waSentMessages[2]["to"])
	}
}

func TestHistoryTruncationTo8Messages(t *testing.T) {
	resetBotStateForTest()

	var lastHistoryLen int
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		var gReq geminiRequest
		_ = json.Unmarshal(bodyBytes, &gReq)
		lastHistoryLen = len(gReq.Contents)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"Ok"}]}}]}`))
	}))
	defer geminiSrv.Close()

	waSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer waSrv.Close()

	origGemini := geminiEndpointBase
	origWA := waGraphAPIBase
	geminiEndpointBase = geminiSrv.URL
	waGraphAPIBase = waSrv.URL
	defer func() {
		geminiEndpointBase = origGemini
		waGraphAPIBase = origWA
	}()

	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("WHATSAPP_TOKEN", "test-token")
	t.Setenv("WHATSAPP_PHONE_NUMBER_ID", "123")

	for i := 0; i < 6; i++ {
		processIncomingWhatsAppMessage("919900001111", "msg")
	}

	if lastHistoryLen > maxHistoryMessages {
		t.Fatalf("expected history <= %d, got %d", maxHistoryMessages, lastHistoryLen)
	}
	waSessionsMu.Lock()
	storedLen := len(waSessions["919900001111"].History)
	waSessionsMu.Unlock()
	if storedLen != maxHistoryMessages {
		t.Fatalf("expected stored history to be capped at %d, got %d", maxHistoryMessages, storedLen)
	}
}
