package gateway

import (
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"mtg-price-checker-sg/gateway/util"
	"mtg-price-checker-sg/pkg/config"
	"os"
	"sync"
	"sync/atomic"

	"github.com/gocolly/colly/v2"
)

var browserUserAgents = []string{
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/135.0.0.0 Safari/537.36",
	"Mozilla/5.0 (Macintosh; Intel Mac OS X 14_4_0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/135.0.0.0 Safari/537.36",
	"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36",
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:137.0) Gecko/20100101 Firefox/137.0",
	"Mozilla/5.0 (Macintosh; Intel Mac OS X 14.4; rv:137.0) Gecko/20100101 Firefox/137.0",
	"Mozilla/5.0 (Macintosh; Intel Mac OS X 14_4_0) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.4 Safari/605.1.15",
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Edg/135.0.3179.98 Chrome/135.0.0.0 Safari/537.36",
}

func RandomBrowserUserAgent() string {
	if len(browserUserAgents) == 0 {
		return "Mozilla/5.0"
	}
	return browserUserAgents[rand.IntN(len(browserUserAgents))]
}

var dedicatedProxyRoundRobin atomic.Uint64

// NextDedicatedProxyURL returns the next dedicated proxy URL in global round-robin order over
// util.GetDedicatedProxyURLs(). After the last URL, rotation continues from the first.
func NextDedicatedProxyURL() (string, bool) {
	urls := util.GetDedicatedProxyURLs()
	if len(urls) == 0 {
		return "", false
	}
	n := uint64(len(urls))
	seq := dedicatedProxyRoundRobin.Add(1)
	idx := (seq - 1) % n
	return urls[idx], true
}

// Collector constructors and top-level configuration.
func NewOptimizedCollector(ctx context.Context) *colly.Collector {
	c := colly.NewCollector(
		colly.StdlibContext(ctx),
	)
	configureRequestOptimizations(c)
	return c
}

func NewOptimizedCollectorNoRetry(ctx context.Context) *colly.Collector {
	c := colly.NewCollector(
		colly.StdlibContext(ctx),
	)
	configureRequestOptimizations(c)
	return c
}

func NewOptimizedCollectorNoRetryDirect(ctx context.Context) *colly.Collector {
	c := colly.NewCollector(
		colly.StdlibContext(ctx),
	)
	configureRequestOptimizations(c)
	forceCollectorDirectProxy(c)
	return c
}

func NewOptimizedCollectorForBinderpos(ctx context.Context) *colly.Collector {
	c := colly.NewCollector(
		colly.StdlibContext(ctx),
	)
	configureRequestOptimizations(c)
	return c
}

func ConfigureRequestOptimizations(c *colly.Collector) {
	configureRequestOptimizations(c)
}

func ConfigureRequestOptimizationsNoRetry(c *colly.Collector) {
	configureRequestOptimizations(c)
}

func forceCollectorDirectProxy(c *colly.Collector) {
	c.SetProxyFunc(nil)
	c.OnRequest(func(r *colly.Request) {
		if r == nil || r.Ctx == nil {
			return
		}
		r.Ctx.Put("last_proxy_mode", "direct")
		r.Ctx.Put("last_proxy_url", "")
	})
}

// Core request optimization pipeline. Gateway colly requests do not retry; each lookup is a single attempt.
func configureRequestOptimizations(c *colly.Collector) {
	applyCollectorDefaults(c)

	registerRequestHandler(c)
}

// Base collector defaults used by all optimized collectors.
func applyCollectorDefaults(c *colly.Collector) {
	c.DisableCookies()
	c.SetRequestTimeout(config.PerSiteTimeout)
}

// applyInitialProxy configures the transport for the first and only request for this collector, mirroring
// the prior "initial attempt" proxy policy without any follow-up attempts.
func applyInitialProxy(c *colly.Collector, overrideDedicatedProxyURL string) (string, string) {
	if !config.UseProxy {
		return clearProxy(c)
	}
	if overrideDedicatedProxyURL != "" {
		c.SetProxy(overrideDedicatedProxyURL)
		return "dedicated", overrideDedicatedProxyURL
	}
	if proxyURL, ok := NextDedicatedProxyURL(); ok {
		c.SetProxy(proxyURL)
		return "dedicated", proxyURL
	}
	return clearProxy(c)
}

// Colly callback registration helpers.
func registerRequestHandler(c *colly.Collector) {
	initialProxyMode, initialProxyURL := applyInitialProxy(c, "")
	c.OnRequest(func(r *colly.Request) {
		if r == nil || r.URL == nil {
			return
		}
		if err := waitForDomainRequestSlot(c.Context, r.URL); err != nil {
			log.Printf("Skipping request pacing for %s due to context cancellation: %v", r.URL, err)
			r.Abort()
			return
		}
		// Keep gzip only. Go's default client does not transparently decode brotli ("br").
		r.Headers.Set("Accept-Encoding", "gzip")
		r.Headers.Set("User-Agent", RandomBrowserUserAgent())
		seedProxyContextIfMissing(r.Ctx, initialProxyMode, initialProxyURL)
	})
}

func seedProxyContextIfMissing(ctx *colly.Context, initialProxyMode, initialProxyURL string) {
	if ctx == nil {
		return
	}

	// Proxy context is considered initialized once mode exists.
	// Direct mode intentionally uses an empty proxy URL.
	if ctx.Get("last_proxy_mode") != "" {
		return
	}

	ctx.Put("last_proxy_mode", initialProxyMode)
	ctx.Put("last_proxy_url", initialProxyURL)
}

// VisitWithProxyInfo wraps collector visit errors with the selected proxy context.
func VisitWithProxyInfo(c *colly.Collector, targetURL string) error {
	var proxyMu sync.Mutex
	var lastProxyMode string
	var lastProxyURL string

	c.OnRequest(func(r *colly.Request) {
		if r == nil || r.Ctx == nil {
			return
		}

		proxyMu.Lock()
		lastProxyMode = r.Ctx.Get("last_proxy_mode")
		lastProxyURL = r.Ctx.Get("last_proxy_url")
		proxyMu.Unlock()
	})

	err := c.Visit(targetURL)
	if err == nil {
		return nil
	}

	proxyMu.Lock()
	mode := lastProxyMode
	proxyURL := lastProxyURL
	proxyMu.Unlock()

	return fmt.Errorf("%w (%s)", err, formatProxyContext(mode, proxyURL))
}

// Proxy strategy helpers.
func clearProxy(c *colly.Collector) (string, string) {
	c.SetProxyFunc(nil)
	return "direct", ""
}

func formatProxyContext(mode, proxyURL string) string {
	if mode == "" {
		mode = "unknown"
	}

	return fmt.Sprintf("proxy_mode=%s proxy=%s", mode, resolveProxyLabel(mode, proxyURL))
}

func resolveProxyLabel(mode, proxyURL string) string {
	if proxyURL == "" {
		return "none"
	}

	switch mode {
	case "direct":
		return "none"
	case "shared":
		if sharedProxyURL := os.Getenv("PROXY_URL"); sharedProxyURL != "" && sharedProxyURL == proxyURL {
			return "PROXY_URL"
		}
		return "shared-configured"
	case "dedicated":
		if label := dedicatedProxyEnvLabel(proxyURL); label != "" {
			return label
		}
		return "dedicated-configured"
	default:
		return "configured"
	}
}

func dedicatedProxyEnvLabel(proxyURL string) string {
	dedicatedProxies := util.GetDedicatedProxy()
	for idx, proxy := range dedicatedProxies {
		candidateURL, ok := util.BuildDedicatedProxyURL(proxy)
		if !ok {
			continue
		}
		if candidateURL == proxyURL {
			return fmt.Sprintf("DEDICATED_PROXY_%d", idx+1)
		}
	}

	return ""
}
