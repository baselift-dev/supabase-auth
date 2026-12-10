package utilities

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	tst "testing"

	"github.com/stretchr/testify/require"
	"github.com/supabase/auth/internal/conf"
)

func TestGetIPAddress(t *tst.T) {
	examples := []func(r *http.Request) string{
		func(r *http.Request) string {
			r.Header = nil
			r.RemoteAddr = "127.0.0.1:8080"

			return "127.0.0.1"
		},

		func(r *http.Request) string {
			r.Header = nil
			r.RemoteAddr = "incorrect"

			return "incorrect"
		},

		func(r *http.Request) string {
			r.Header = make(http.Header)
			r.RemoteAddr = "127.0.0.1:8080"

			return "127.0.0.1"
		},

		func(r *http.Request) string {
			r.Header = make(http.Header)
			r.RemoteAddr = "[::1]:8080"

			return "::1"
		},

		func(r *http.Request) string {
			r.Header = make(http.Header)
			r.RemoteAddr = "127.0.0.1:8080"
			r.Header.Add("X-Forwarded-For", "127.0.0.2")

			return "127.0.0.2"
		},

		func(r *http.Request) string {
			r.Header = make(http.Header)
			r.RemoteAddr = "127.0.0.1:8080"
			r.Header.Add("X-Forwarded-For", "127.0.0.2")

			return "127.0.0.2"
		},

		func(r *http.Request) string {
			r.Header = make(http.Header)
			r.RemoteAddr = "127.0.0.1:8080"
			r.Header.Add("X-Forwarded-For", "127.0.0.2,")

			return "127.0.0.2"
		},

		func(r *http.Request) string {
			r.Header = make(http.Header)
			r.RemoteAddr = "127.0.0.1:8080"
			r.Header.Add("X-Forwarded-For", "127.0.0.2,127.0.0.3")

			return "127.0.0.2"
		},

		func(r *http.Request) string {
			r.Header = make(http.Header)
			r.RemoteAddr = "127.0.0.1:8080"
			r.Header.Add("X-Forwarded-For", "::1,127.0.0.2")

			return "::1"
		},
	}

	for _, example := range examples {
		req := &http.Request{}
		expected := example(req)

		require.Equal(t, GetIPAddress(req), expected)
	}
}

func TestIsRedirectURLValidUsesDynamicValidator(t *tst.T) {
	dynamicRedirectCache = sync.Map{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer secret", r.Header.Get("Authorization"))
		var payload map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		require.Equal(t, "p123", payload["project_ref"])
		require.Equal(t, "https://app.example.com/welcome", payload["redirect_to"])
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"allowed": true,
			"reason":  "custom_domain_match",
		}))
	}))
	defer server.Close()

	config := conf.GlobalConfiguration{
		SiteURL:    "https://supabase-api.verdent.ai/p/p123",
		ProjectRef: "p123",
		JWT: conf.JWTConfiguration{
			Secret: "testsecret",
		},
		DynamicRedirectValidator: conf.DynamicRedirectValidatorConfiguration{
			Enabled: true,
			URL:     server.URL,
			Token:   "secret",
		},
	}
	require.NoError(t, config.ApplyDefaults())

	require.True(t, IsRedirectURLValid(&config, "https://app.example.com/welcome"))
}

func TestIsRedirectURLValidRejectsDynamicValidatorDeny(t *tst.T) {
	dynamicRedirectCache = sync.Map{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"allowed": false,
			"reason":  "project_ref_mismatch",
		}))
	}))
	defer server.Close()

	config := conf.GlobalConfiguration{
		SiteURL:    "https://supabase-api.verdent.ai/p/p123",
		ProjectRef: "p123",
		JWT: conf.JWTConfiguration{
			Secret: "testsecret",
		},
		DynamicRedirectValidator: conf.DynamicRedirectValidatorConfiguration{
			Enabled: true,
			URL:     server.URL,
		},
	}
	require.NoError(t, config.ApplyDefaults())

	require.False(t, IsRedirectURLValid(&config, "https://evil.example.com/welcome"))
}

func TestGetReferrer(t *tst.T) {
	config := conf.GlobalConfiguration{
		SiteURL:      "https://example.com",
		URIAllowList: []string{"http://localhost:8000/*"},
		JWT: conf.JWTConfiguration{
			Secret: "testsecret",
		},
	}
	require.NoError(t, config.ApplyDefaults())
	cases := []struct {
		desc        string
		redirectURL string
		expected    string
	}{
		{
			desc:        "valid redirect url",
			redirectURL: "http://localhost:8000/path",
			expected:    "http://localhost:8000/path",
		},
		{
			desc:        "invalid redirect url",
			redirectURL: "http://localhost:3000",
			expected:    config.SiteURL,
		},
		{
			desc:        "no / separator",
			redirectURL: "http://localhost:8000",
			expected:    config.SiteURL,
		},
		{
			desc:        "* respects separator",
			redirectURL: "http://localhost:8000/path/to/page",
			expected:    config.SiteURL,
		},
	}

	for _, c := range cases {
		t.Run(c.desc, func(t *tst.T) {
			r := httptest.NewRequest("GET", "http://localhost?redirect_to="+c.redirectURL, nil)
			referrer := GetReferrer(r, &config)
			require.Equal(t, c.expected, referrer)
		})
	}
}
