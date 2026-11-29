package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/shakfu/gilda/tool"
)

// webFetchDefaultMaxBytes caps a single fetch at ~256KB of text. The number
// is small on purpose: a successful fetch becomes part of the next model
// turn's prompt, and uncapped HTML easily exhausts a context window.
const webFetchDefaultMaxBytes = 256 * 1024

// webFetchTimeout bounds a single fetch. Streaming tools are visible mid-
// flight, so a long timeout is acceptable; we still want to prevent runaway
// hangs against unresponsive hosts.
const webFetchTimeout = 30 * time.Second

// webFetchChunkBytes is the read/emit granularity. Small enough that the UI
// sees several chunks for typical pages (~tens of KB), large enough that we
// don't drown the event channel for big payloads.
const webFetchChunkBytes = 4 * 1024

// ErrBlockedAddress is returned when a fetch resolves to an address on
// the local machine or a private network. The URL is chosen by the model,
// and a model's context can include text fetched from the open web, so
// "the model asked for it" is not evidence the user wanted it.
var ErrBlockedAddress = errors.New("refusing to fetch a non-public address")

// cgnatNet is RFC 6598 shared address space. net.IP.IsPrivate does not
// cover it, but it is routable only inside a carrier or LAN, so it is not
// a legitimate target for this tool.
var cgnatNet = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// blockedIP reports whether ip is somewhere a web fetch has no business
// reaching: the loopback interface, a private LAN, link-local space
// (which includes the 169.254.169.254 cloud-metadata endpoint), or a
// multicast / unspecified address.
func blockedIP(ip net.IP) bool {
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	return ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() ||
		cgnatNet.Contains(ip)
}

// WebFetchOptions configures WebFetchTool.
type WebFetchOptions struct {
	// AllowPrivateNetwork lifts the address guard. Off by default; a
	// user who wants the agent reading http://localhost:8080 has to say
	// so, because the model cannot be the one to decide that.
	AllowPrivateNetwork bool
}

// newWebFetchClient builds the HTTP client used for a fetch. The address
// check lives in Dialer.Control rather than on the parsed URL because
// Control runs after DNS resolution with the address actually about to
// be dialled — a hostname that resolves to 127.0.0.1, or one that
// re-resolves between check and connect, is caught there and nowhere
// else.
func newWebFetchClient(allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	if !allowPrivate {
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("%w: %s", ErrBlockedAddress, address)
			}
			ip := net.ParseIP(host)
			if ip == nil || blockedIP(ip) {
				return fmt.Errorf("%w: %s", ErrBlockedAddress, host)
			}
			return nil
		}
	}
	return &http.Client{
		Transport: &http.Transport{
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: webFetchTimeout,
		},
		// Each redirect hop is a fresh URL the model never saw; re-check
		// the scheme on every one so an http(s) start cannot be bounced
		// into file:// or a custom scheme.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return validateFetchURL(req.URL)
		},
	}
}

// validateFetchURL enforces the scheme allowlist. Address-level checks
// happen in the dialer; this is only about the scheme.
func validateFetchURL(u *url.URL) error {
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return nil
	default:
		return fmt.Errorf("url must be http(s), got %q", u.Scheme)
	}
}

type webFetchArgs struct {
	URL      string `json:"url"`
	MaxBytes int    `json:"max_bytes,omitempty"`
}

// WebFetchTool fetches an http(s) URL and returns its body as text. HTML is best-effort
// reduced to readable text (scripts and styles stripped, tags removed, whitespace
// collapsed); other text types pass through unchanged. The body is truncated to MaxBytes
// (default ~256KB) so the agent can't pull an unbounded payload into its next prompt.
// Each chunk is published as a StepToolStream event as it arrives.
func WebFetchTool(opts WebFetchOptions) tool.Tool {
	client := newWebFetchClient(opts.AllowPrivateNetwork)
	t, err := tool.New(tool.Def{
		Name:        "web_fetch",
		Description: "Fetches an http(s) URL and returns its body as text. Use for reading webpages, public docs, or any HTTP-served text content. HTML is reduced to readable text; binary or non-text responses are rejected. Only publicly routable addresses are reachable: loopback, LAN, and link-local addresses are refused.",
		Schema: object(map[string]any{
			"url":       prop("string", "Absolute http(s) URL to fetch"),
			"max_bytes": prop("integer", "Optional truncation cap in bytes; defaults to 262144"),
		}, "url"),
		Paths: func(json.RawMessage) ([]string, error) { return nil, nil },
		Hosts: func(args json.RawMessage) ([]string, error) {
			var in webFetchArgs
			if err := json.Unmarshal(args, &in); err != nil {
				return nil, err
			}
			h, err := tool.HostOf(strings.TrimSpace(in.URL))
			if err != nil {
				return nil, err
			}
			return []string{h}, nil
		},
		Label: func(args json.RawMessage) string {
			var in webFetchArgs
			_ = json.Unmarshal(args, &in)
			return "fetch " + in.URL
		},
		Run: func(ctx context.Context, args json.RawMessage) (tool.Result, error) {
			var in webFetchArgs
			if err := json.Unmarshal(args, &in); err != nil {
				return tool.Result{}, err
			}
			out, err := fetchWeb(ctx, in, client, func(chunk string) {
				PublishStep(ctx, StepEvent{Kind: StepToolStream, Name: "web_fetch", Text: chunk})
			})
			if err != nil && out != "" && ctx.Err() == nil {
				// A failure after some of the body arrived: the model sees both.
				return tool.Result{Output: out + "\n\nError: " + err.Error(), Failed: true}, nil
			}
			return tool.Result{Output: out}, err
		},
	})
	if err != nil {
		panic(err) // a fixed definition
	}
	return t
}

// fetchWeb fetches in.URL, passes each chunk of text to send as it arrives, and returns the
// text. On a read error after the first chunk it returns the text so far with the error.
func fetchWeb(ctx context.Context, in webFetchArgs, client *http.Client, send func(string)) (string, error) {
	if strings.TrimSpace(in.URL) == "" {
		return "", fmt.Errorf("url is required")
	}
	parsed, err := url.Parse(strings.TrimSpace(in.URL))
	if err != nil {
		return "", fmt.Errorf("parse url: %w", err)
	}
	if err := validateFetchURL(parsed); err != nil {
		return "", err
	}
	maxBytes := in.MaxBytes
	if maxBytes <= 0 {
		maxBytes = webFetchDefaultMaxBytes
	}

	fetchCtx, cancel := context.WithTimeout(ctx, webFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", "margo-web-fetch/1.0")
	req.Header.Set("Accept", "text/html,text/plain,application/json,text/*;q=0.9,*/*;q=0.1")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("http %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}

	ctype := strings.ToLower(resp.Header.Get("Content-Type"))
	if !isTextContentType(ctype) {
		return "", fmt.Errorf("non-text content type: %s", ctype)
	}

	var out strings.Builder
	emit := func(s string) {
		out.WriteString(s)
		send(s)
	}
	truncated := func() { emit(fmt.Sprintf("\n\n[truncated at %d bytes]", maxBytes)) }
	limited := io.LimitReader(resp.Body, int64(maxBytes)+1)

	// HTML needs the whole payload before tags can be stripped, since a chunk boundary may
	// fall inside a tag. Other text is passed on chunk by chunk. Both honour maxBytes.
	if strings.Contains(ctype, "html") {
		body, err := io.ReadAll(limited)
		if err != nil {
			return "", fmt.Errorf("read: %w", err)
		}
		cut := len(body) > maxBytes
		if cut {
			body = body[:maxBytes]
		}
		text := htmlToText(string(body))
		for i := 0; i < len(text); i += webFetchChunkBytes {
			emit(text[i:min(i+webFetchChunkBytes, len(text))])
		}
		if cut {
			truncated()
		}
		return out.String(), nil
	}

	buf := make([]byte, webFetchChunkBytes)
	read := 0
	for {
		n, rerr := limited.Read(buf)
		if n > 0 {
			if take := min(n, maxBytes-read); take > 0 {
				emit(string(buf[:take]))
				read += take
			}
			if read >= maxBytes {
				truncated()
				return out.String(), nil
			}
		}
		if rerr == io.EOF {
			return out.String(), nil
		}
		if rerr != nil {
			return out.String(), fmt.Errorf("read: %w", rerr)
		}
	}
}

// isTextContentType returns true for content types the agent can reasonably
// consume as text. We reject binary types up front so the stream doesn't
// emit garbage bytes that bloat the next model prompt.
func isTextContentType(ctype string) bool {
	if ctype == "" {
		// Server omitted Content-Type. Allow it — many text endpoints do.
		return true
	}
	if strings.HasPrefix(ctype, "text/") {
		return true
	}
	if strings.Contains(ctype, "json") || strings.Contains(ctype, "xml") {
		return true
	}
	return false
}

// Go's RE2 doesn't support backreferences, so script/style are matched with
// two separate non-greedy patterns instead of a single alternation with \1.
var (
	scriptRe    = regexp.MustCompile(`(?is)<script[^>]*>.*?</\s*script\s*>`)
	styleRe     = regexp.MustCompile(`(?is)<style[^>]*>.*?</\s*style\s*>`)
	tagRe       = regexp.MustCompile(`<[^>]+>`)
	wsRe        = regexp.MustCompile(`[ \t\f\v]+`)
	blankLineRe = regexp.MustCompile(`\n\s*\n\s*\n+`)
)

// htmlToText is a deliberately crude HTML-to-text reducer: drops <script> /
// <style> blocks entirely, strips remaining tags, decodes a handful of common
// entities, and collapses whitespace. The goal is "good enough for an LLM
// summary"; we are not building a renderer.
func htmlToText(html string) string {
	s := scriptRe.ReplaceAllString(html, "")
	s = styleRe.ReplaceAllString(s, "")
	s = tagRe.ReplaceAllString(s, " ")
	s = strings.NewReplacer(
		"&nbsp;", " ",
		"&amp;", "&",
		"&lt;", "<",
		"&gt;", ">",
		"&quot;", `"`,
		"&#39;", "'",
		"&apos;", "'",
	).Replace(s)
	s = wsRe.ReplaceAllString(s, " ")
	s = blankLineRe.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}
