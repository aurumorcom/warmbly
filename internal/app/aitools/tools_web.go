package aitools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	htmltomarkdown "github.com/JohannesKaufmann/html-to-markdown/v2"
	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	wappalyzer "github.com/projectdiscovery/wappalyzergo"

	"github.com/warmbly/warmbly/internal/app/webhook"
	"github.com/warmbly/warmbly/internal/models"
	"github.com/warmbly/warmbly/internal/pkg/generation"
	"github.com/warmbly/warmbly/internal/pkg/safehttp"
	"github.com/warmbly/warmbly/internal/pkg/webread"
)

const (
	fetchMaxBytes            = 2 << 20 // 2 MB cap on a fetched page
	fetchMaxRunes            = 16000
	fetchMinRunes            = 200
	fetchEmptyRunes          = 80
	fetchTimeout             = 10 * time.Second
	fetchCacheTTL            = 15 * time.Minute
	fetchCachePrefx          = "aitools:fetch:"
	wappalyzerCatJSFramework = 12
)

var (
	mdLinkDest = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
	mdAutoLink = regexp.MustCompile(`<https?://[^>]+>`)
	mdBareURL  = regexp.MustCompile(`https?://\S+`)
)

var (
	wappalyzerOnce   sync.Once
	wappalyzerClient *wappalyzer.Wappalyze
)

// getWappalyzer lazily compiles the embedded fingerprint database once per process.
func getWappalyzer() *wappalyzer.Wappalyze {
	wappalyzerOnce.Do(func() {
		if wc, err := wappalyzer.New(); err == nil {
			wappalyzerClient = wc
		}
	})
	return wappalyzerClient
}

func (d Deps) registerWebTools(r *Registry) {
	r.Register(Tool{
		Name:        "search_web",
		Description: "Search the public web and return the top results (title, url, snippet). Use to find current information about a company or person.",
		InputSchema: objectSchema(map[string]any{
			"query": strProp("The search query."),
			"limit": intProp("Max results (1-10, default 5)."),
		}, "query"),
		Risk:            generation.RiskRead,
		RequiredOrgPerm: models.PermUseAI,
		RequiredAPIPerm: models.APIPermAIAgent,
		Handler:         d.searchWeb,
	})

	r.Register(Tool{
		Name:        "fetch_url",
		Description: "Fetch a public web page and return its content as Markdown. Only https public URLs are allowed; private and internal addresses are blocked.",
		InputSchema: objectSchema(map[string]any{
			"url": strProp("The https URL to fetch."),
		}, "url"),
		Risk:            generation.RiskRead,
		RequiredOrgPerm: models.PermUseAI,
		RequiredAPIPerm: models.APIPermAIAgent,
		Handler:         d.fetchURL,
	})
}

func (d Deps) searchWeb(ctx context.Context, inv Invocation, args json.RawMessage) (string, error) {
	in, err := decodeArgs[struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}](args)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(in.Query) == "" {
		return "", ErrInvalidArgs
	}
	client := d.Search
	if client == nil && d.WorkspaceSearch != nil {
		client = d.WorkspaceSearch(ctx, inv.OrgID)
	}
	if client == nil {
		return "", generation.ErrSearchNotConfigured
	}
	results, err := client.Search(ctx, in.Query, in.Limit)
	if err != nil {
		return "", err
	}
	return generation.FormatSearchResults(results), nil
}

func (d Deps) fetchURL(ctx context.Context, _ Invocation, args json.RawMessage) (string, error) {
	in, err := decodeArgs[struct {
		URL string `json:"url"`
	}](args)
	if err != nil {
		return "", err
	}
	raw := strings.TrimSpace(in.URL)
	// SSRF guard: reuse the webhook validator (https only, publicly routable,
	// no credentials, blocks localhost/metadata/private IPs).
	if err := webhook.ValidateOutboundURL(raw); err != nil {
		return "", err
	}

	cacheKey := fetchCachePrefx + hashURL(raw)
	if d.Cache != nil {
		var cached string
		if cerr := d.Cache.GetJSON(ctx, cacheKey, &cached); cerr == nil && cached != "" {
			return cached, nil
		}
	}

	// safehttp.Client re-blocks private IPs at dial time (defends against DNS
	// rebinding after the URL-string check).
	client := safehttp.Client(fetchTimeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "WarmblyBot/1.0 (+https://warmbly.com)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain;q=0.9,*/*;q=0.5")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, fetchMaxBytes))
	if err != nil {
		return "", err
	}

	rawBody, status, via := string(body), resp.StatusCode, ""
	finalURL := raw
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	isHTML := strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "html")

	var text string
	gotFromReader := false
	readWithReader := func() (bool, error) {
		p, rerr := d.Reader.Read(ctx, raw)
		if errors.Is(rerr, webread.ErrNotPublic) {
			return false, rerr
		}
		if rerr != nil || p == nil {
			return false, nil
		}
		rawBody, status, via = p.HTML, http.StatusOK, p.Via
		if strings.TrimSpace(p.URL) != "" {
			finalURL = p.URL
		}
		if strings.Contains(rawBody, "<") {
			text = htmlToMarkdown(rawBody, finalURL)
		} else {
			text = strings.TrimSpace(rawBody)
		}
		return true, nil
	}

	if d.Reader != nil && webread.Blocked(status) {
		var rerr error
		gotFromReader, rerr = readWithReader()
		if rerr != nil {
			return "", rerr
		}
	}
	if !gotFromReader {
		if isHTML {
			text = htmlToMarkdown(rawBody, finalURL)
		} else {
			text = strings.TrimSpace(rawBody)
		}
		if d.Reader != nil && status >= 200 && status < 300 && isHTML && needsJSRender(resp.Header, body, text) {
			if _, rerr := readWithReader(); rerr != nil {
				return "", rerr
			}
		}
	}

	text = truncateRunes(strings.TrimSpace(text), fetchMaxRunes)

	out := map[string]any{"url": raw, "status": status, "text": text}
	if via != "" {
		out["read_via"] = via
	}
	result, err := jsonResult(out)
	if err != nil {
		return "", err
	}
	if d.Cache != nil && status >= 200 && status < 400 {
		_ = d.Cache.SetJSON(ctx, cacheKey, result, fetchCacheTTL)
	}
	return result, nil
}

// htmlToMarkdown converts HTML to Markdown while resolving relative links against baseURL.
func htmlToMarkdown(rawHTML, baseURL string) string {
	var opts []converter.ConvertOptionFunc
	if strings.TrimSpace(baseURL) != "" {
		opts = append(opts, converter.WithDomain(baseURL))
	}
	md, err := htmltomarkdown.ConvertString(rawHTML, opts...)
	if err != nil {
		return strings.TrimSpace(rawHTML)
	}
	return strings.TrimSpace(md)
}

// visibleMarkdownRunes counts readable text runes without Markdown link or image destinations.
func visibleMarkdownRunes(markdown string) int {
	s := mdLinkDest.ReplaceAllString(markdown, "$1")
	s = mdAutoLink.ReplaceAllString(s, "")
	s = mdBareURL.ReplaceAllString(s, "")
	return len([]rune(strings.TrimSpace(s)))
}

// needsJSRender reports whether a 2xx HTML response is a thin or JS-rendered shell.
func needsJSRender(headers http.Header, body []byte, markdown string) bool {
	n := visibleMarkdownRunes(markdown)
	if n >= fetchMinRunes {
		return false
	}
	if n < fetchEmptyRunes {
		return true
	}
	wc := getWappalyzer()
	if wc == nil {
		return false
	}
	for _, info := range wc.FingerprintWithCats(headers, body) {
		if slices.Contains(info.Cats, wappalyzerCatJSFramework) {
			return true
		}
	}
	return false
}

func hashURL(u string) string {
	sum := sha256.Sum256([]byte(u))
	return hex.EncodeToString(sum[:])
}

// truncateRunes caps s to maxRunes runes (not bytes), appending an ellipsis
// when it trims, so a multi-byte UTF-8 sequence is never split mid-rune.
func truncateRunes(s string, maxRunes int) string {
	if len(s) <= maxRunes {
		return s // fast path: byte length <= rune cap means rune count is too
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}
