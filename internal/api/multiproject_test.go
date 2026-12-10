package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/supabase/auth/internal/conf"
	"github.com/supabase/auth/internal/storage"
)

func testMultiProjectBase(t *testing.T) *conf.GlobalConfiguration {
	t.Helper()
	config := &conf.GlobalConfiguration{}
	config.MultiProject.Enabled = true
	config.MultiProject.HostSuffix = ".supabase.test"
	config.MultiProject.ProjectsJSON = `{
		"projects": {
			"alpha": {
				"hosts": ["alpha.auth.test"],
				"config": {
					"api": {"external_url": "https://alpha.auth.test/auth/v1"},
					"db": {"driver": "postgres", "url": "postgres://alpha/db", "namespace": "auth"},
					"jwt": {"secret": "alpha-secret", "aud": "authenticated", "admin_roles": ["service_role"]},
					"site_url": "https://alpha.app.test"
				}
			},
			"beta": {
				"hosts": ["beta.auth.test"],
				"config": {
					"api": {"external_url": "https://beta.auth.test/auth/v1"},
					"db": {"driver": "postgres", "url": "postgres://beta/db", "namespace": "auth_beta"},
					"jwt": {"secret": "beta-secret", "aud": "authenticated", "admin_roles": ["service_role"]},
					"site_url": "https://beta.app.test"
				}
			}
		}
	}`
	require.NoError(t, config.Prepare())
	return config
}

func TestMultiProjectRegistryAndResolver(t *testing.T) {
	base := testMultiProjectBase(t)
	api, err := NewMultiProjectAPIWithVersion(base, "test")
	require.NoError(t, err)
	defer api.Close()

	registry, err := api.multiProject.refreshRegistry(context.Background(), false)
	require.NoError(t, err)
	require.Len(t, registry.projects, 2)
	require.Equal(t, "alpha", registry.hosts["alpha.auth.test"])

	req := httptest.NewRequest("GET", "https://alpha.auth.test/token", nil)
	resolution, err := api.multiProject.resolveProject(req, registry)
	require.NoError(t, err)
	require.Equal(t, "alpha", resolution.ref)
	require.Equal(t, "host", resolution.source)

	req = httptest.NewRequest("GET", "https://gateway.test/p/beta/token", nil)
	resolution, err = api.multiProject.resolveProject(req, registry)
	require.NoError(t, err)
	require.Equal(t, "beta", resolution.ref)
	require.Equal(t, "path", resolution.source)
	require.True(t, resolution.strippedURL)
	require.Equal(t, "/token", resolution.path)

	req = httptest.NewRequest("GET", "https://alpha.auth.test/p/alpha/token", nil)
	req.Header.Set(base.MultiProject.ProjectRefHeader, "alpha")
	resolution, err = api.multiProject.resolveProject(req, registry)
	require.NoError(t, err)
	require.Equal(t, "alpha", resolution.ref)
	require.Equal(t, "header", resolution.source)
	require.True(t, resolution.strippedURL)
	require.Equal(t, "/token", resolution.path)

	req = httptest.NewRequest("GET", "https://alpha.auth.test/token", nil)
	req.Header.Set(base.MultiProject.ProjectRefHeader, "beta")
	_, err = api.multiProject.resolveProject(req, registry)
	require.Error(t, err)
	require.Contains(t, err.Error(), "conflicting project_ref")
}

func TestProjectConfigPatchBuildsRequestScopedRuntimeConfig(t *testing.T) {
	base := testMultiProjectBase(t)
	api, err := NewMultiProjectAPIWithVersion(base, "test")
	require.NoError(t, err)
	defer api.Close()

	registry, err := api.multiProject.refreshRegistry(context.Background(), false)
	require.NoError(t, err)
	definition := registry.projects["alpha"]

	projectConfig, err := definition.Config.apply(base, definition.ProjectRef)
	require.NoError(t, err)
	require.Equal(t, "alpha", projectConfig.ProjectRef)
	require.False(t, projectConfig.MultiProject.Enabled)
	require.True(t, projectConfig.MultiProject.RequireProjectScopedAdmin)
	require.Equal(t, "https://alpha.auth.test/auth/v1", projectConfig.API.ExternalURL)
	require.Equal(t, "postgres://alpha/db", projectConfig.DB.URL)
	require.Equal(t, "alpha-secret", projectConfig.JWT.Secret)
	require.NotEmpty(t, projectConfig.JWT.ValidMethods)
}

func TestMultiProjectJWTVerifierUsesProjectSecret(t *testing.T) {
	base := testMultiProjectBase(t)
	api, err := NewMultiProjectAPIWithVersion(base, "test")
	require.NoError(t, err)
	defer api.Close()

	registry, err := api.multiProject.refreshRegistry(context.Background(), false)
	require.NoError(t, err)
	definition := registry.projects["alpha"]
	projectConfig, err := definition.Config.apply(base, definition.ProjectRef)
	require.NoError(t, err)
	projectAPI := &API{config: projectConfig}

	claims := &AccessTokenClaims{
		Role: "authenticated",
		RegisteredClaims: jwt.RegisteredClaims{
			Subject: "00000000-0000-0000-0000-000000000001",
		},
	}
	alphaToken, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte("alpha-secret"))
	require.NoError(t, err)
	_, err = projectAPI.parseJWTClaims(alphaToken, httptest.NewRequest("GET", "https://alpha.auth.test/user", nil))
	require.NoError(t, err)

	betaToken, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte("beta-secret"))
	require.NoError(t, err)
	_, err = projectAPI.parseJWTClaims(betaToken, httptest.NewRequest("GET", "https://alpha.auth.test/user", nil))
	require.Error(t, err)
}

func TestMultiProjectAdminRequiresProjectScopedToken(t *testing.T) {
	base := testMultiProjectBase(t)
	api, err := NewMultiProjectAPIWithVersion(base, "test")
	require.NoError(t, err)
	defer api.Close()

	registry, err := api.multiProject.refreshRegistry(context.Background(), false)
	require.NoError(t, err)
	definition := registry.projects["alpha"]
	projectConfig, err := definition.Config.apply(base, definition.ProjectRef)
	require.NoError(t, err)
	projectAPI := &API{config: projectConfig}

	validClaims := &AccessTokenClaims{
		Role:        "service_role",
		AppMetaData: map[string]interface{}{"project_ref": "alpha"},
	}
	ctx := withToken(context.Background(), jwt.NewWithClaims(jwt.SigningMethodHS256, validClaims))
	_, err = projectAPI.requireAdmin(ctx)
	require.NoError(t, err)

	wrongProjectClaims := &AccessTokenClaims{
		Role:        "service_role",
		AppMetaData: map[string]interface{}{"project_ref": "beta"},
	}
	ctx = withToken(context.Background(), jwt.NewWithClaims(jwt.SigningMethodHS256, wrongProjectClaims))
	_, err = projectAPI.requireAdmin(ctx)
	require.Error(t, err)
	require.Contains(t, err.Error(), "project_ref mismatch")

	legacyClaims := &AccessTokenClaims{Role: "service_role"}
	ctx = withToken(context.Background(), jwt.NewWithClaims(jwt.SigningMethodHS256, legacyClaims))
	_, err = projectAPI.requireAdmin(ctx)
	require.Error(t, err)
}

func TestMultiProjectReloadInvalidatesRuntimeCache(t *testing.T) {
	base := testMultiProjectBase(t)
	base.MultiProject.ReloadSecret = "reload-secret"
	api, err := NewMultiProjectAPIWithVersion(base, "test")
	require.NoError(t, err)
	defer api.Close()

	api.multiProject.mu.Lock()
	api.multiProject.runtimes["alpha"] = &projectRuntime{}
	api.multiProject.mu.Unlock()

	req := httptest.NewRequest(http.MethodPost, "https://gateway.test/admin/projects/reload", nil)
	req.Header.Set(base.MultiProject.ReloadHeader, "reload-secret")
	w := httptest.NewRecorder()
	api.multiProject.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var body map[string]interface{}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Equal(t, true, body["reloaded"])

	api.multiProject.mu.Lock()
	require.Empty(t, api.multiProject.runtimes)
	api.multiProject.mu.Unlock()
}

func TestMultiProjectReconcileKeepsUnchangedRuntimes(t *testing.T) {
	base := testMultiProjectBase(t)
	api, err := NewMultiProjectAPIWithVersion(base, "test")
	require.NoError(t, err)
	defer api.Close()

	mp := api.multiProject

	registry, err := mp.refreshRegistry(context.Background(), false)
	require.NoError(t, err)

	// Seed two cached runtimes with fingerprints matching the current config.
	alphaFP := registry.projects["alpha"].fingerprint()
	betaFP := registry.projects["beta"].fingerprint()
	mp.mu.Lock()
	mp.runtimes["alpha"] = &projectRuntime{fingerprint: alphaFP}
	mp.runtimes["beta"] = &projectRuntime{fingerprint: betaFP}
	alphaRT := mp.runtimes["alpha"]
	mp.mu.Unlock()

	// Build a next registry where alpha is unchanged, beta changed, and a
	// previously-unknown gamma is irrelevant. delta (removed) should be evicted.
	next := &projectRegistry{
		version:  "v2",
		projects: map[string]projectDefinition{},
		hosts:    map[string]string{},
	}
	next.projects["alpha"] = registry.projects["alpha"] // unchanged -> keep
	changedBeta := registry.projects["beta"]
	siteURL := "https://beta-CHANGED.app.test"
	changedBeta.Config.SiteURL = &siteURL // changed -> evict
	next.projects["beta"] = changedBeta

	// Close grace 0 in test so eviction is synchronous/observable.
	old := runtimeCloseGrace
	runtimeCloseGrace = 0
	defer func() { runtimeCloseGrace = old }()

	mp.mu.Lock()
	mp.reconcileRuntimesLocked(next)
	_, alphaStillThere := mp.runtimes["alpha"]
	keptAlpha := mp.runtimes["alpha"]
	_, betaStillThere := mp.runtimes["beta"]
	mp.mu.Unlock()

	require.True(t, alphaStillThere, "unchanged alpha runtime must be kept")
	require.Same(t, alphaRT, keptAlpha, "alpha runtime instance must be preserved (warm pool)")
	require.False(t, betaStillThere, "changed beta runtime must be evicted")
}

func TestMultiProjectSlowTenantDialDoesNotBlockWarmTenant(t *testing.T) {
	base := testMultiProjectBase(t)
	api, err := NewMultiProjectAPIWithVersion(base, "test")
	require.NoError(t, err)
	defer api.Close()

	mp := api.multiProject
	registry, err := mp.refreshRegistry(context.Background(), false)
	require.NoError(t, err)
	betaRuntime := &projectRuntime{fingerprint: registry.projects["beta"].fingerprint()}
	mp.mu.Lock()
	mp.runtimes["beta"] = betaRuntime
	mp.mu.Unlock()

	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	mp.dialProject = func(*conf.GlobalConfiguration) (*storage.Connection, error) {
		close(dialStarted)
		<-releaseDial
		return nil, errors.New("alpha database unavailable")
	}
	alphaDone := make(chan error, 1)
	go func() {
		_, runtimeErr := mp.projectRuntime(context.Background(), registry, "alpha")
		alphaDone <- runtimeErr
	}()
	<-dialStarted

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	warm, err := mp.projectRuntime(ctx, registry, "beta")
	require.NoError(t, err)
	require.Same(t, betaRuntime, warm)

	close(releaseDial)
	require.Error(t, <-alphaDone)
}

func TestMultiProjectColdTenantDialsAreShardBounded(t *testing.T) {
	base := testMultiProjectBase(t)
	base.MultiProject.RuntimeDialConcurrency = 1
	api, err := NewMultiProjectAPIWithVersion(base, "test")
	require.NoError(t, err)
	defer api.Close()

	mp := api.multiProject
	registry, err := mp.refreshRegistry(context.Background(), false)
	require.NoError(t, err)
	dialStarted := make(chan string, 2)
	releaseAlpha := make(chan struct{})
	mp.dialProject = func(config *conf.GlobalConfiguration) (*storage.Connection, error) {
		dialStarted <- config.ProjectRef
		if config.ProjectRef == "alpha" {
			<-releaseAlpha
		}
		return nil, errors.New(config.ProjectRef + " database unavailable")
	}

	alphaDone := make(chan error, 1)
	go func() {
		_, runtimeErr := mp.projectRuntime(context.Background(), registry, "alpha")
		alphaDone <- runtimeErr
	}()
	require.Equal(t, "alpha", <-dialStarted)
	betaDone := make(chan error, 1)
	go func() {
		_, runtimeErr := mp.projectRuntime(context.Background(), registry, "beta")
		betaDone <- runtimeErr
	}()
	select {
	case ref := <-dialStarted:
		t.Fatalf("second cold tenant started before a dial slot was free: %s", ref)
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseAlpha)
	require.Error(t, <-alphaDone)
	require.Equal(t, "beta", <-dialStarted)
	require.Error(t, <-betaDone)
}

func TestMultiProjectFailedTenantDialUsesBackoff(t *testing.T) {
	base := testMultiProjectBase(t)
	base.MultiProject.RuntimeDialFailureBackoff = time.Minute
	api, err := NewMultiProjectAPIWithVersion(base, "test")
	require.NoError(t, err)
	defer api.Close()

	mp := api.multiProject
	registry, err := mp.refreshRegistry(context.Background(), false)
	require.NoError(t, err)
	dialCount := 0
	mp.dialProject = func(*conf.GlobalConfiguration) (*storage.Connection, error) {
		dialCount++
		return nil, errors.New("database unavailable")
	}
	_, firstErr := mp.projectRuntime(context.Background(), registry, "alpha")
	_, secondErr := mp.projectRuntime(context.Background(), registry, "alpha")
	require.Error(t, firstErr)
	require.Error(t, secondErr)
	require.Equal(t, 1, dialCount, "failure backoff must suppress repeated dials for the same tenant")
}

func TestMultiProjectFailureBackoffCacheIsBounded(t *testing.T) {
	base := testMultiProjectBase(t)
	api, err := NewMultiProjectAPIWithVersion(base, "test")
	require.NoError(t, err)
	defer api.Close()

	mp := api.multiProject
	mp.mu.Lock()
	for i := 0; i < maxRuntimeFailureCacheEntries+100; i++ {
		ref := fmt.Sprintf("project-%d", i)
		mp.cacheRuntimeFailureLocked(ref, ref, errors.New("database unavailable"))
	}
	count := len(mp.runtimeFailures)
	mp.mu.Unlock()
	require.Equal(t, maxRuntimeFailureCacheEntries, count)
}

func TestMultiProjectReconcileKeepsDerivedRuntimes(t *testing.T) {
	config := &conf.GlobalConfiguration{}
	config.MultiProject.Enabled = true
	config.MultiProject.DerivedConfigEnabled = true
	config.MultiProject.PublicAPIBase = "https://supabase-api.test"
	config.MultiProject.DBHost = "db.internal"
	config.MultiProject.DBUser = "auth_user"
	config.MultiProject.DBPassword = "secret"
	config.MultiProject.JWTMasterSecret = "master-secret"
	require.NoError(t, config.Prepare())

	api, err := NewMultiProjectAPIWithVersion(config, "test")
	require.NoError(t, err)
	defer api.Close()
	mp := api.multiProject

	mp.mu.Lock()
	mp.runtimes["derived-one"] = &projectRuntime{fingerprint: "x"}
	mp.mu.Unlock()

	// derived registry has no explicit projects; existing derived runtimes
	// must NOT be torn down on reconcile.
	next := &projectRegistry{version: "derived-config", projects: map[string]projectDefinition{}}
	mp.mu.Lock()
	mp.reconcileRuntimesLocked(next)
	_, ok := mp.runtimes["derived-one"]
	mp.mu.Unlock()
	require.True(t, ok, "derived runtimes must be preserved across reconcile")
}

func TestMultiProjectServerErrorIsMasked(t *testing.T) {
	w := httptest.NewRecorder()
	writeMultiProjectError(w, http.StatusInternalServerError, "project_runtime_unavailable",
		"dial postgres://auth_user:supersecret@db.internal:5432/tenant_x: connection refused")
	require.Equal(t, http.StatusInternalServerError, w.Code)
	var body map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Equal(t, "project_runtime_unavailable", body["code"])
	require.Equal(t, "project runtime is temporarily unavailable", body["error"])
	require.NotContains(t, w.Body.String(), "supersecret")
	require.NotContains(t, w.Body.String(), "db.internal")
}

func TestMultiProjectClientErrorIsNotMasked(t *testing.T) {
	w := httptest.NewRecorder()
	writeMultiProjectError(w, http.StatusBadRequest, "project_resolution_failed",
		`conflicting project_ref values: "alpha" from header and "beta" from path`)
	require.Equal(t, http.StatusBadRequest, w.Code)
	var body map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Contains(t, body["error"], "conflicting project_ref")
}

func TestMultiProjectDerivedConfig(t *testing.T) {
	config := &conf.GlobalConfiguration{}
	config.MultiProject.Enabled = true
	config.MultiProject.DerivedConfigEnabled = true
	config.MultiProject.PublicAPIBase = "https://supabase-api.test"
	config.MultiProject.DBHost = "db.internal"
	config.MultiProject.DBPort = "6543"
	config.MultiProject.DBUser = "auth_user"
	config.MultiProject.DBPassword = "secret password"
	config.MultiProject.DBSSLMode = "require"
	config.MultiProject.JWTMasterSecret = "master-secret"
	require.NoError(t, config.Prepare())

	api, err := NewMultiProjectAPIWithVersion(config, "test")
	require.NoError(t, err)
	defer api.Close()

	registry, err := api.multiProject.refreshRegistry(context.Background(), false)
	require.NoError(t, err)
	require.Empty(t, registry.projects)

	definition, err := api.multiProject.derivedProjectDefinition("alpha")
	require.NoError(t, err)
	projectConfig, err := definition.Config.apply(config, definition.ProjectRef)
	require.NoError(t, err)
	require.Equal(t, "alpha", projectConfig.ProjectRef)
	require.Equal(t, "https://supabase-api.test/p/alpha/auth/v1", projectConfig.API.ExternalURL)
	require.Contains(t, projectConfig.DB.URL, "db.internal:6543/tenant_alpha")
	require.Contains(t, projectConfig.DB.URL, "search_path=auth")
	require.NotEmpty(t, projectConfig.JWT.Secret)
	require.Equal(t, "authenticated", projectConfig.JWT.Aud)
}

func TestMultiProjectConfigURLOverlaysDerivedAuthSettings(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer config-token", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"projects":[{"project_ref":"alpha","config":{"disable_signup":true,"email_enabled":false,"google_enabled":false,"mailer_autoconfirm":false}}]}`))
	}))
	defer server.Close()

	config := &conf.GlobalConfiguration{}
	config.External.Email.Enabled = true
	config.External.Google.Enabled = true
	config.Mailer.Autoconfirm = true
	config.MultiProject.Enabled = true
	config.MultiProject.DerivedConfigEnabled = true
	config.MultiProject.ConfigURL = server.URL
	config.MultiProject.ConfigBearerToken = "config-token"
	config.MultiProject.PublicAPIBase = "https://supabase-api.test"
	config.MultiProject.DBHost = "db.internal"
	config.MultiProject.DBUser = "auth_user"
	config.MultiProject.DBPassword = "secret"
	config.MultiProject.JWTMasterSecret = "master-secret"
	require.NoError(t, config.Prepare())

	api, err := NewMultiProjectAPIWithVersion(config, "test")
	require.NoError(t, err)
	defer api.Close()
	registry, err := api.multiProject.refreshRegistry(context.Background(), false)
	require.NoError(t, err)
	require.Contains(t, registry.projects, "alpha")

	effective, _, err := api.multiProject.projectConfiguration(registry, "alpha")
	require.NoError(t, err)
	require.True(t, effective.DisableSignup)
	require.False(t, effective.External.Email.Enabled)
	require.False(t, effective.External.Google.Enabled)
	require.False(t, effective.Mailer.Autoconfirm)
	require.Contains(t, effective.DB.URL, "tenant_alpha")
	require.NotEmpty(t, effective.JWT.Secret)
}

func TestMultiProjectConfigURLUsesLastKnownGoodRegistryOnRefreshFailure(t *testing.T) {
	fail := false
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		if fail {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"projects":[{"project_ref":"alpha","config":{"disable_signup":true}}]}`))
	}))
	defer server.Close()

	config := &conf.GlobalConfiguration{}
	config.MultiProject.Enabled = true
	config.MultiProject.DerivedConfigEnabled = true
	config.MultiProject.ConfigURL = server.URL
	config.MultiProject.CacheTTL = time.Second
	config.MultiProject.PublicAPIBase = "https://supabase-api.test"
	config.MultiProject.DBHost = "db.internal"
	config.MultiProject.DBUser = "auth_user"
	config.MultiProject.DBPassword = "secret"
	config.MultiProject.JWTMasterSecret = "master-secret"
	require.NoError(t, config.Prepare())

	api, err := NewMultiProjectAPIWithVersion(config, "test")
	require.NoError(t, err)
	defer api.Close()
	initial := api.multiProject.registry
	require.NotNil(t, initial)
	require.Equal(t, 1, requests)

	fail = true
	api.multiProject.mu.Lock()
	api.multiProject.registryLoadedAt = time.Time{}
	api.multiProject.mu.Unlock()

	stale, err := api.multiProject.refreshRegistry(context.Background(), false)
	require.NoError(t, err)
	require.Same(t, initial, stale)
	require.Equal(t, 2, requests)

	// The failed refresh advances the retry window, so subsequent requests use
	// the cached registry instead of creating a request stampede.
	again, err := api.multiProject.refreshRegistry(context.Background(), false)
	require.NoError(t, err)
	require.Same(t, initial, again)
	require.Equal(t, 2, requests)
}
