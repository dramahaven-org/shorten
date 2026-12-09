// Package shortenapi reads Shorten's first-party public SSR catalogue pages.
// It indexes title and entitlement metadata only; media identifiers and URLs
// are deliberately omitted from the parsed model and never requested.
package shortenapi

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	DefaultWebBase = "https://www.shorten.com"
	maxBodyBytes   = 16 << 20
)

var (
	flightPush   = regexp.MustCompile(`(?s)self\.__next_f\.push\((\[.*?\])\)</script>`)
	categoryLink = regexp.MustCompile(`href=["']https://(?:www\.)?shorten\.com/category/([a-z0-9-]+)`)
	metaTag      = regexp.MustCompile(`(?is)<meta\s+[^>]*(?:name|property)=["']%s["'][^>]*content=["']([^"']*)["'][^>]*>`)
	h1Tag        = regexp.MustCompile(`(?is)<h1[^>]*>(.*?)</h1>`)
	stripTags    = regexp.MustCompile(`(?is)<[^>]+>`)
)

type Config struct {
	WebBase string
	HTTP    *http.Client
}

type Client struct {
	webBase string
	http    *http.Client
}

func New(cfg Config) *Client {
	h := cfg.HTTP
	if h == nil {
		h = &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 4 || req.URL.Scheme != "https" || (req.URL.Host != "shorten.com" && req.URL.Host != "www.shorten.com") {
				return fmt.Errorf("shorten: unexpected redirect target %q (scheme %q, hops %d)", req.URL.Host, req.URL.Scheme, len(via))
			}
			return nil
		}}
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.WebBase), "/")
	if base == "" {
		base = DefaultWebBase
	}
	return &Client{webBase: base, http: h}
}

type CatalogItem struct {
	ID, Title, Cover, Description, CanonicalURL, ViewCount string
	EpisodeCount                                           int
	Tags, Genres                                           []string
}

type CatalogPage struct {
	Items                 []CatalogItem
	Page, PageSize, Total int
	NextPage              int
}

type VideoDetail struct {
	ID, Title, Cover, Description, ViewCount string
	EpisodeCount                             int
	Categories                               []string
}

type Chapter struct {
	ID         string
	Number     int
	Title      string
	Duration   int
	FeeType    int
	LockStatus int
	Premium    bool
	Locked     bool
	Type       string
}

type EpisodePage struct {
	Total   int
	Records []Chapter
}

type listData struct {
	Series []struct {
		Slug        string `json:"slug"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Source      string `json:"source"`
		Category    struct {
			StaticKey string `json:"static_key"`
		} `json:"category"`
		Categories []struct {
			StaticKey string `json:"static_key"`
		} `json:"categories"`
		Images struct {
			Image string `json:"image"`
		} `json:"images"`
		ViewCount string `json:"view_count"`
		Episode   struct {
			Total int `json:"total"`
		} `json:"episode"`
	} `json:"series"`
	Pagination struct {
		PerPage  json.Number `json:"per_page"`
		Current  int         `json:"current_page"`
		Next     *int        `json:"next_page"`
		From, To int
	} `json:"pagination"`
}

type episodeMetadata struct {
	Number   int    `json:"number"`
	Type     string `json:"type"`
	Duration int    `json:"duration"`
	Premium  bool   `json:"is_premium"`
	Locked   bool   `json:"is_locked"`
}

// CatalogSections discovers first-party category indexes plus the site's
// public editorial lists. It does not use external catalogue aggregators.
func (c *Client) CatalogSections(ctx context.Context) ([]string, error) {
	body, err := c.get(ctx, c.webBase+"/")
	if err != nil {
		return nil, err
	}
	sections := []string{"trending", "most-listed", "most-searched", "new-releases", "exclusive", "dubbed", "editors-picks"}
	seen := make(map[string]bool, len(sections))
	for _, section := range sections {
		seen[section] = true
	}
	for _, match := range categoryLink.FindAllSubmatch(body, -1) {
		section := "category/" + string(match[1])
		if !seen[section] {
			seen[section] = true
			sections = append(sections, section)
		}
	}
	return sections, nil
}

func (c *Client) CatalogPage(ctx context.Context, section string, page int) (CatalogPage, error) {
	if page < 1 || page > 1000 || !validSection(section) {
		return CatalogPage{}, fmt.Errorf("shorten: invalid catalogue section or page")
	}
	path := "/" + section
	if page > 1 {
		path += "/page/" + fmt.Sprint(page)
	}
	body, err := c.get(ctx, c.webBase+path)
	if err != nil {
		return CatalogPage{}, err
	}
	for _, flight := range flightStrings(body) {
		at := strings.Index(flight, `"data":{"series":[`)
		if at < 0 {
			continue
		}
		start := strings.IndexByte(flight[at+7:], '{')
		if start < 0 {
			continue
		}
		start += at + 7
		raw, ok := balancedJSON(flight, start, '{', '}')
		if !ok {
			continue
		}
		var data listData
		if err := json.Unmarshal([]byte(raw), &data); err != nil {
			continue
		}
		out := CatalogPage{Page: page, PageSize: 5}
		if n, err := data.Pagination.PerPage.Int64(); err == nil && n > 0 && n <= 100 {
			out.PageSize = int(n)
		}
		if data.Pagination.Current != page {
			return CatalogPage{}, fmt.Errorf("shorten: unexpected page %d for %s/%d", data.Pagination.Current, section, page)
		}
		if data.Pagination.Next != nil {
			out.NextPage = *data.Pagination.Next
		}
		for _, item := range data.Series {
			slug := strings.TrimSpace(item.Slug)
			title := strings.TrimSpace(item.Title)
			if !validID(slug) || title == "" {
				return CatalogPage{}, fmt.Errorf("shorten: invalid title in %s page %d", section, page)
			}
			cover := strings.TrimSpace(item.Images.Image)
			if cover != "" && !strings.HasPrefix(cover, "https://") {
				cover = "https://cdn.shorten.watch/" + strings.TrimLeft(cover, "/")
			}
			categories := make([]string, 0, len(item.Categories)+1)
			if strings.TrimSpace(item.Category.StaticKey) != "" {
				categories = append(categories, strings.TrimSpace(item.Category.StaticKey))
			}
			for _, category := range item.Categories {
				if v := strings.TrimSpace(category.StaticKey); v != "" {
					categories = append(categories, v)
				}
			}
			out.Items = append(out.Items, CatalogItem{ID: slug, Title: title, Cover: cover, Description: strings.TrimSpace(item.Description), ViewCount: strings.TrimSpace(item.ViewCount), EpisodeCount: item.Episode.Total,
				CanonicalURL: c.CanonicalURL(slug), Tags: categories, Genres: categories})
		}
		if len(out.Items) == 0 {
			return CatalogPage{}, fmt.Errorf("shorten: empty catalogue page %s/%d", section, page)
		}
		return out, nil
	}
	return CatalogPage{}, fmt.Errorf("shorten: SSR catalogue data missing for %s/%d", section, page)
}

// Series reads the public metadata panel. It parses episode entitlement flags
// only and never follows HLS IDs, subtitle URLs, or media URLs from the page.
func (c *Client) Series(ctx context.Context, id string) (VideoDetail, []Chapter, error) {
	if !validID(id) {
		return VideoDetail{}, nil, fmt.Errorf("shorten: invalid series id")
	}
	body, err := c.get(ctx, c.webBase+"/series/"+url.PathEscape(id))
	if err != nil {
		return VideoDetail{}, nil, err
	}
	var episodes []episodeMetadata
	found := false
	for _, flight := range flightStrings(body) {
		marker := `"episodes":[`
		at := strings.Index(flight, marker)
		if at < 0 {
			continue
		}
		start := at + len(`"episodes":`)
		raw, ok := balancedJSON(flight, start, '[', ']')
		if !ok || json.Unmarshal([]byte(raw), &episodes) != nil {
			continue
		}
		found = true
		break
	}
	if !found {
		return VideoDetail{}, nil, fmt.Errorf("shorten: episode metadata missing for %s", id)
	}
	name := meta(body, "og:title")
	name = strings.TrimPrefix(name, "Shorten Drama App - ")
	if name == "" {
		if m := h1Tag.FindSubmatch(body); len(m) == 2 {
			name = strings.TrimSpace(html.UnescapeString(stripTags.ReplaceAllString(string(m[1]), "")))
		}
	}
	description := meta(body, "og:description")
	cover := meta(body, "og:image")
	if name == "" || len(episodes) == 0 {
		return VideoDetail{}, nil, fmt.Errorf("shorten: incomplete detail metadata for %s", id)
	}
	out := make([]Chapter, 0, len(episodes))
	for _, episode := range episodes {
		if episode.Type != "episode" || episode.Number < 1 {
			continue
		}
		out = append(out, Chapter{ID: fmt.Sprint(episode.Number), Number: episode.Number, Title: fmt.Sprintf("Episode %d", episode.Number), Duration: episode.Duration,
			FeeType: boolInt(episode.Premium), LockStatus: boolInt(episode.Locked), Premium: episode.Premium, Locked: episode.Locked, Type: episode.Type})
	}
	if len(out) == 0 {
		return VideoDetail{}, nil, fmt.Errorf("shorten: no published episodes for %s", id)
	}
	return VideoDetail{ID: id, Title: html.UnescapeString(name), Cover: cover, Description: html.UnescapeString(description), EpisodeCount: len(out)}, out, nil
}

func (c *Client) Detail(ctx context.Context, id string) (VideoDetail, error) {
	d, _, err := c.Series(ctx, id)
	return d, err
}

func (c *Client) Episodes(ctx context.Context, id string, page, size int) (EpisodePage, error) {
	if page != 1 || size < 1 || size > 2000 {
		return EpisodePage{}, fmt.Errorf("shorten: invalid episode page")
	}
	d, episodes, err := c.Series(ctx, id)
	if err != nil {
		return EpisodePage{}, err
	}
	return EpisodePage{Total: d.EpisodeCount, Records: episodes}, nil
}

func (c *Client) CanonicalURL(id string) string {
	return "https://shorten.com/series/" + url.PathEscape(id)
}

func (c *Client) get(ctx context.Context, address string) ([]byte, error) {
	u, err := url.Parse(address)
	base, baseErr := url.Parse(c.webBase)
	if err != nil || baseErr != nil || u.Scheme != "https" || u.Host != base.Host || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("shorten: invalid public page URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Accept", "text/html")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("shorten: public page HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxBodyBytes {
		return nil, fmt.Errorf("shorten: public page too large")
	}
	return body, nil
}

func flightStrings(body []byte) []string {
	var out []string
	for _, match := range flightPush.FindAllSubmatch(body, -1) {
		var frame []json.RawMessage
		if json.Unmarshal(match[1], &frame) != nil || len(frame) < 2 {
			continue
		}
		var value string
		if json.Unmarshal(frame[1], &value) == nil {
			out = append(out, value)
		}
	}
	return out
}

func balancedJSON(source string, start int, open, close byte) (string, bool) {
	if start < 0 || start >= len(source) || source[start] != open {
		return "", false
	}
	depth, quoted, escaped := 0, false, false
	for i := start; i < len(source); i++ {
		ch := source[i]
		if quoted {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				quoted = false
			}
			continue
		}
		if ch == '"' {
			quoted = true
			continue
		}
		if ch == open {
			depth++
		} else if ch == close {
			depth--
			if depth == 0 {
				return source[start : i+1], true
			}
		}
	}
	return "", false
}

func validID(s string) bool {
	if len(s) < 1 || len(s) > 120 {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			continue
		}
		return false
	}
	return true
}

func validSection(s string) bool {
	if s == "" || strings.HasPrefix(s, "/") || strings.Contains(s, "..") {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '/' {
			continue
		}
		return false
	}
	return true
}

func meta(body []byte, key string) string {
	pattern := regexp.MustCompile(fmt.Sprintf(metaTag.String(), regexp.QuoteMeta(key)))
	if m := pattern.FindSubmatch(body); len(m) == 2 {
		return html.UnescapeString(strings.TrimSpace(string(m[1])))
	}
	return ""
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
