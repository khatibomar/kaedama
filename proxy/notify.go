package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const discordWebhookTimeout = 10 * time.Second

type discordNotifier struct {
	webhookURL string
	client     *http.Client
	log        *slog.Logger
}

type discordEmbed struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Timestamp   string `json:"timestamp"`
	Color       int    `json:"color"`
}

type discordWebhookPayload struct {
	Content string         `json:"content"`
	Embeds  []discordEmbed `json:"embeds,omitempty"`
}

func newDiscordNotifier(rawURL string, log *slog.Logger) (*discordNotifier, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, nil
	}

	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid DISCORD_WEBHOOK_URL: %w", err)
	}
	if parsed.Host == "" || (parsed.Scheme != schemeHTTP && parsed.Scheme != schemeHTTPS) {
		return nil, fmt.Errorf("invalid DISCORD_WEBHOOK_URL %q: expected an http(s) URL with a host", rawURL)
	}
	if log == nil {
		log = slog.Default()
	}

	return &discordNotifier{
		webhookURL: rawURL,
		client:     &http.Client{Timeout: discordWebhookTimeout},
		log:        log,
	}, nil
}

// notifyBan sends a ban alert to Discord in the background so it never delays
// request failover.
func (n *discordNotifier) notifyBan(proxyURL, host string, status int, cooldown time.Duration) {
	if n == nil {
		return
	}

	description := fmt.Sprintf(
		"**Proxy:** `%s`\n**Host:** `%s`\n**Status:** `%d`\n**Cooldown:** `%s`",
		proxyURL, host, status, cooldown,
	)
	payload := discordWebhookPayload{
		Content: "🚨 Outbound proxy banned by upstream",
		Embeds: []discordEmbed{{
			Title:       "Outbound proxy banned",
			Description: description,
			Timestamp:   time.Now().UTC().Format(time.RFC3339),
			Color:       0xE74C3C,
		}},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		n.log.Log(context.Background(), slog.LevelError, "marshal discord webhook payload", "error", err)
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), discordWebhookTimeout)
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.webhookURL, bytes.NewReader(body))
		if err != nil {
			n.log.Log(ctx, slog.LevelError, "create discord webhook request", "error", err)
			return
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := n.client.Do(req)
		if err != nil {
			n.log.Log(ctx, slog.LevelError, "send discord webhook", "error", err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			n.log.Log(ctx, slog.LevelError, "discord webhook returned non-2xx status", "status", resp.StatusCode)
		}
	}()
}
