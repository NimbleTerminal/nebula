// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Package hntypeset parses Hacker News JSON feeds and renders them into
// constrained NT HTML/CSS documents. It is pure Go standard-library code shared
// between native Go nodes and WASI guest modules so both targets produce
// byte-for-byte identical documents.
package hntypeset

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"strconv"
	"strings"
)

// DefaultTitle is the default banner heading for rendered Hacker News documents.
const DefaultTitle = "Hacker News — Top Stories"

// Story holds a normalized Hacker News item ready for HTML typesetting.
type Story struct {
	ID          int64
	Title       string
	URL         string
	By          string
	Score       int64
	Descendants int64
	IDOnly      bool
}

type rawStoryItem struct {
	ID          int64  `json:"id"`
	ObjectID    string `json:"objectID"`
	Title       string `json:"title"`
	URL         string `json:"url"`
	By          string `json:"by"`
	Author      string `json:"author"`
	Score       int64  `json:"score"`
	Points      int64  `json:"points"`
	Descendants int64  `json:"descendants"`
	NumComments int64  `json:"num_comments"`
}

type rawStoryEnvelope struct {
	Stories []rawStoryItem `json:"stories"`
	Hits    []rawStoryItem `json:"hits"`
}

// NormalizeTitle trims whitespace and applies DefaultTitle when raw is empty.
func NormalizeTitle(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" {
		return DefaultTitle
	}
	return t
}

// ParsePayload parses Firebase top-story ID arrays, rich story arrays, or
// Algolia/envelope story objects up to limit items.
func ParsePayload(raw []byte, limit int) ([]Story, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("hn-typesetter: empty JSON payload")
	}

	switch trimmed[0] {
	case '[':
		// First try Firebase /v0/topstories.json format: [43912345, 43912100, ...]
		var ids []int64
		if err := json.Unmarshal(trimmed, &ids); err == nil {
			count := min(limit, len(ids))
			stories := make([]Story, 0, count)
			for i := range count {
				id := ids[i]
				itemURL := fmt.Sprintf("https://news.ycombinator.com/item?id=%d", id)
				stories = append(stories, Story{
					ID:     id,
					Title:  fmt.Sprintf("Hacker News Story #%d", id),
					URL:    itemURL,
					IDOnly: true,
				})
			}
			return stories, nil
		}

		// Otherwise decode an array of rich story objects.
		var items []rawStoryItem
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, fmt.Errorf("hn-typesetter: invalid stories array: %w", err)
		}
		return convertStoryItems(items, limit), nil

	case '{':
		var env rawStoryEnvelope
		if err := json.Unmarshal(trimmed, &env); err != nil {
			return nil, fmt.Errorf("hn-typesetter: invalid stories object: %w", err)
		}
		items := env.Stories
		if len(items) == 0 {
			items = env.Hits
		}
		return convertStoryItems(items, limit), nil

	default:
		return nil, fmt.Errorf("hn-typesetter: expected JSON array or object")
	}
}

func convertStoryItems(items []rawStoryItem, limit int) []Story {
	count := min(limit, len(items))
	stories := make([]Story, 0, count)
	for i := range count {
		it := items[i]
		id := it.ID
		if id == 0 && it.ObjectID != "" {
			if parsed, err := strconv.ParseInt(it.ObjectID, 10, 64); err == nil {
				id = parsed
			}
		}
		author := it.By
		if author == "" {
			author = it.Author
		}
		score := it.Score
		if score == 0 {
			score = it.Points
		}
		comments := it.Descendants
		if comments == 0 {
			comments = it.NumComments
		}
		title := strings.TrimSpace(it.Title)
		if title == "" {
			if id > 0 {
				title = fmt.Sprintf("Story #%d", id)
			} else {
				title = "Untitled Story"
			}
		}
		safeURL := sanitizeHTTPURL(it.URL)
		if safeURL == "" && id > 0 {
			safeURL = fmt.Sprintf("https://news.ycombinator.com/item?id=%d", id)
		}
		stories = append(stories, Story{
			ID:          id,
			Title:       title,
			URL:         safeURL,
			By:          author,
			Score:       score,
			Descendants: comments,
		})
	}
	return stories
}

func sanitizeHTTPURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return u.String()
}

func storyDomain(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	return strings.TrimPrefix(host, "www.")
}

// RenderHTML formats stories into constrained UTF-8 HTML/CSS markup ready for
// nthtml typesetting.
func RenderHTML(title string, stories []Story) []byte {
	var b bytes.Buffer
	b.WriteString(`<!doctype html>
<html>
<head>
<meta charset="utf-8">
<style>
  body { background-color: #f6f6ef; color: #1f1f1f; font-family: sans-serif; padding: 12px 16px; }
  .banner { background-color: #ff6600; color: #000000; padding: 6px 10px; font-weight: bold; }
  .story { padding: 6px 0; border-bottom: 1px solid #e4e4dc; }
  .rank { color: #666666; font-weight: bold; }
  .domain { color: #666666; font-size: 12px; }
  .meta { color: #555555; font-size: 12px; margin-top: 2px; }
  a { color: #111111; text-decoration: none; }
</style>
</head>
<body>
`)
	fmt.Fprintf(&b, `<div class="banner">%s (%d)</div>`+"\n", html.EscapeString(title), len(stories))
	if len(stories) == 0 {
		b.WriteString(`<p>No stories available.</p>`)
	} else {
		for i, s := range stories {
			rank := i + 1
			b.WriteString(`<div class="story">`)
			fmt.Fprintf(&b, `<span class="rank">%d.</span> `, rank)
			if s.URL != "" {
				fmt.Fprintf(&b, `<a href="%s">%s</a>`, html.EscapeString(s.URL), html.EscapeString(s.Title))
				if dom := storyDomain(s.URL); dom != "" {
					fmt.Fprintf(&b, ` <span class="domain">(%s)</span>`, html.EscapeString(dom))
				}
			} else {
				b.WriteString(html.EscapeString(s.Title))
			}
			if !s.IDOnly {
				by := s.By
				if by == "" {
					by = "anon"
				}
				fmt.Fprintf(
					&b,
					`<div class="meta">%d points by %s | %d comments</div>`,
					s.Score,
					html.EscapeString(by),
					s.Descendants,
				)
			} else if s.ID > 0 {
				fmt.Fprintf(&b, `<div class="meta">item id %d</div>`, s.ID)
			}
			b.WriteString("</div>\n")
		}
	}
	b.WriteString("</body>\n</html>\n")
	return b.Bytes()
}
