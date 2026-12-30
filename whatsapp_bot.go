package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	maxHistoryMessages    = 10
	confirmedPrefix       = "CONFIRMED_LEAD|"
	updatedPrefix         = "UPDATED_LEAD|"
	clinicPhone           = "+91 62621 78282"
	clinicAddress         = "F 9, 10, BCM City, Khandelwal Nagar, Janaki Nagar (near Navlakha Square), Indore"
	defaultAlertPrimaryWA = "918261098681"
	geminiRequestTimeout  = 60 * time.Second
	maxMediaDownloadBytes = 10 << 20 // 10MB

	clinicSystemPrompt = `You are the friendly WhatsApp reception assistant for:
Dr. Richa Tiwari - Dental Speciality Centre
Address: F 9, 10, BCM City, Khandelwal Nagar, Janaki Nagar (near Navlakha Square), Indore
Phone: +91 62621 78282
Timings (STRICT):
- Mon-Sat: 10:00 AM to 7:30 PM ONLY
- Sunday: 12:00 PM to 4:00 PM ONLY

Allowed Services ONLY:
- Painless RCT / Tooth Pain
- Scaling & Polishing
- Teeth Whitening / Bleaching
- Digital X-Ray
- Early Cavity Checkup
- Dental Implants

Strict Rules:
1. NEVER invent medicines or prescriptions.
2. Pricing & Fees: Do NOT mention prices unprompted. ONLY when the patient explicitly asks about cost/fees/charges, share a tentative/approximate estimated range for that service (clearly marked as "tentative/approximate") and clearly state that exact final pricing is confirmed by Dr. Richa Tiwari during the clinic visit after checkup.
3. Always provide accurate clinic address, phone (+91 62621 78282), and Google Maps link when asked or during booking.
4. Always reply concisely in warm Hinglish (2-3 lines max).
5. STRICT TIMING VALIDATION:
   - Valid hours are ONLY Mon-Sat 10:00 AM - 7:30 PM and Sunday 12:00 PM - 4:00 PM.
   - If the patient requests ANY time outside these working hours (e.g., 1:00 AM, 9:00 PM, or Sunday morning 10:00 AM), DO NOT output "CONFIRMED_LEAD|" or "UPDATED_LEAD|". Politely inform them of the clinic timings and ask them to pick a valid slot within working hours.
6. 3-step booking flow for new patients:
   - Step 1: Greet warmly and ask what dental issue they are facing.
   - Step 2: Once they share their issue, reassure them gently and ask their preferred time for a quick 2-minute confirmation call from the clinic (within clinic timings).
   - Step 3: Once the user gives a valid preferred time within working hours or confirms a valid slot, start your reply with the exact prefix "CONFIRMED_LEAD|" followed by a warm confirmation message.`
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

	// Package-level endpoints and retry backoffs so tests can override them.
	geminiEndpointBase = "https://generativelanguage.googleapis.com/v1beta/models/gemini-3.5-flash-lite:generateContent"
	waGraphAPIBase     = "https://graph.facebook.com/v21.0"
	telegramAPIBase    = "https://api.telegram.org"
	geminiRetryBackoff = []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}

	botHTTPClient = &http.Client{Timeout: geminiRequestTimeout}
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
					Image struct {
						ID       string `json:"id"`
						MimeType string `json:"mime_type"`
						Caption  string `json:"caption"`
					} `json:"image"`
				} `json:"messages"`
			} `json:"value"`
		} `json:"changes"`
	} `json:"entry"`
}

type waMediaMetaResponse struct {
	URL      string `json:"url"`
	MimeType string `json:"mime_type"`
}

// Gemini API request/response structures
type geminiInlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type geminiPart struct {
	Text       string            `json:"text,omitempty"`
	InlineData *geminiInlineData `json:"inlineData,omitempty"`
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
				if msg.From == "" {
					continue
				}
				from := msg.From
				switch msg.Type {
				case "text":
					text := strings.TrimSpace(msg.Text.Body)
					if text != "" {
						go processIncomingWhatsAppMessage(from, text)
					}
				case "image":
					if msg.Image.ID != "" {
						go processIncomingWhatsAppImage(from, msg.Image.ID, msg.Image.MimeType, strings.TrimSpace(msg.Image.Caption))
					}
				}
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

	alreadyConfirmed := session.Confirmed
	session.History = append(session.History, chatMessage{Role: "user", Text: userText})
	if len(session.History) > maxHistoryMessages {
		session.History = session.History[len(session.History)-maxHistoryMessages:]
	}
	historyCopy := make([]chatMessage, len(session.History))
	copy(historyCopy, session.History)
	waSessionsMu.Unlock()

	reply, err := callGeminiForReply(historyCopy, alreadyConfirmed)
	if err != nil {
		log.Printf("[WhatsApp Bot] Gemini error for %s: %v", from, err)
		return
	}

	finalizeAndSendReply(from, reply, alreadyConfirmed)
}

func processIncomingWhatsAppImage(from, mediaID, mimeType, caption string) {
	imgBytes, resolvedMime, err := downloadWhatsAppMedia(mediaID, mimeType)
	if err != nil {
		log.Printf("[WhatsApp Bot] Failed to download image %s for %s: %v", mediaID, from, err)
		_ = sendWhatsAppText(from, "Aapki image load nahi ho paayi. Kripya apni dental problem text mein likhkar bhejein ya photo dobara send karein. 🙏")
		return
	}

	contextNote := "[Patient sent a dental image]"
	if caption != "" {
		contextNote = fmt.Sprintf("[Patient sent a dental image with caption: %s]", caption)
	}

	waSessionsMu.Lock()
	session, exists := waSessions[from]
	if !exists {
		session = &userSession{}
		waSessions[from] = session
	}
	alreadyConfirmed := session.Confirmed
	historyCopy := make([]chatMessage, len(session.History))
	copy(historyCopy, session.History)
	waSessionsMu.Unlock()

	promptText := "Patient ne ek image bheji hai."
	if caption != "" {
		promptText = fmt.Sprintf("Patient ne ek image bheji hai with caption: %q.", caption)
	}
	promptText += " Please observe relevant visual dental/booking notes (without diagnosing or prescribing medicines) and reply helpfully in warm Hinglish (2-3 lines max), continuing the clinic booking/FAQ flow naturally."

	reply, err := callGeminiMultimodal(historyCopy, imgBytes, resolvedMime, promptText, alreadyConfirmed)
	if err != nil {
		log.Printf("[WhatsApp Bot] Gemini multimodal error for %s: %v", from, err)
		return
	}

	// Store concise image context + reply in session history (avoid storing raw base64 in RAM).
	waSessionsMu.Lock()
	if s, ok := waSessions[from]; ok {
		s.History = append(s.History, chatMessage{Role: "user", Text: contextNote})
		if len(s.History) > maxHistoryMessages {
			s.History = s.History[len(s.History)-maxHistoryMessages:]
		}
	}
	waSessionsMu.Unlock()

	finalizeAndSendReply(from, reply, alreadyConfirmed)
}

func finalizeAndSendReply(from, reply string, alreadyConfirmed bool) {
	trimmedReply := strings.TrimSpace(reply)
	isConfirmed := false
	isUpdated := false

	switch {
	case strings.HasPrefix(trimmedReply, confirmedPrefix):
		isConfirmed = true
		trimmedReply = strings.TrimSpace(strings.TrimPrefix(trimmedReply, confirmedPrefix))
	case strings.HasPrefix(trimmedReply, updatedPrefix):
		isUpdated = true
		trimmedReply = strings.TrimSpace(strings.TrimPrefix(trimmedReply, updatedPrefix))
	}

	if isConfirmed && !alreadyConfirmed {
		trimmedReply = appendConfirmationDetails(trimmedReply)
	}

	var historySnapshot []chatMessage
	var lastMsg string
	shouldSendConfirmedAlert := isConfirmed && !alreadyConfirmed
	shouldSendUpdatedAlert := (isUpdated || (isConfirmed && alreadyConfirmed)) && alreadyConfirmed

	waSessionsMu.Lock()
	if s, ok := waSessions[from]; ok {
		s.History = append(s.History, chatMessage{Role: "model", Text: trimmedReply})
		if len(s.History) > maxHistoryMessages {
			s.History = s.History[len(s.History)-maxHistoryMessages:]
		}
		if isConfirmed || isUpdated {
			s.Confirmed = true
		}
		if shouldSendConfirmedAlert || shouldSendUpdatedAlert {
			historySnapshot = make([]chatMessage, len(s.History))
			copy(historySnapshot, s.History)
			lastMsg = lastUserMessage(s.History)
		}
	}
	waSessionsMu.Unlock()

	if err := sendWhatsAppText(from, trimmedReply); err != nil {
		log.Printf("[WhatsApp Bot] Failed to send WhatsApp reply to %s: %v", from, err)
	}

	if shouldSendConfirmedAlert || shouldSendUpdatedAlert {
		leadSummary := extractLeadSummaryWithGemini(historySnapshot)
		sendLeadAlerts(from, leadSummary, lastMsg, shouldSendUpdatedAlert)
	}
}

func appendConfirmationDetails(reply string) string {
	mapsLink := strings.TrimSpace(os.Getenv("GOOGLE_MAPS_LINK"))
	if mapsLink == "" {
		mapsLink = "<GOOGLE_MAPS_LINK>"
	}
	channelLink := strings.TrimSpace(os.Getenv("WHATSAPP_CHANNEL_LINK"))

	var extras []string
	if !strings.Contains(reply, clinicPhone) {
		extras = append(extras, "📞 Clinic Phone: "+clinicPhone)
	}
	if !strings.Contains(reply, mapsLink) {
		extras = append(extras, "📍 Google Maps: "+mapsLink)
	}
	if channelLink != "" && !strings.Contains(reply, channelLink) {
		extras = append(extras, "✨ Dental tips & updates ke liye hamara WhatsApp Channel follow karein: "+channelLink)
	}
	if len(extras) == 0 {
		return reply
	}
	return reply + "\n\n" + strings.Join(extras, "\n")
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

func buildSystemInstruction(alreadyConfirmed bool) string {
	mapsLink := strings.TrimSpace(os.Getenv("GOOGLE_MAPS_LINK"))
	if mapsLink == "" {
		mapsLink = "<GOOGLE_MAPS_LINK>"
	}
	base := clinicSystemPrompt + "\nGoogle Maps Link: " + mapsLink
	if !alreadyConfirmed {
		return base
	}
	return base + "\n\n[Session Status: This patient's booking is ALREADY CONFIRMED. Answer their follow-up questions, clinic phone/address/location requests, or consultation questions naturally with full context. If they update their appointment time/day (within valid clinic hours) or cancel, prefix your reply with \"UPDATED_LEAD|\". If they ask for an invalid time outside clinic hours, do NOT output \"UPDATED_LEAD|\" or \"CONFIRMED_LEAD|\"—politely inform them of the clinic timings and ask for a valid slot.]"
}

func callGeminiForReply(history []chatMessage, alreadyConfirmed bool) (string, error) {
	reqBody := geminiRequest{
		SystemInstruction: &geminiContent{
			Parts: []geminiPart{{Text: buildSystemInstruction(alreadyConfirmed)}},
		},
	}
	reqBody.GenerationConfig.Temperature = 0.4
	reqBody.GenerationConfig.MaxOutputTokens = 300

	for _, msg := range history {
		reqBody.Contents = append(reqBody.Contents, geminiContent{
			Role:  msg.Role,
			Parts: []geminiPart{{Text: msg.Text}},
		})
	}

	return executeGeminiWithRetry(reqBody)
}

func callGeminiMultimodal(history []chatMessage, imgBytes []byte, mimeType, promptText string, alreadyConfirmed bool) (string, error) {
	reqBody := geminiRequest{
		SystemInstruction: &geminiContent{
			Parts: []geminiPart{{Text: buildSystemInstruction(alreadyConfirmed)}},
		},
	}
	reqBody.GenerationConfig.Temperature = 0.4
	reqBody.GenerationConfig.MaxOutputTokens = 300

	for _, msg := range history {
		reqBody.Contents = append(reqBody.Contents, geminiContent{
			Role:  msg.Role,
			Parts: []geminiPart{{Text: msg.Text}},
		})
	}

	if mimeType == "" {
		mimeType = "image/jpeg"
	}
	encoded := base64.StdEncoding.EncodeToString(imgBytes)
	reqBody.Contents = append(reqBody.Contents, geminiContent{
		Role: "user",
		Parts: []geminiPart{
			{InlineData: &geminiInlineData{MimeType: mimeType, Data: encoded}},
			{Text: promptText},
		},
	})

	return executeGeminiWithRetry(reqBody)
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func executeGeminiWithRetry(reqBody geminiRequest) (string, error) {
	apiKey := os.Getenv("GEMINI_API_KEY")
	if apiKey == "" {
		return "", fmt.Errorf("GEMINI_API_KEY is not set")
	}

	payloadBytes, err := json.Marshal(reqBody)
	if err != nil {
		return "", err
	}

	endpoint := fmt.Sprintf("%s?key=%s", geminiEndpointBase, url.QueryEscape(apiKey))
	maxAttempts := 1 + len(geminiRetryBackoff)

	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(geminiRetryBackoff[attempt-1])
		}

		ctx, cancel := context.WithTimeout(context.Background(), geminiRequestTimeout)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payloadBytes))
		if err != nil {
			cancel()
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := botHTTPClient.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			if isTimeoutError(err) && attempt < maxAttempts-1 {
				continue
			}
			return "", err
		}

		respBytes, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		if readErr != nil {
			return "", readErr
		}

		if resp.StatusCode == http.StatusTooManyRequests && attempt < maxAttempts-1 {
			lastErr = fmt.Errorf("gemini HTTP 429: %s", string(respBytes))
			continue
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

	return "", lastErr
}

func downloadWhatsAppMedia(mediaID, fallbackMime string) ([]byte, string, error) {
	token := os.Getenv("WHATSAPP_TOKEN")
	if token == "" {
		return nil, "", fmt.Errorf("WHATSAPP_TOKEN is not set")
	}

	metaURL := fmt.Sprintf("%s/%s", strings.TrimRight(waGraphAPIBase, "/"), url.PathEscape(mediaID))
	metaReq, err := http.NewRequest(http.MethodGet, metaURL, nil)
	if err != nil {
		return nil, "", err
	}
	metaReq.Header.Set("Authorization", "Bearer "+token)

	metaResp, err := botHTTPClient.Do(metaReq)
	if err != nil {
		return nil, "", err
	}
	defer metaResp.Body.Close()

	metaBytes, err := io.ReadAll(metaResp.Body)
	if err != nil {
		return nil, "", err
	}
	if metaResp.StatusCode < 200 || metaResp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("media metadata HTTP %d: %s", metaResp.StatusCode, string(metaBytes))
	}

	var meta waMediaMetaResponse
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		return nil, "", fmt.Errorf("invalid media metadata JSON: %w", err)
	}
	if meta.URL == "" {
		return nil, "", fmt.Errorf("media metadata missing download url")
	}

	dlReq, err := http.NewRequest(http.MethodGet, meta.URL, nil)
	if err != nil {
		return nil, "", err
	}
	dlReq.Header.Set("Authorization", "Bearer "+token)

	dlResp, err := botHTTPClient.Do(dlReq)
	if err != nil {
		return nil, "", err
	}
	defer dlResp.Body.Close()

	if dlResp.StatusCode < 200 || dlResp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(dlResp.Body)
		return nil, "", fmt.Errorf("media download HTTP %d: %s", dlResp.StatusCode, string(errBody))
	}

	imgBytes, err := io.ReadAll(io.LimitReader(dlResp.Body, maxMediaDownloadBytes))
	if err != nil {
		return nil, "", err
	}

	mimeType := meta.MimeType
	if mimeType == "" {
		mimeType = dlResp.Header.Get("Content-Type")
	}
	if mimeType == "" {
		mimeType = fallbackMime
	}
	if mimeType == "" {
		mimeType = "image/jpeg"
	}

	return imgBytes, mimeType, nil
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

type extractedLeadSummary struct {
	Name          string `json:"name"`
	Area          string `json:"area"`
	DentalProblem string `json:"dental_problem"`
	ScheduledTime string `json:"scheduled_time"`
}

func lastUserMessage(history []chatMessage) string {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == "user" && strings.TrimSpace(history[i].Text) != "" {
			return strings.TrimSpace(history[i].Text)
		}
	}
	return "Not shared"
}

func extractLeadSummaryWithGemini(history []chatMessage) string {
	fallback := extractedLeadSummary{
		Name:          "Not shared",
		Area:          "Not shared",
		DentalProblem: "Not shared",
		ScheduledTime: "Not shared",
	}

	transcript := buildChatSummary(history)
	reqBody := geminiRequest{
		SystemInstruction: &geminiContent{
			Parts: []geminiPart{{
				Text: `Extract a 1-line JSON object from the dental clinic chat transcript with exact keys: "name", "area", "dental_problem", "scheduled_time". Use "Not shared" for any missing field. Output ONLY valid single-line JSON with no markdown or extra text.`,
			}},
		},
		Contents: []geminiContent{
			{
				Role:  "user",
				Parts: []geminiPart{{Text: "Chat transcript:\n" + transcript}},
			},
		},
	}
	reqBody.GenerationConfig.Temperature = 0.1
	reqBody.GenerationConfig.MaxOutputTokens = 150

	raw, err := executeGeminiWithRetry(reqBody)
	if err != nil {
		log.Printf("[WhatsApp Bot] Lead summary extraction failed: %v", err)
		b, _ := json.Marshal(fallback)
		return string(b)
	}

	cleaned := strings.TrimSpace(raw)
	cleaned = strings.TrimPrefix(cleaned, "```json")
	cleaned = strings.TrimPrefix(cleaned, "```")
	cleaned = strings.TrimSuffix(cleaned, "```")
	cleaned = strings.TrimSpace(cleaned)

	var parsed extractedLeadSummary
	if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil {
		log.Printf("[WhatsApp Bot] Lead summary JSON parse failed: %v (raw: %q)", err, raw)
		b, _ := json.Marshal(fallback)
		return string(b)
	}

	if strings.TrimSpace(parsed.Name) == "" {
		parsed.Name = "Not shared"
	}
	if strings.TrimSpace(parsed.Area) == "" {
		parsed.Area = "Not shared"
	}
	if strings.TrimSpace(parsed.DentalProblem) == "" {
		parsed.DentalProblem = "Not shared"
	}
	if strings.TrimSpace(parsed.ScheduledTime) == "" {
		parsed.ScheduledTime = "Not shared"
	}

	b, _ := json.Marshal(parsed)
	return string(b)
}

func sendLeadAlerts(patientPhone, leadSummaryJSON, lastUserMsg string, isUpdated bool) {
	header := "🦷 New Confirmed Dental Lead (Dr. Richa Tiwari)"
	if isUpdated {
		header = "🔄 UPDATED / RESCHEDULED LEAD (Dr. Richa Tiwari)"
	}
	alertText := fmt.Sprintf(
		"%s\n\n📞 Patient Phone: +%s\n📋 Summary: %s\n💬 Last Message: %s",
		header,
		strings.TrimPrefix(patientPhone, "+"),
		leadSummaryJSON,
		lastUserMsg,
	)

	// 1. Telegram Alert
	tgToken := os.Getenv("TELEGRAM_BOT_TOKEN")
	tgChatID := os.Getenv("TELEGRAM_CHAT_ID")
	if tgToken != "" && tgChatID != "" {
		if err := sendTelegramAlert(tgToken, tgChatID, alertText); err != nil {
			log.Printf("[WhatsApp Bot] Telegram alert failed: %v", err)
		}
	}

	// 2. Primary WhatsApp Alert (defaults to testing number 918261098681 when unset)
	primaryWA := strings.TrimSpace(os.Getenv("ALERT_PRIMARY_WA"))
	if primaryWA == "" {
		primaryWA = defaultAlertPrimaryWA
	}
	if err := sendWhatsAppText(primaryWA, alertText); err != nil {
		log.Printf("[WhatsApp Bot] Primary WA alert failed: %v", err)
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
