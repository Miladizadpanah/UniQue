package service

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/smtp"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/logger"
)

// ---------------------------------------------------------------------------
// Discord + Email notification channels (3.4.0, new-3x-ui parity).
// They ride the SAME event fan-out as webhooks: WebhookService.FireEvent
// calls FanOutNotifyChannels for every event, and each channel decides
// from its own settings (enable flag + optional event allowlist) whether
// to deliver. Delivery is best-effort and never blocks the caller.
// ---------------------------------------------------------------------------

// notifySettings is the slice of panel settings the channels read. It
// goes through SettingService.get* so no new plumbing is needed.
type notifySettings struct {
	discordEnable bool
	discordUrl    string
	discordEvents string
	smtpEnable    bool
	smtpHost      string
	smtpPort      int
	smtpUser      string
	smtpPass      string
	smtpFrom      string
	smtpTo        string
	smtpEvents    string
}

func loadNotifySettings() notifySettings {
	s := &SettingService{}
	var n notifySettings
	n.discordEnable, _ = s.getBool("discordEnable")
	n.discordUrl, _ = s.getString("discordWebhookUrl")
	n.discordEvents, _ = s.getString("discordEvents")
	n.smtpEnable, _ = s.getBool("smtpEnable")
	n.smtpHost, _ = s.getString("smtpHost")
	n.smtpPort, _ = s.getInt("smtpPort")
	n.smtpUser, _ = s.getString("smtpUsername")
	n.smtpPass, _ = s.getString("smtpPassword")
	n.smtpFrom, _ = s.getString("smtpFrom")
	n.smtpTo, _ = s.getString("smtpTo")
	n.smtpEvents, _ = s.getString("smtpEvents")
	return n
}

// eventAllowed: "" allowlist means every event; otherwise the event
// type (or its prefix before ".") must be listed.
func eventAllowed(allowlist, eventType string) bool {
	allowlist = strings.TrimSpace(allowlist)
	if allowlist == "" {
		return true
	}
	for _, item := range strings.Split(allowlist, ",") {
		item = strings.TrimSpace(item)
		if item == eventType || strings.HasPrefix(eventType, item+".") {
			return true
		}
	}
	return false
}

// FanOutNotifyChannels delivers one webhook event to Discord and email
// when those channels are enabled. Called from FireEvent.
func FanOutNotifyChannels(event WebhookEvent) {
	n := loadNotifySettings()
	text := formatNotifyText(event)
	if n.discordEnable && n.discordUrl != "" && eventAllowed(n.discordEvents, event.Type) {
		go func() {
			if err := SendDiscord(n.discordUrl, text); err != nil {
				logger.Warning("discord notify:", err)
			}
		}()
	}
	if n.smtpEnable && n.smtpHost != "" && n.smtpTo != "" && eventAllowed(n.smtpEvents, event.Type) {
		go func() {
			if err := n.SendEmail(event.Type, text); err != nil {
				logger.Warning("email notify:", err)
			}
		}()
	}
}

func formatNotifyText(event WebhookEvent) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[UniQue] %s", event.Type)
	if event.Source != "" {
		fmt.Fprintf(&b, " (%s)", event.Source)
	}
	if len(event.Data) > 0 {
		if raw, err := json.Marshal(event.Data); err == nil {
			fmt.Fprintf(&b, "\n%s", raw)
		}
	}
	return b.String()
}

// SendDiscord posts one message to a Discord webhook URL.
func SendDiscord(webhookUrl, text string) error {
	if len(text) > 1900 {
		text = text[:1900]
	}
	body, _ := json.Marshal(map[string]string{"content": text})
	req, err := http.NewRequest("POST", webhookUrl, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("discord returned status %d", resp.StatusCode)
	}
	return nil
}

// SendEmail sends one plain-text mail through the configured SMTP
// server. STARTTLS is used when the server offers it; auth only when a
// username is set.
func (n notifySettings) SendEmail(subject, text string) error {
	from := n.smtpFrom
	if from == "" {
		from = n.smtpUser
	}
	port := n.smtpPort
	if port == 0 {
		port = 587
	}
	addr := fmt.Sprintf("%s:%d", n.smtpHost, port)
	msg := "From: " + from + "\r\n" +
		"To: " + n.smtpTo + "\r\n" +
		"Subject: [UniQue] " + subject + "\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" + text + "\r\n"

	c, err := smtp.Dial(addr)
	if err != nil {
		return err
	}
	defer c.Close()
	if ok, _ := c.Extension("STARTTLS"); ok {
		if err := c.StartTLS(&tls.Config{ServerName: n.smtpHost, MinVersion: tls.VersionTLS12}); err != nil {
			return err
		}
	}
	if n.smtpUser != "" {
		if err := c.Auth(smtp.PlainAuth("", n.smtpUser, n.smtpPass, n.smtpHost)); err != nil {
			return err
		}
	}
	if err := c.Mail(from); err != nil {
		return err
	}
	for _, to := range strings.Split(n.smtpTo, ",") {
		if to = strings.TrimSpace(to); to != "" {
			if err := c.Rcpt(to); err != nil {
				return err
			}
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}
