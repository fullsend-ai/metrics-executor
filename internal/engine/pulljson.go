package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/fullsend-ai/metrics-executor/internal/netguard"
)

// WorkflowSettings is the parsed form of a workflow's settings.json, as
// edited in orgpulse. Keep in sync with orgpulse internal/server/workflow_pulljson.go.
type WorkflowSettings struct {
	// PullJSONURL, when set, is fetched before the output script runs and
	// exposed to it as the `pulledJSON` global.
	PullJSONURL string `json:"pullJSONURL,omitempty"`
	// PullJSONBearerToken is sent with pullJSONURL. A value prefixed with @ is
	// resolved from the shared workflow token store at execution.
	PullJSONBearerToken string `json:"pullJSONBearerToken,omitempty"`
}

// ParseWorkflowSettings parses settings.json text. Empty text means no settings.
func ParseWorkflowSettings(text string) (WorkflowSettings, error) {
	var s WorkflowSettings
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return s, nil
	}
	if !strings.HasPrefix(trimmed, "{") {
		return s, errors.New("settings must be a JSON object")
	}
	if err := json.Unmarshal([]byte(trimmed), &s); err != nil {
		return s, fmt.Errorf("invalid settings JSON: %w", err)
	}
	s.PullJSONURL = strings.TrimSpace(s.PullJSONURL)
	s.PullJSONBearerToken = strings.TrimSpace(s.PullJSONBearerToken)
	if s.PullJSONURL != "" {
		if err := checkPullJSONURL(s.PullJSONURL); err != nil {
			return s, fmt.Errorf("pullJSONURL: %w", err)
		}
	}
	if strings.HasPrefix(s.PullJSONBearerToken, "@") && !workflowTokenKeyRe.MatchString(strings.TrimPrefix(s.PullJSONBearerToken, "@")) {
		return s, errors.New("pullJSONBearerToken token reference must be @ followed by letters, numbers, _ or -")
	}
	return s, nil
}

var workflowTokenKeyRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// checkPullJSONURL validates the URL's shape only. Address restrictions are
// enforced by netguard when the URL is dialed, which also covers DNS changes
// and redirects without a lookup on every execution.
func checkPullJSONURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("must use http or https scheme, got %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return errors.New("must have a hostname")
	}
	return nil
}

const (
	pullJSONCacheTTL      = 5 * time.Minute
	pullJSONTimeout       = 20 * time.Second
	pullJSONMaxBytes      = 20 << 20
	pullJSONCacheMaxBytes = 64 << 20
)

type pullJSONEntry struct {
	ready   chan struct{}
	body    []byte
	err     error
	expires time.Time
}

// jsonPuller fetches external JSON documents for workflows. Responses are
// cached per URL so several metrics on one dashboard share a single fetch,
// and concurrent requests for the same URL wait for the in-flight fetch.
// Only raw bytes are cached: each execution decodes its own copy, so scripts
// cannot mutate shared state.
type jsonPuller struct {
	client *http.Client
	ttl    time.Duration
	now    func() time.Time

	mu            sync.Mutex
	entries       map[string]*pullJSONEntry
	cacheBytes    int
	maxCacheBytes int
}

func newJSONPuller(allowPrivate bool, rootCAs *x509.CertPool) *jsonPuller {
	return &jsonPuller{
		client:        netguard.Client(pullJSONTimeout, allowPrivate, rootCAs),
		ttl:           pullJSONCacheTTL,
		now:           time.Now,
		entries:       make(map[string]*pullJSONEntry),
		maxCacheBytes: pullJSONCacheMaxBytes,
	}
}

// Pull returns the decoded JSON document at url.
func (p *jsonPuller) Pull(ctx context.Context, url, bearerToken string) (any, error) {
	body, err := p.fetch(ctx, url, bearerToken)
	if err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode JSON from %s: %w", url, err)
	}
	return out, nil
}

func (p *jsonPuller) fetch(ctx context.Context, url, bearerToken string) ([]byte, error) {
	cacheKey := pullJSONCacheKey(url, bearerToken)
	p.mu.Lock()
	now := p.now()
	if e, ok := p.entries[cacheKey]; ok {
		select {
		case <-e.ready:
			if now.Before(e.expires) {
				p.mu.Unlock()
				return e.body, nil
			}
		default:
			p.mu.Unlock()
			return waitEntry(ctx, e)
		}
	}
	p.pruneLocked(now)
	e := &pullJSONEntry{ready: make(chan struct{})}
	p.entries[cacheKey] = e
	p.mu.Unlock()

	// Detached from the caller so one cancelled request does not fail the
	// other executions waiting on the same fetch.
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pullJSONTimeout)
	body, err := p.get(fetchCtx, url, bearerToken)
	cancel()

	p.mu.Lock()
	e.body, e.err, e.expires = body, err, p.now().Add(p.ttl)
	close(e.ready)
	if err != nil {
		p.deleteLocked(cacheKey, e)
	} else {
		p.cacheBytes += len(body)
		p.evictLocked()
	}
	p.mu.Unlock()
	return body, err
}

func pullJSONCacheKey(url, bearerToken string) string {
	digest := sha256.Sum256([]byte(url + "\x00" + bearerToken))
	return fmt.Sprintf("%x", digest)
}

func waitEntry(ctx context.Context, e *pullJSONEntry) ([]byte, error) {
	select {
	case <-e.ready:
		return e.body, e.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *jsonPuller) pruneLocked(now time.Time) {
	for url, e := range p.entries {
		select {
		case <-e.ready:
			if !now.Before(e.expires) {
				p.deleteLocked(url, e)
			}
		default:
		}
	}
}

func (p *jsonPuller) evictLocked() {
	for p.cacheBytes > p.maxCacheBytes {
		var oldestKey string
		var oldest *pullJSONEntry
		for key, entry := range p.entries {
			select {
			case <-entry.ready:
				if oldest == nil || entry.expires.Before(oldest.expires) {
					oldestKey, oldest = key, entry
				}
			default:
			}
		}
		if oldest == nil {
			return
		}
		p.deleteLocked(oldestKey, oldest)
	}
}

func (p *jsonPuller) deleteLocked(key string, entry *pullJSONEntry) {
	if p.entries[key] != entry {
		return
	}
	delete(p.entries, key)
	p.cacheBytes -= len(entry.body)
}

func (p *jsonPuller) get(ctx context.Context, url, bearerToken string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("fetch %s: HTTP %d", url, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, pullJSONMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", url, err)
	}
	if len(body) > pullJSONMaxBytes {
		return nil, fmt.Errorf("fetch %s: response exceeds %d bytes", url, pullJSONMaxBytes)
	}
	if !json.Valid(bytes.TrimSpace(body)) {
		return nil, fmt.Errorf("fetch %s: response is not valid JSON", url)
	}
	return body, nil
}
