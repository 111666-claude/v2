// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ntfy // import "miniflux.app/v2/internal/integration/ntfy"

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

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/http/client"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/urllib"
	"miniflux.app/v2/internal/version"
)

const (
	defaultClientTimeout = 10 * time.Second
	defaultNtfyURL       = "https://ntfy.sh"
)

type Client struct {
	ntfyURL, ntfyTopic, ntfyApiToken, ntfyUsername, ntfyPassword, ntfyIconURL string
	ntfyInternalLinks                                                         bool
	ntfyPriority                                                              int
}

func NewClient(ntfyURL, ntfyTopic, ntfyApiToken, ntfyUsername, ntfyPassword, ntfyIconURL string, ntfyInternalLinks bool, ntfyPriority int) *Client {
	if ntfyURL == "" {
		ntfyURL = defaultNtfyURL
	}
	return &Client{
		ntfyURL:           ntfyURL,
		ntfyTopic:         ntfyTopic,
		ntfyApiToken:      ntfyApiToken,
		ntfyUsername:      ntfyUsername,
		ntfyPassword:      ntfyPassword,
		ntfyIconURL:       ntfyIconURL,
		ntfyInternalLinks: ntfyInternalLinks,
		ntfyPriority:      ntfyPriority,
	}
}

func (c *Client) SendMessages(feed *model.Feed, entries model.Entries) error {
	for _, entry := range entries {
		ntfyMessage := &ntfyMessage{
			Topic:    c.ntfyTopic,
			Message:  entry.Title,
			Title:    feed.Title,
			Priority: c.ntfyPriority,
			Click:    entry.URL,
		}

		if c.ntfyIconURL != "" {
			ntfyMessage.Icon = c.ntfyIconURL
		}

		if c.ntfyInternalLinks {
			if internalURL := c.internalEntryURL(entry.ID); internalURL != "" {
				ntfyMessage.Click = internalURL
			}
		}

		slog.Debug("Sending Ntfy message",
			slog.String("url", urllib.RedactedURL(c.ntfyURL)),
			slog.String("topic", c.ntfyTopic),
			slog.Int("priority", ntfyMessage.Priority),
			slog.String("message", ntfyMessage.Message),
			slog.String("entry_url", ntfyMessage.Click),
		)

		if err := c.makeRequest(ntfyMessage); err != nil {
			return err
		}
	}

	return nil
}

// SendSummary sends the aggregated user-level summary as a single Ntfy
// notification. The body is rendered as Markdown with one openable reading
// link per article, grouped by subscription.
func (c *Client) SendSummary(ctx context.Context, summary *Summary) error {
	title, message := RenderSummary(summary, c.summaryEntryLink)

	ntfyMessage := &ntfyMessage{
		Topic:    c.ntfyTopic,
		Message:  message,
		Title:    title,
		Priority: summary.Priority,
		Icon:     c.ntfyIconURL,
		Markdown: true,
	}

	// A summary covers several articles; the notification tap target points
	// at the user's unread list when internal links are enabled.
	if c.ntfyInternalLinks {
		if baseURL, err := url.Parse(config.Opts.BaseURL()); err == nil {
			ntfyMessage.Click = strings.TrimRight(baseURL.String(), "/") + "/unread"
		} else {
			slog.Error("Unable to parse base URL", slog.Any("error", err))
		}
	}

	if ntfyMessage.Priority == 0 {
		ntfyMessage.Priority = c.ntfyPriority
	}

	slog.Debug("Sending Ntfy summary",
		slog.String("url", urllib.RedactedURL(c.ntfyURL)),
		slog.String("topic", c.ntfyTopic),
		slog.Int("articles", summary.Total()),
		slog.Int("subscriptions", len(summary.Groups)),
		slog.Int("priority", ntfyMessage.Priority),
	)

	return c.makeRequestWithContext(ctx, ntfyMessage)
}

// summaryEntryLink resolves the link used for one article inside a summary
// body, honoring the internal-links setting.
func (c *Client) summaryEntryLink(entry SummaryEntry) string {
	if !c.ntfyInternalLinks || entry.EntryID == 0 {
		return entry.URL
	}
	return c.internalEntryURL(entry.EntryID)
}

// internalEntryURL returns the Miniflux-internal URL that opens an entry.
func (c *Client) internalEntryURL(entryID int64) string {
	baseURL, err := url.Parse(config.Opts.BaseURL())
	if err != nil {
		slog.Error("Unable to parse base URL", slog.Any("error", err))
		return ""
	}
	return strings.TrimRight(baseURL.String(), "/") + fmt.Sprintf("/unread/entry/%d", entryID)
}

func (c *Client) makeRequest(payload any) error {
	return c.makeRequestWithContext(context.Background(), payload)
}

func (c *Client) makeRequestWithContext(ctx context.Context, payload any) error {
	requestBody, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("ntfy: unable to encode request body: %v", err)
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ntfyURL, bytes.NewReader(requestBody))
	if err != nil {
		return fmt.Errorf("ntfy: unable to create request: %v", err)
	}

	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "Miniflux/"+version.Version)

	// See https://docs.ntfy.sh/publish/#access-tokens
	if c.ntfyApiToken != "" {
		request.Header.Set("Authorization", "Bearer "+c.ntfyApiToken)
	}

	// See https://docs.ntfy.sh/publish/#username-password
	if c.ntfyUsername != "" && c.ntfyPassword != "" {
		request.SetBasicAuth(c.ntfyUsername, c.ntfyPassword)
	}

	httpClient := client.NewClientWithOptions(client.Options{Timeout: defaultClientTimeout, BlockPrivateNetworks: !config.Opts.IntegrationAllowPrivateNetworks()})
	response, err := httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("ntfy: unable to send request: %v", err)
	}
	defer response.Body.Close()

	if response.StatusCode >= 400 {
		return fmt.Errorf("ntfy: incorrect response status code %d for url %s", response.StatusCode, urllib.RedactedURL(c.ntfyURL))
	}

	return nil
}

// See https://docs.ntfy.sh/publish/#publish-as-json
type ntfyMessage struct {
	Topic    string       `json:"topic"`
	Message  string       `json:"message"`
	Title    string       `json:"title"`
	Tags     []string     `json:"tags,omitempty"`
	Priority int          `json:"priority,omitempty"`
	Icon     string       `json:"icon,omitempty"` // https://docs.ntfy.sh/publish/#icons
	Click    string       `json:"click,omitempty"`
	Markdown bool         `json:"markdown,omitempty"` // https://docs.ntfy.sh/publish/#markdown-formatting
	Actions  []ntfyAction `json:"actions,omitempty"`
}

// See https://docs.ntfy.sh/publish/#action-buttons
type ntfyAction struct {
	Action string `json:"action"`
	Label  string `json:"label"`
	URL    string `json:"url"`
}
