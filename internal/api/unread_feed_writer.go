// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api // import "miniflux.app/v2/internal/api"

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"strings"
	"time"

	"miniflux.app/v2/internal/model"
)

// Feed formats supported by the unread aggregation endpoint.
const (
	unreadFeedFormatRSS  unreadFeedFormat = "rss"
	unreadFeedFormatAtom unreadFeedFormat = "atom"
)

type unreadFeedFormat string

const (
	rssContentType   = "application/rss+xml; charset=utf-8"
	atomContentType  = "application/atom+xml; charset=utf-8"
	rssAtomNamespace = "http://www.w3.org/2005/Atom"
	rssContentModule = "http://purl.org/rss/1.0/modules/content/"
	atomNamespace    = "http://www.w3.org/2005/Atom"
)

// unreadFeedDocument is the normalized, already paginated view rendered as
// either RSS 2.0 or Atom 1.0.
type unreadFeedDocument struct {
	format    unreadFeedFormat
	user      *model.User
	entries   model.Entries
	origin    string // Scheme + host of the incoming request, e.g. http://127.0.0.1:8080
	selfURL   string // URL of the current representation (including the active cursor)
	nextURL   string // Empty when there is no further page.
	updatedAt time.Time
}

// renderUnreadFeed serializes the document in the requested format and returns
// the response body together with the matching Content-Type.
func renderUnreadFeed(doc unreadFeedDocument) ([]byte, string, error) {
	switch doc.format {
	case unreadFeedFormatAtom:
		body, err := serializeAtomUnreadFeed(doc)
		return body, atomContentType, err
	case unreadFeedFormatRSS:
		fallthrough
	default:
		body, err := serializeRSSUnreadFeed(doc)
		return body, rssContentType, err
	}
}

// unreadEntryGUID returns the stable identifier of an aggregated entry.
//
// The primary key of the entries table is immutable and globally unique, so
// the URN stays identical across refreshes for the same article and never
// collides when two subscriptions (or two accounts) carry items sharing the
// same source GUID or hash. The originating subscription is still exposed on
// every item through its <source> (RSS) / <source> (Atom) element.
func unreadEntryGUID(entry *model.Entry) string {
	return fmt.Sprintf("urn:miniflux:entry:%d", entry.ID)
}

func unreadFeedID(userID int64) string {
	return fmt.Sprintf("urn:miniflux:unread-feed:%d", userID)
}

func feedLanguage(user *model.User) string {
	language := strings.ToLower(strings.TrimSpace(user.Language))
	if language == "" {
		return "en"
	}
	language = strings.ReplaceAll(language, "_", "-")
	return language
}

func feedTitle(user *model.User) string {
	return "Miniflux unread entries — " + user.Username
}

func feedDescription(user *model.User) string {
	return "Unread articles aggregated from the Miniflux subscriptions of " + user.Username
}

// ---------------------------------------------------------------------------
// RSS 2.0
// ---------------------------------------------------------------------------

type rssFeedDocument struct {
	XMLName   xml.Name   `xml:"rss"`
	Version   string     `xml:"version,attr"`
	AtomNS    string     `xml:"xmlns:atom,attr"`
	ContentNS string     `xml:"xmlns:content,attr"`
	Channel   rssChannel `xml:"channel"`
}

type rssChannel struct {
	Title         string     `xml:"title"`
	Link          string     `xml:"link"`
	Description   string     `xml:"description"`
	Language      string     `xml:"language,omitempty"`
	LastBuildDate string     `xml:"lastBuildDate,omitempty"`
	AtomLinks     []feedLink `xml:"atom:link"`
	Items         []rssItem  `xml:"item"`
}

type feedLink struct {
	Rel  string `xml:"rel,attr"`
	Href string `xml:"href,attr"`
	Type string `xml:"type,attr,omitempty"`
}

type rssItem struct {
	Title       string         `xml:"title"`
	Link        string         `xml:"link"`
	GUID        rssGUID        `xml:"guid"`
	PubDate     string         `xml:"pubDate,omitempty"`
	Author      string         `xml:"author,omitempty"`
	Description string         `xml:"description"`
	Content     string         `xml:"content:encoded,omitempty"`
	Source      *rssSource     `xml:"source,omitempty"`
	Categories  []string       `xml:"category,omitempty"`
	Enclosures  []rssEnclosure `xml:"enclosure,omitempty"`
}

type rssGUID struct {
	Value       string `xml:",chardata"`
	IsPermaLink string `xml:"isPermaLink,attr,omitempty"`
}

type rssSource struct {
	Value string `xml:",chardata"`
	URL   string `xml:"url,attr"`
}

type rssEnclosure struct {
	URL    string `xml:"url,attr"`
	Length int64  `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}

func serializeRSSUnreadFeed(doc unreadFeedDocument) ([]byte, error) {
	channel := rssChannel{
		Title:         feedTitle(doc.user),
		Link:          doc.origin + "/",
		Description:   feedDescription(doc.user),
		Language:      feedLanguage(doc.user),
		LastBuildDate: doc.updatedAt.UTC().Format(time.RFC1123Z),
		AtomLinks:     make([]feedLink, 0, 2),
		Items:         make([]rssItem, 0, len(doc.entries)),
	}

	channel.AtomLinks = append(channel.AtomLinks, feedLink{
		Rel:  "self",
		Href: doc.selfURL,
		Type: rssContentType,
	})
	if doc.nextURL != "" {
		channel.AtomLinks = append(channel.AtomLinks, feedLink{
			Rel:  "next",
			Href: doc.nextURL,
			Type: rssContentType,
		})
	}

	for _, entry := range doc.entries {
		item := rssItem{
			Title:       entry.Title,
			Link:        entry.URL,
			GUID:        rssGUID{Value: unreadEntryGUID(entry), IsPermaLink: "false"},
			PubDate:     entry.Date.UTC().Format(time.RFC1123Z),
			Author:      entry.Author,
			Description: entry.Content,
			Content:     entry.Content,
			Categories:  append([]string{}, entry.Tags...),
		}

		if entry.Feed != nil {
			if entry.Feed.Title != "" && entry.Feed.FeedURL != "" {
				item.Source = &rssSource{Value: entry.Feed.Title, URL: entry.Feed.FeedURL}
			}
		}

		for _, enclosure := range entry.Enclosures {
			if enclosure.URL == "" {
				continue
			}
			item.Enclosures = append(item.Enclosures, rssEnclosure{
				URL:    enclosure.URL,
				Length: enclosure.Size,
				Type:   enclosure.MimeType,
			})
		}

		channel.Items = append(channel.Items, item)
	}

	document := rssFeedDocument{
		Version:   "2.0",
		AtomNS:    rssAtomNamespace,
		ContentNS: rssContentModule,
		Channel:   channel,
	}

	return marshalXML(document)
}

// ---------------------------------------------------------------------------
// Atom 1.0
// ---------------------------------------------------------------------------

type atomFeedDocument struct {
	XMLName   xml.Name    `xml:"feed"`
	Namespace string      `xml:"xmlns,attr"`
	Title     string      `xml:"title"`
	Subtitle  string      `xml:"subtitle,omitempty"`
	ID        string      `xml:"id"`
	Updated   string      `xml:"updated"`
	Links     []feedLink  `xml:"link"`
	Entries   []atomEntry `xml:"entry"`
}

type atomEntry struct {
	Title      string         `xml:"title"`
	ID         string         `xml:"id"`
	Updated    string         `xml:"updated"`
	Published  string         `xml:"published,omitempty"`
	Links      []feedLink     `xml:"link"`
	Author     *atomAuthor    `xml:"author,omitempty"`
	Content    *atomContent   `xml:"content"`
	Summary    string         `xml:"summary,omitempty"`
	Categories []atomCategory `xml:"category,omitempty"`
	Source     *atomSource    `xml:"source,omitempty"`
}

type atomContent struct {
	Type string `xml:"type,attr"`
	Body string `xml:",chardata"`
}

type atomAuthor struct {
	Name string `xml:"name"`
}

type atomCategory struct {
	Term string `xml:"term,attr"`
}

type atomSource struct {
	Title string `xml:"title"`
	ID    string `xml:"id,omitempty"`
}

func serializeAtomUnreadFeed(doc unreadFeedDocument) ([]byte, error) {
	feed := atomFeedDocument{
		Namespace: atomNamespace,
		Title:     feedTitle(doc.user),
		Subtitle:  feedDescription(doc.user),
		ID:        unreadFeedID(doc.user.ID),
		Updated:   doc.updatedAt.UTC().Format(time.RFC3339),
		Links:     make([]feedLink, 0, 3),
		Entries:   make([]atomEntry, 0, len(doc.entries)),
	}

	feed.Links = append(feed.Links,
		feedLink{Rel: "self", Href: doc.selfURL, Type: atomContentType},
		feedLink{Rel: "alternate", Href: doc.origin + "/", Type: "text/html"},
	)
	if doc.nextURL != "" {
		feed.Links = append(feed.Links, feedLink{Rel: "next", Href: doc.nextURL, Type: atomContentType})
	}

	for _, entry := range doc.entries {
		atomEntry := atomEntry{
			Title:     entry.Title,
			ID:        unreadEntryGUID(entry),
			Updated:   entry.ChangedAt.UTC().Format(time.RFC3339),
			Published: entry.Date.UTC().Format(time.RFC3339),
			Links:     []feedLink{{Rel: "alternate", Href: entry.URL, Type: "text/html"}},
			Content:   &atomContent{Type: "html", Body: entry.Content},
			Summary:   entry.Content,
		}

		if entry.Author != "" {
			atomEntry.Author = &atomAuthor{Name: entry.Author}
		}

		for _, tag := range entry.Tags {
			atomEntry.Categories = append(atomEntry.Categories, atomCategory{Term: tag})
		}

		if entry.Feed != nil && entry.Feed.Title != "" {
			atomEntry.Source = &atomSource{Title: entry.Feed.Title, ID: entry.Feed.FeedURL}
		}

		feed.Entries = append(feed.Entries, atomEntry)
	}

	return marshalXML(feed)
}

func marshalXML(document any) ([]byte, error) {
	var buffer bytes.Buffer
	buffer.WriteString(xml.Header)

	encoder := xml.NewEncoder(&buffer)
	encoder.Indent("", "  ")
	if err := encoder.Encode(document); err != nil {
		return nil, fmt.Errorf("unable to serialize unread feed: %w", err)
	}

	return buffer.Bytes(), nil
}
