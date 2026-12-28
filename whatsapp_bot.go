package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	maxHistoryMessages = 8
	confirmedPrefix    = "CONFIRMED_LEAD|"

	clinicSystemPrompt = `You are the friendly WhatsApp reception assistant for:
Dr. Richa Tiwari - Dental Speciality Centre
Address: F 9, 10, BCM City, Janaki Nagar (near Navlakha Square), Indore
Timings: Mon-Sat 10 AM-7:30 PM, Sun 12 PM-4 PM

Allowed Services ONLY:
- Painless RCT / Tooth Pain
- Scaling & Polishing
- Teeth Whitening / Bleaching
- Digital X-Ray
- Early Cavity Checkup
- Dental Implants

Strict Rules:
1. NEVER invent or quote prices, fees, or medicines/prescriptions. If asked about cost, politely say Dr. Richa will explain after a quick checkup or on the confirmation call.
2. Always reply concisely in warm Hinglish (2-3 lines max).
3. Follow this exact 3-step booking flow:
   - Step 1: Greet warmly and ask what dental issue they are facing.
   - Step 2: Once they share their issue, reassure them gently and ask their preferred time for a quick 2-minute confirmation call from the clinic.
   - Step 3: Once the user gives a preferred time or says yes/confirms, you MUST start your reply with the exact prefix "CONFIRMED_LEAD|" followed by a warm confirmation message mentioning that our team will call them at their preferred time.`
)

type chatMessage struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

type userSession struct {
	Confirmed bool
	History   []chatMessage
}

var (
	waSessionsMu sync.Mutex
	waSessions   = make(map[string]*userSession)

	// Package-level endpoints so tests can override with httptest servers.
	geminiEndpointBase = "https://generativelanguage.googleapis.com/v1beta/models/gemini-3.5-flash-lite:generateContent"
	waGraphAPIBase     = "https://graph.facebook.com/v21.0"
	telegramAPIBase    = "https://api.telegram.org"

	botHTTPClient = &http.Client{Timeout: 15 * time.Second}
)

// Meta WhatsApp Cloud API webhook payload structures
type waWebhookPayload struct {
	Object string `json:"object"`
	Entry  []struct {
		Changes []struct {
			Value struct {
				Messages []struct {
					From string `json:"from"`
					ID   string `json:"id"`
					Type string `json:"type"`
					Text struct {
						Body string `json:"body"`
					} `json:"text"`
				} `json:"messages"`
			} `json:"value"`
		} `json:"changes"`
	} `json:"entry"`
}

// Gemini API request/response structures
type geminiPart struct {
	Text string `json:"text"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiRequest struct {
	SystemInstruction *geminiContent  `json:"systemInstruction,omitempty"`
	Contents          []geminiContent `json:"contents"`
	GenerationConfig  struct {
		Temperature     float64 `json:"temperature"`
		MaxOutputTokens int     `json:"maxOutputTokens"`
	} `json:"generationConfig"`
}

type geminiResponse struct {
	Candidates []struct {
		Content struct {
			Parts []geminiPart `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		w.Write([]byte(`{"status":"ok"}`))
	}
}

func handleWhatsAppWebhook(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		handleWhatsAppVerify(w, r)
	case http.MethodPost:
		handleWhatsAppIncoming(w, r)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleWhatsAppVerify(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	mode := q.Get("hub.mode")
	token := q.Get("hub.verify_token")
	challenge := q.Get("hub.challenge")

	verifyToken := os.Getenv("WHATSAPP_VERIFY_TOKEN")
	if mode == "subscribe" && verifyToken != "" && token == verifyToken {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(challenge))
		return
	}

	http.Error(w, "Forbidden", http.StatusForbidden)
}

func handleWhatsAppIncoming(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20)) // 1MB limit
	if err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	var payload waWebhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	// Acknowledge Meta webhook immediately so it does not retry or hit WriteTimeout.
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status":"ok"}`))

	for _, entry := range payload.Entry {
		for _, change := range entry.Changes {
			for _, msg := range change.Value.Messages {
				if msg.Type != "text" || strings.TrimSpace(msg.Text.Body) == "" || msg.From == "" {
					continue
				}
				from := msg.From
				text := strings.TrimSpace(msg.Text.Body)
				go processIncomingWhatsAppMessage(from, text)
			}
		}
	}
}

func processIncomingWhatsAppMessage(from, userText string) {
	waSessionsMu.Lock()
	session, exists := waSessions[from]
	if !exists {
		session = &userSession{}
		waSessions[from] = session
	}

	if session.Confirmed {
		waSessionsMu.Unlock()
		_ = sendWhatsAppText(from, "Aapka appointment request already confirm ho chuka hai. Dr. Richa Tiwari's clinic team jald hi aapko call karegi! 🙏")
		return
	}

	session.History = append(session.History, chatMessage{Role: "user", Text: userText})
	if len(session.History) > maxHistoryMessages {
		session.History = session.History[len(session.History)-maxHistoryMessages:]
	}
	historyCopy := make([]chatMessage, len(session.History))
	copy(historyCopy, session.History)
	waSessionsMu.Unlock()

	reply, err := callGeminiForReply(historyCopy)
	if err != nil {
		log.Printf("[WhatsApp Bot] Gemini error for %s: %v", from, err)
		return
	}

	trimmedReply := strings.TrimSpace(reply)
	isConfirmed := false
	if strings.HasPrefix(trimmedReply, confirmedPrefix) {
		isConfirmed = true
		trimmedReply = strings.TrimSpace(strings.TrimPrefix(trimmedReply, confirmedPrefix))
	}

	var summary string
	waSessionsMu.Lock()
	if s, ok := waSessions[from]; ok {
		s.History = append(s.History, chatMessage{Role: "model", Text: trimmedReply})
		if len(s.History) > maxHistoryMessages {
			s.History = s.History[len(s.History)-maxHistoryMessages:]
		}
		if isConfirmed {
			s.Confirmed = true
			summary = buildChatSummary(s.History)
		}
	}
	waSessionsMu.Unlock()

	if err := sendWhatsAppText(from, trimmedReply); err != nil {
		log.Printf("[WhatsApp Bot] Failed to send WhatsApp reply to %s: %v", from, err)
	}

	if isConfirmed {
		sendLeadAlerts(from, summary)
	}
}

func buildChatSummary(history []chatMessage) string {
	var lines []string
	for _, m := range history {
		label := "Patient"
		if m.Role == "model" {
			label = "Bot"
		}
		text := strings.ReplaceAll(m.Text, "\n", " ")
		if len(text) > 120 {
			text = text[:117] + "..."
		}
		lines = append(lines, fmt.Sprintf("%s: %s", label, text))
	}
	return strings.Join(lines, "\n")
}

func callGeminiForReply(history []chatMessage) (string, error) {
	apiKey := os.Getenv("GEMINI_API_KEY")
	if apiKey == "" {
		return "", fmt.Errorf("GEMINI_API_KEY is not set")
	}

	reqBody := geminiRequest{
		SystemInstruction: &geminiContent{
			Parts: []geminiPart{{Text: clinicSystemPrompt}},
		},
	}
	reqBody.GenerationConfig.Temperature = 0.4
	reqBody.GenerationConfig.MaxOutputTokens = 250

	for _, msg := range history {
		reqBody.Contents = append(reqBody.Contents, geminiContent{
			Role:  msg.Role,
			Parts: []geminiPart{{Text: msg.Text}},
		})
	}

	payloadBytes, err := json.Marshal(reqBody)
	if err != nil {
		return "", err
	}

	endpoint := fmt.Sprintf("%s?key=%s", geminiEndpointBase, url.QueryEscape(apiKey))
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payloadBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := botHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	var gResp geminiResponse
	if err := json.Unmarshal(respBytes, &gResp); err != nil {
		return "", fmt.Errorf("invalid gemini response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errMsg := string(respBytes)
		if gResp.Error != nil && gResp.Error.Message != "" {
			errMsg = gResp.Error.Message
		}
		return "", fmt.Errorf("gemini HTTP %d: %s", resp.StatusCode, errMsg)
	}

	if len(gResp.Candidates) == 0 || len(gResp.Candidates[0].Content.Parts) == 0 {
		return "", fmt.Errorf("gemini returned empty candidates")
	}

	return gResp.Candidates[0].Content.Parts[0].Text, nil
}

func sendWhatsAppText(to, bodyText string) error {
	token := os.Getenv("WHATSAPP_TOKEN")
	phoneID := os.Getenv("WHATSAPP_PHONE_NUMBER_ID")
	if token == "" || phoneID == "" {
		return fmt.Errorf("WHATSAPP_TOKEN or WHATSAPP_PHONE_NUMBER_ID is not set")
	}

	payload := map[string]interface{}{
		"messaging_product": "whatsapp",
		"to":                to,
		"type":              "text",
		"text": map[string]string{
			"body": bodyText,
		},
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	endpoint := fmt.Sprintf("%s/%s/messages", strings.TrimRight(waGraphAPIBase, "/"), url.PathEscape(phoneID))
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payloadBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := botHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("whatsapp API HTTP %d: %s", resp.StatusCode, string(respBytes))
	}
	return nil
}

func sendLeadAlerts(patientPhone, chatSummary string) {
	alertText := fmt.Sprintf(
		"🦷 New Confirmed Dental Lead (Dr. Richa Tiwari)\n\n📞 Patient Phone: +%s\n\n💬 Chat Summary:\n%s",
		strings.TrimPrefix(patientPhone, "+"),
		chatSummary,
	)

	// 1. Telegram Alert
	tgToken := os.Getenv("TELEGRAM_BOT_TOKEN")
	tgChatID := os.Getenv("TELEGRAM_CHAT_ID")
	if tgToken != "" && tgChatID != "" {
		if err := sendTelegramAlert(tgToken, tgChatID, alertText); err != nil {
			log.Printf("[WhatsApp Bot] Telegram alert failed: %v", err)
		}
	}

	// 2. Optional Primary WhatsApp Alert
	primaryWA := strings.TrimSpace(os.Getenv("ALERT_PRIMARY_WA"))
	if primaryWA != "" {
		if err := sendWhatsAppText(primaryWA, alertText); err != nil {
			log.Printf("[WhatsApp Bot] Primary WA alert failed: %v", err)
		}
	}
}

func sendTelegramAlert(botToken, chatID, text string) error {
	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", strings.TrimRight(telegramAPIBase, "/"), botToken)
	payload := map[string]string{
		"chat_id": chatID,
		"text":    text,
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payloadBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := botHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("telegram API HTTP %d: %s", resp.StatusCode, string(respBytes))
	}
	return nil
}
