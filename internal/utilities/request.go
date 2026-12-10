package utilities

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/supabase/auth/internal/conf"
)

var dynamicRedirectCache sync.Map

// GetIPAddress returns the real IP address of the HTTP request. It parses the
// X-Forwarded-For header.
func GetIPAddress(r *http.Request) string {
	if r.Header != nil {
		xForwardedFor := r.Header.Get("X-Forwarded-For")
		if xForwardedFor != "" {
			ips := strings.Split(xForwardedFor, ",")
			for i := range ips {
				ips[i] = strings.TrimSpace(ips[i])
			}

			for _, ip := range ips {
				if ip != "" {
					parsed := net.ParseIP(ip)
					if parsed == nil {
						continue
					}

					return parsed.String()
				}
			}
		}
	}

	ipPort := r.RemoteAddr
	ip, _, err := net.SplitHostPort(ipPort)
	if err != nil {
		return ipPort
	}

	return ip
}

// GetBodyBytes reads the whole request body properly into a byte array.
func GetBodyBytes(req *http.Request) ([]byte, error) {
	if req.Body == nil || req.Body == http.NoBody {
		return nil, nil
	}

	originalBody := req.Body
	defer SafeClose(originalBody)

	buf, err := io.ReadAll(originalBody)
	if err != nil {
		return nil, err
	}

	req.Body = io.NopCloser(bytes.NewReader(buf))

	return buf, nil
}

func GetReferrer(r *http.Request, config *conf.GlobalConfiguration) string {
	// try get redirect url from query or post data first
	reqref := getRedirectTo(r)
	if IsRedirectURLValid(config, reqref) {
		return reqref
	}

	// instead try referrer header value
	reqref = r.Referer()
	if IsRedirectURLValid(config, reqref) {
		return reqref
	}

	return config.SiteURL
}

func IsRedirectURLValid(config *conf.GlobalConfiguration, redirectURL string) bool {
	if redirectURL == "" {
		return false
	}

	base, berr := url.Parse(config.SiteURL)
	refurl, rerr := url.Parse(redirectURL)

	// As long as the referrer came from the site, we will redirect back there
	if berr == nil && rerr == nil && base.Hostname() == refurl.Hostname() {
		return true
	}

	// For case when user came from mobile app or other permitted resource - redirect back
	for _, pattern := range config.URIAllowListMap {
		if pattern.Match(redirectURL) {
			return true
		}
	}

	return isDynamicRedirectURLValid(config, redirectURL)
}

func isDynamicRedirectURLValid(config *conf.GlobalConfiguration, redirectURL string) bool {
	if config == nil || !config.DynamicRedirectValidator.Enabled || config.DynamicRedirectValidator.URL == "" {
		return false
	}
	projectRef := strings.TrimSpace(config.ProjectRef)
	if projectRef == "" {
		return false
	}
	refurl, err := url.Parse(redirectURL)
	if err != nil || refurl.Scheme != "https" || refurl.Hostname() == "" {
		return false
	}
	cacheKey := strings.TrimSpace(config.DynamicRedirectValidator.URL) + "|" + projectRef + "|" + strings.ToLower(refurl.Hostname())
	if cached, ok := dynamicRedirectCache.Load(cacheKey); ok {
		if expires, ok := cached.(time.Time); ok && time.Now().Before(expires) {
			return true
		}
		dynamicRedirectCache.Delete(cacheKey)
	}

	body, err := json.Marshal(map[string]string{
		"project_ref": projectRef,
		"redirect_to": redirectURL,
	})
	if err != nil {
		return false
	}
	req, err := http.NewRequest(http.MethodPost, config.DynamicRedirectValidator.URL, bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	if token := strings.TrimSpace(config.DynamicRedirectValidator.Token); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	timeout := time.Duration(config.DynamicRedirectValidator.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer SafeClose(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	var result struct {
		Allowed bool `json:"allowed"`
		Data    struct {
			Allowed bool `json:"allowed"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return false
	}
	if !result.Allowed && !result.Data.Allowed {
		return false
	}
	ttl := time.Duration(config.DynamicRedirectValidator.CacheTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	dynamicRedirectCache.Store(cacheKey, time.Now().Add(ttl))
	return true
}

// getRedirectTo tries extract redirect url from header or from query params
func getRedirectTo(r *http.Request) (reqref string) {
	reqref = r.Header.Get("redirect_to")
	if reqref != "" {
		return
	}

	if err := r.ParseForm(); err == nil {
		reqref = r.Form.Get("redirect_to")
	}

	return
}
