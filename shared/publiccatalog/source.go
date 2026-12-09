// Package publiccatalog indexes public catalog metadata, independently of playback.
// It never fetches episodes, creates accounts, resolves media, or spends unlocks.
package publiccatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

type Title struct {
	Provider, ID, Name, Cover, Description, Language, LanguageCode, Edition, CanonicalURL string
	Episodes                                                                              int
}
type Page struct {
	Number, Pages, ExpectedTotal int
	Titles                       []Title
}
type Source struct{ Provider, BaseURL, RootPath string }

var Sources = []Source{
	{"reelshort", "https://www.reelshort.com", "/movie-genres/all-movies"},
	{"dramabox", "https://www.dramabox.com", "/browse"},
}
var nextData = regexp.MustCompile(`(?s)<script\b[^>]*\bid=["']__NEXT_DATA__["'][^>]*>(.*?)</script>`)
var reelID = regexp.MustCompile(`^[a-fA-F0-9]{24}$`)
var boxID = regexp.MustCompile(`^[0-9]{6,32}$`)

func (s Source) PageURL(page int) string {
	path := s.RootPath
	if page > 1 {
		if s.Provider == "dramabox" {
			path = fmt.Sprintf("/browse/0/%d", page)
		} else {
			path += fmt.Sprintf("/%d", page)
		}
	}
	return strings.TrimRight(s.BaseURL, "/") + path
}

// Parse consumes only the catalog list in Next's public SSR JSON. It deliberately
// does not walk arbitrary embedded objects (which can contain episode payloads).
func (s Source) Parse(body []byte, page int) (Page, error) {
	out := Page{Number: page}
	m := nextData.FindSubmatch(body)
	if len(m) != 2 {
		return out, fmt.Errorf("catalog JSON missing")
	}
	var envelope struct {
		Props struct {
			PageProps json.RawMessage `json:"pageProps"`
		} `json:"props"`
	}
	if err := json.Unmarshal(m[1], &envelope); err != nil {
		return out, fmt.Errorf("invalid catalog JSON: %w", err)
	}
	switch s.Provider {
	case "reelshort":
		var p struct {
			Page  int `json:"page"`
			Total int `json:"total"`
			Pages int `json:"totalPage"`
			Books struct {
				Total int `json:"total_items"`
				Page  int `json:"page"`
				Books []struct {
					ID          string `json:"book_id"`
					Name        string `json:"book_title"`
					Cover       string `json:"book_pic"`
					Description string `json:"special_desc"`
					Episodes    int    `json:"chapter_count"`
				} `json:"books"`
			} `json:"tagBooks"`
		}
		if err := json.Unmarshal(envelope.Props.PageProps, &p); err != nil {
			return out, err
		}
		if p.Page != page || p.Books.Page != page {
			return out, fmt.Errorf("unexpected catalog page")
		}
		out.Pages, out.ExpectedTotal = p.Pages, p.Total
		if p.Books.Total != p.Total {
			return out, fmt.Errorf("inconsistent catalog total")
		}
		for _, b := range p.Books.Books {
			out.Titles = append(out.Titles, Title{Provider: s.Provider, ID: b.ID, Name: b.Name, Cover: b.Cover, Description: b.Description, Episodes: b.Episodes, Language: "English", LanguageCode: "en", CanonicalURL: s.BaseURL + "/movie/" + b.ID})
		}
	case "dramabox":
		var p struct {
			Page  int `json:"pageNo"`
			Pages int `json:"pages"`
			Books []struct {
				ID          string `json:"bookId"`
				Name        string `json:"bookName"`
				Cover       string `json:"cover"`
				Description string `json:"introduction"`
				Episodes    int    `json:"chapterCount"`
				Language    string `json:"language"`
				Code        string `json:"simpleLanguage"`
			} `json:"bookList"`
		}
		if err := json.Unmarshal(envelope.Props.PageProps, &p); err != nil {
			return out, err
		}
		if p.Page != page {
			return out, fmt.Errorf("unexpected catalog page")
		}
		out.Pages = p.Pages
		// DramaBox advertises pages, not an exact unique-title total. Do not
		// infer a count from page size: its pages contain repeated titles.
		for _, b := range p.Books {
			out.Titles = append(out.Titles, Title{Provider: s.Provider, ID: b.ID, Name: b.Name, Cover: b.Cover, Description: b.Description, Episodes: b.Episodes, Language: b.Language, LanguageCode: b.Code, CanonicalURL: s.BaseURL + "/drama/" + b.ID})
		}
	default:
		return out, fmt.Errorf("unknown provider")
	}
	if out.Pages < 1 || out.Pages > 5000 || page > out.Pages || len(out.Titles) == 0 {
		return out, fmt.Errorf("invalid or empty catalog page")
	}
	for i := range out.Titles {
		t := &out.Titles[i]
		t.Name = strings.TrimSpace(t.Name)
		valid := reelID.MatchString(t.ID)
		if s.Provider == "dramabox" {
			valid = boxID.MatchString(t.ID)
		}
		if !valid || t.Name == "" || t.Episodes < 0 {
			return out, fmt.Errorf("invalid catalog title")
		}
		if u, e := url.Parse(t.Cover); e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			t.Cover = ""
		}
	}
	return out, nil
}

func MetadataClient() *http.Client {
	return &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 4 || req.URL.Scheme != via[0].URL.Scheme || req.URL.Host != via[0].URL.Host {
			return fmt.Errorf("unexpected catalog redirect")
		}
		return nil
	}}
}

func fetchMetadataPage(ctx context.Context, client *http.Client, address string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "DramaCatalog/1.0 (public metadata indexing)")
	req.Header.Set("Accept", "text/html")
	response, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, "", &metadataHTTPError{status: response.StatusCode, retryAfter: response.Header.Get("Retry-After")}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, (8<<20)+1))
	if err != nil {
		return nil, "", err
	}
	if len(body) > 8<<20 {
		return nil, "", fmt.Errorf("metadata page too large")
	}
	return body, response.Request.URL.String(), nil
}

func (s Source) Fetch(ctx context.Context, client *http.Client, page int) (Page, error) {
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return Page{}, ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.PageURL(page), nil)
		if err != nil {
			return Page{}, err
		}
		req.Header.Set("User-Agent", "DramaCatalog/1.0 (public metadata indexing)")
		req.Header.Set("Accept", "text/html")
		response, err := client.Do(req)
		if err != nil {
			last = err
			continue
		}
		body, e := io.ReadAll(io.LimitReader(response.Body, (8<<20)+1))
		response.Body.Close()
		if e != nil {
			last = e
			continue
		}
		if len(body) > 8<<20 {
			return Page{}, fmt.Errorf("catalog page too large")
		}
		if response.StatusCode == 429 || response.StatusCode >= 500 {
			last = fmt.Errorf("catalog HTTP %d", response.StatusCode)
			continue
		}
		if response.StatusCode != 200 {
			return Page{}, fmt.Errorf("catalog HTTP %d", response.StatusCode)
		}
		return s.Parse(body, page)
	}
	return Page{}, last
}
