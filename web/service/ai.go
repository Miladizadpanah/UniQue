package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// AI assistant (3.4.0, Zefira parity): a panel-only helper that answers
// operator questions through the configured provider — Groq-first, then
// OpenAI, Anthropic, Gemini, or a local Ollama. The panel sends the
// conversation plus a built-in knowledge prompt; nothing else leaves the
// box, and the reply is rendered as text by the chat bubble.
// ---------------------------------------------------------------------------

// AiMessage is one chat turn.
type AiMessage struct {
	Role    string `json:"role"` // "user" | "assistant"
	Content string `json:"content"`
}

const aiSystemPrompt = `You are the UniQue panel assistant. Help the operator (a VPN panel admin) with: creating inbounds (VLESS/REALITY, VMess, Trojan, Shadowsocks, Hysteria2, TUIC, WireGuard, OpenVPN, L2TP, IKEv2, MTProto), managing clients (traffic caps, expiry, IP/HWID limits), nodes/federation, BackPack tunnels (Tunnels page: create, download guide, Check now), subscriptions, Telegram bot and shop, security (2FA, API tokens, audit log) and updates (Settings). Be concise, practical, and answer in the user's language. Never invent credentials; tell the user where in the panel to click.`

var aiDefaultBase = map[string]string{
	"groq":      "https://api.groq.com/openai/v1",
	"openai":    "https://api.openai.com/v1",
	"anthropic": "https://api.anthropic.com/v1",
	"gemini":    "https://generativelanguage.googleapis.com/v1beta/openai",
	"ollama":    "http://127.0.0.1:11434/v1",
}

var aiDefaultModel = map[string]string{
	"groq":      "llama-3.3-70b-versatile",
	"openai":    "gpt-4o-mini",
	"anthropic": "claude-3-5-haiku-latest",
	"gemini":    "gemini-2.0-flash",
	"ollama":    "llama3.1",
}

// AiChat sends one conversation to the configured provider and returns
// the assistant's reply.
func AiChat(messages []AiMessage) (string, error) {
	s := &SettingService{}
	enabled, _ := s.getBool("aiEnable")
	if !enabled {
		return "", errors.New("AI assistant is disabled (Settings -> AI assistant)")
	}
	if len(messages) == 0 {
		return "", errors.New("no messages")
	}
	if len(messages) > 12 {
		messages = messages[len(messages)-12:]
	}
	provider, _ := s.getString("aiProvider")
	if provider == "" {
		provider = "groq"
	}
	base, _ := s.getString("aiBaseUrl")
	if base == "" {
		base = aiDefaultBase[provider]
	}
	if base == "" {
		return "", fmt.Errorf("unknown AI provider %q", provider)
	}
	model, _ := s.getString("aiModel")
	if model == "" {
		model = aiDefaultModel[provider]
	}
	apiKey, _ := s.getString("aiApiKey")
	if provider != "ollama" && apiKey == "" {
		return "", errors.New("AI API key is not set (Settings -> AI assistant)")
	}
	if provider == "anthropic" {
		return aiAnthropic(base, model, apiKey, messages)
	}
	return aiOpenAICompat(base, model, apiKey, messages)
}

func aiPost(url string, headers map[string]string, payload any) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("POST", url, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("AI provider returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body))[:min(300, len(body))])
	}
	return body, nil
}

func aiOpenAICompat(base, model, apiKey string, messages []AiMessage) (string, error) {
	msgs := append([]AiMessage{{Role: "system", Content: aiSystemPrompt}}, messages...)
	body, err := aiPost(strings.TrimSuffix(base, "/")+"/chat/completions",
		map[string]string{"Authorization": "Bearer " + apiKey},
		map[string]any{"model": model, "messages": msgs})
	if err != nil {
		return "", err
	}
	var out struct {
		Choices []struct {
			Message AiMessage `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &out); err != nil || len(out.Choices) == 0 {
		return "", errors.New("AI provider returned an unreadable reply")
	}
	return strings.TrimSpace(out.Choices[0].Message.Content), nil
}

func aiAnthropic(base, model, apiKey string, messages []AiMessage) (string, error) {
	body, err := aiPost(strings.TrimSuffix(base, "/")+"/messages",
		map[string]string{"x-api-key": apiKey, "anthropic-version": "2023-06-01"},
		map[string]any{
			"model": model, "max_tokens": 1024, "system": aiSystemPrompt,
			"messages": messages,
		})
	if err != nil {
		return "", err
	}
	var out struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(body, &out); err != nil || len(out.Content) == 0 {
		return "", errors.New("AI provider returned an unreadable reply")
	}
	return strings.TrimSpace(out.Content[0].Text), nil
}
