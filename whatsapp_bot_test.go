package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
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

	req := httptest.NewRequest(http.MethodGet, "/whatsapp-webhook?hub.mode=subscribe&hub.verify_token=my_secret_token&hub.challenge=123456", nil)
	rec := httptest.NewRecorder()
	handleWhatsAppWebhook(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "123456" {
		t.Fatalf("expected 200 and challenge '123456', got %d %q", rec.Code, rec.Body.String())
	}

	reqBad := httptest.NewRequest(http.MethodGet, "/whatsapp-webhook?hub.mode=subscribe&hub.verify_token=wrong&hub.challenge=123456", nil)
	recBad := httptest.NewRecorder()
	handleWhatsAppWebhook(recBad, reqBad)
	if recBad.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", recBad.Code)
	}
}

func TestWhatsAppBot3StepAndConfirmedLeadAndFollowUp(t *testing.T) {
	resetBotStateForTest()

	var (
		mu             sync.Mutex
		geminiCalls    int
		lastSysPrompt  string
		waSentMessages []map[string]interface{}
		tgSentMessages []map[string]string
	)

	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		var gReq geminiRequest
		if err := json.Unmarshal(bodyBytes, &gReq); err != nil {
			t.Fatalf("bad gemini request: %v", err)
		}
		if len(gReq.Contents) > maxHistoryMessages {
			t.Fatalf("history exceeded max %d: got %d", maxHistoryMessages, len(gReq.Contents))
		}

		var sysPrompt string
		if gReq.SystemInstruction != nil && len(gReq.SystemInstruction.Parts) > 0 {
			sysPrompt = gReq.SystemInstruction.Parts[0].Text
		}

		// Handle lead summary extraction calls separately from chat turns.
		if strings.Contains(sysPrompt, "Extract a 1-line JSON object") {
			resp := map[string]interface{}{
				"candidates": []interface{}{
					map[string]interface{}{
						"content": map[string]interface{}{
							"parts": []interface{}{
								map[string]string{"text": `{"name":"Not shared","area":"Not shared","dental_problem":"Tooth pain","scheduled_time":"5 PM"}`},
							},
						},
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(resp)
			return
		}

		mu.Lock()
		geminiCalls++
		callNum := geminiCalls
		lastSysPrompt = sysPrompt
		mu.Unlock()

		var reply string
		switch callNum {
		case 1:
			reply = "Namaste! Aapko daant mein kya takleef ho rahi hai?"
		case 2:
			reply = "CONFIRMED_LEAD|Ji bilkul, aapka 2-minute confirmation call shaam 5 PM ke liye schedule ho gaya hai!"
		case 3:
			reply = "Ji bilkul, clinic Sunday ko 12 PM se 4 PM open rehta hai. Aap 2 PM aa sakte hain!"
		default:
			reply = "UPDATED_LEAD|Ji zaroor, aapka appointment Sunday 3 PM ke liye reschedule kar diya gaya hai!"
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
	t.Setenv("ALERT_PRIMARY_WA", "") // verify default fallback to 918261098681
	t.Setenv("GOOGLE_MAPS_LINK", "https://maps.example.com/clinic")
	t.Setenv("WHATSAPP_CHANNEL_LINK", "https://whatsapp.com/channel/test123")

	patient := "919811112222"

	// Turn 1: patient says tooth pain
	processIncomingWhatsAppMessage(patient, "Daant mein dard hai")

	// Turn 2: patient gives preferred time -> triggers CONFIRMED_LEAD|
	processIncomingWhatsAppMessage(patient, "Shaam 5 PM call kar lijiye")

	// Turn 3: confirmed user asks a follow-up question -> routed through Gemini context, no duplicate alert
	processIncomingWhatsAppMessage(patient, "Sunday timings kya hain?")

	// Turn 4: confirmed user reschedules -> triggers UPDATED_LEAD| and sends updated alert
	processIncomingWhatsAppMessage(patient, "Sunday 3 PM kar dijiye please")

	mu.Lock()
	defer mu.Unlock()

	if geminiCalls != 4 {
		t.Fatalf("expected 4 gemini calls, got %d", geminiCalls)
	}
	if !strings.Contains(lastSysPrompt, "ALREADY CONFIRMED") || !strings.Contains(lastSysPrompt, "UPDATED_LEAD|") {
		t.Fatalf("expected confirmed session & UPDATED_LEAD| context in systemInstruction")
	}
	if len(tgSentMessages) != 2 {
		t.Fatalf("expected 2 telegram alerts (1 confirmed + 1 updated), got %d", len(tgSentMessages))
	}
	if !strings.Contains(tgSentMessages[0]["text"], patient) {
		t.Fatalf("telegram alert missing patient phone: %s", tgSentMessages[0]["text"])
	}
	if !strings.Contains(tgSentMessages[0]["text"], `"dental_problem":"Tooth pain"`) || !strings.Contains(tgSentMessages[0]["text"], `"name":"Not shared"`) {
		t.Fatalf("telegram alert missing structured 1-line JSON summary: %s", tgSentMessages[0]["text"])
	}
	if !strings.Contains(tgSentMessages[0]["text"], "Last Message: Shaam 5 PM call kar lijiye") {
		t.Fatalf("telegram alert missing last 1 user message: %s", tgSentMessages[0]["text"])
	}
	if !strings.Contains(tgSentMessages[1]["text"], "🔄 UPDATED / RESCHEDULED LEAD") || !strings.Contains(tgSentMessages[1]["text"], "Last Message: Sunday 3 PM kar dijiye please") {
		t.Fatalf("expected updated lead header and last user message in 2nd telegram alert, got: %s", tgSentMessages[1]["text"])
	}
	// Expected WA messages:
	// Turn 1 reply (1), Turn 2 confirmation + default ALERT_PRIMARY_WA (2,3), Turn 3 follow-up (4), Turn 4 updated reply + default ALERT_PRIMARY_WA (5,6) = 6
	if len(waSentMessages) != 6 {
		t.Fatalf("expected 6 whatsapp API calls, got %d", len(waSentMessages))
	}
	confirmBody := waSentMessages[1]["text"].(map[string]interface{})["body"].(string)
	if strings.Contains(confirmBody, confirmedPrefix) {
		t.Fatalf("patient confirmation message should not contain prefix %q, got %q", confirmedPrefix, confirmBody)
	}
	if !strings.Contains(confirmBody, clinicPhone) || !strings.Contains(confirmBody, "https://maps.example.com/clinic") || !strings.Contains(confirmBody, "https://whatsapp.com/channel/test123") {
		t.Fatalf("confirmation message missing phone, maps link, or channel invite: %q", confirmBody)
	}
	if waSentMessages[2]["to"] != defaultAlertPrimaryWA {
		t.Fatalf("expected default primary WA alert to %s, got %v", defaultAlertPrimaryWA, waSentMessages[2]["to"])
	}
	updatedBody := waSentMessages[4]["text"].(map[string]interface{})["body"].(string)
	if strings.Contains(updatedBody, updatedPrefix) {
		t.Fatalf("patient updated message should not contain prefix %q, got %q", updatedPrefix, updatedBody)
	}
}

func TestGeminiRetryOn429(t *testing.T) {
	origBackoff := geminiRetryBackoff
	geminiRetryBackoff = []time.Duration{1 * time.Millisecond, 1 * time.Millisecond}
	defer func() { geminiRetryBackoff = origBackoff }()

	var attempts int
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":{"message":"rate limited"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"Retry succeeded"}]}}]}`))
	}))
	defer geminiSrv.Close()

	origGemini := geminiEndpointBase
	geminiEndpointBase = geminiSrv.URL
	defer func() { geminiEndpointBase = origGemini }()

	t.Setenv("GEMINI_API_KEY", "test-key")

	reply, err := callGeminiForReply([]chatMessage{{Role: "user", Text: "Hi"}}, false)
	if err != nil {
		t.Fatalf("expected retry to succeed, got error: %v", err)
	}
	if reply != "Retry succeeded" {
		t.Fatalf("unexpected reply: %q", reply)
	}
	if attempts != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts)
	}
}

func TestWhatsAppImageHandling(t *testing.T) {
	resetBotStateForTest()

	var (
		mu             sync.Mutex
		sawInlineImage bool
		waSentMessages []map[string]interface{}
	)

	var waSrv *httptest.Server
	waSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/media-123":
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{
				"url":       waSrv.URL + "/download/media-123",
				"mime_type": "image/jpeg",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/download/media-123":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write([]byte("fake-jpeg-bytes"))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages"):
			bodyBytes, _ := io.ReadAll(r.Body)
			var msg map[string]interface{}
			_ = json.Unmarshal(bodyBytes, &msg)
			mu.Lock()
			waSentMessages = append(waSentMessages, msg)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"messages":[{"id":"wamid.img1"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer waSrv.Close()

	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		var gReq geminiRequest
		if err := json.Unmarshal(bodyBytes, &gReq); err != nil {
			t.Fatalf("bad gemini request: %v", err)
		}
		for _, c := range gReq.Contents {
			for _, p := range c.Parts {
				if p.InlineData != nil && p.InlineData.MimeType == "image/jpeg" && p.InlineData.Data != "" {
					mu.Lock()
					sawInlineImage = true
					mu.Unlock()
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"Photo dekh li hai! Dr. Richa checkup ke baad exact advice dengi. Call ke liye kaunsa time sahi rahega?"}]}}]}`))
	}))
	defer geminiSrv.Close()

	origGemini := geminiEndpointBase
	origWA := waGraphAPIBase
	geminiEndpointBase = geminiSrv.URL
	waGraphAPIBase = waSrv.URL
	defer func() {
		geminiEndpointBase = origGemini
		waGraphAPIBase = origWA
	}()

	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("WHATSAPP_TOKEN", "test-wa-token")
	t.Setenv("WHATSAPP_PHONE_NUMBER_ID", "123456789")

	patient := "919877776666"
	processIncomingWhatsAppImage(patient, "media-123", "image/jpeg", "Mera front tooth")

	mu.Lock()
	defer mu.Unlock()

	if !sawInlineImage {
		t.Fatalf("expected Gemini multimodal request with inlineData image")
	}
	if len(waSentMessages) != 1 {
		t.Fatalf("expected 1 WhatsApp reply, got %d", len(waSentMessages))
	}

	waSessionsMu.Lock()
	sess := waSessions[patient]
	waSessionsMu.Unlock()
	if sess == nil || len(sess.History) != 2 {
		t.Fatalf("expected 2 history entries (image context + model reply), got %+v", sess)
	}
	if !strings.Contains(sess.History[0].Text, "Mera front tooth") {
		t.Fatalf("expected caption in session history, got %q", sess.History[0].Text)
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
