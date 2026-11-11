// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"math"
	"net/url"
	"strconv"
	"strings"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// HNTypesetterID is the native Go Hacker News typesetter node type identifier.
var HNTypesetterID = nodegraph.MustParseTypeID("transform/hn-typesetter@1")

// HNTypesetterDescriptor returns the NodeDescriptor for transform/hn-typesetter@1.
//
// Following Max/MSP semantics, leftmost inlet "json" is hot (triggers typesetting)
// while second inlet "limit" is cold (updates story limit state for subsequent
// evaluations without re-triggering on its own).
func HNTypesetterDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          HNTypesetterID,
			Description: "Typesets Hacker News stories JSON into a constrained NT HTML document.",
			Inlets: []nodegraph.PortDef{
				{Name: "json", Type: nodegraph.TypeJSON, Required: true, Description: "Hacker News stories or top-story IDs JSON (hot)."},
				{Name: "limit", Type: nodegraph.TypeNumber, Description: "Dynamic story count override 1..500 (cold)."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "document", Type: nodegraph.TypeDocument, Description: "Typeset NT HTML document."},
				{Name: "count", Type: nodegraph.TypeNumber, Description: "Number of stories rendered."},
			},
			Params: []nodegraph.ParamDef{
				{
					Name:        "limit",
					Type:        nodegraph.ParamInt,
					Default:     30,
					Min:         nodegraph.FloatBound(1),
					Max:         nodegraph.FloatBound(500),
					Description: "Maximum stories to typeset.",
				},
				{
					Name:        "title",
					Type:        nodegraph.ParamString,
					Default:     "Hacker News — Top Stories",
					Description: "Document banner heading.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		Factory: newHNTypesetterNode,
	}
}

type hnStory struct {
	ID          int64
	Title       string
	URL         string
	By          string
	Score       int64
	Descendants int64
	IDOnly      bool
}

type hnTypesetterNode struct {
	defaultLimit int
	title        string
}

func newHNTypesetterNode(init nebula.NodeInit) (nebula.Node, error) {
	limit := int(init.Params.Int("limit", 30))
	if limit < 1 || limit > 500 {
		return nil, fmt.Errorf("%w: limit %d outside 1..500", nodegraph.ErrInvalidParam, limit)
	}
	title := strings.TrimSpace(init.Params.String("title", "Hacker News — Top Stories"))
	if title == "" {
		title = "Hacker News — Top Stories"
	}
	return &hnTypesetterNode{
		defaultLimit: limit,
		title:        title,
	}, nil
}

func (n *hnTypesetterNode) OnInput(
	ctx context.Context,
	inlet string,
	val nebula.Value,
	state nebula.InletState,
	out nebula.Emitter,
) error {
	if inlet != "json" {
		return nil
	}
	rawJSON, ok := val.JSON()
	if !ok {
		return fmt.Errorf("%w: expected json value on inlet %q", nebula.ErrInvalidValue, inlet)
	}

	limit := n.defaultLimit
	if coldVal, hasCold := state.Get("limit"); hasCold {
		if num, ok := coldVal.Number(); ok && !math.IsNaN(num) {
			clamped := int(math.Round(num))
			clamped = max(1, min(500, clamped))
			limit = clamped
		}
	}

	stories, err := parseHNPayload(rawJSON, limit)
	if err != nil {
		return err
	}

	markup := renderHNHTML(n.title, stories)
	doc, err := nebula.NewDocument(n.title, markup)
	if err != nil {
		return err
	}
	docVal, err := nebula.DocumentValue(doc)
	if err != nil {
		return err
	}
	countVal, err := nebula.NumberValue(float64(len(stories)))
	if err != nil {
		return err
	}
	if err := out.Emit(ctx, "count", countVal); err != nil {
		return err
	}
	return out.Emit(ctx, "document", docVal)
}

func (n *hnTypesetterNode) Close() error { return nil }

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

func parseHNPayload(raw []byte, limit int) ([]hnStory, error) {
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
			stories := make([]hnStory, 0, count)
			for i := range count {
				id := ids[i]
				itemURL := fmt.Sprintf("https://news.ycombinator.com/item?id=%d", id)
				stories = append(stories, hnStory{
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

func convertStoryItems(items []rawStoryItem, limit int) []hnStory {
	count := min(limit, len(items))
	stories := make([]hnStory, 0, count)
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
		stories = append(stories, hnStory{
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

func renderHNHTML(title string, stories []hnStory) []byte {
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
