package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/supabase/auth/internal/conf"
	"github.com/supabase/auth/internal/storage"
)

var projectRefPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// runtimeCloseGrace is how long an evicted project runtime's DB connection is
// kept open after it is removed from the active map, so that requests already
// dispatched to it can finish before the pool is closed. Overridable in tests.
var runtimeCloseGrace = 30 * time.Second

const (
	defaultRuntimeDialConcurrency    = 8
	defaultRuntimeDialFailureBackoff = 5 * time.Second
	maxRuntimeFailureCacheEntries    = 4096
)

type multiProjectRuntime struct {
	baseConfig *conf.GlobalConfiguration
	version    string

	refreshMu          sync.Mutex
	mu                 sync.Mutex
	registry           *projectRegistry
	registryLoadedAt   time.Time
	runtimes           map[string]*projectRuntime
	runtimeLoads       map[string]*projectRuntimeLoad
	runtimeFailures    map[string]projectRuntimeFailure
	dialSlots          chan struct{}
	dialFailureBackoff time.Duration
	dialProject        func(*conf.GlobalConfiguration) (*storage.Connection, error)
	closed             bool
}

type projectRuntime struct {
	api *API
	db  *storage.Connection
	// fingerprint identifies the project definition this runtime was built
	// from. On reload we keep runtimes whose fingerprint is unchanged and
	// only evict the ones whose definition changed or disappeared.
	fingerprint string
}

type projectRuntimeLoad struct {
	fingerprint string
	done        chan struct{}
	runtime     *projectRuntime
	err         error
}

type projectRuntimeFailure struct {
	fingerprint string
	err         error
	retryAt     time.Time
}

// fingerprint returns a stable hash of a project definition so reload can tell
// whether a given project's effective config changed.
func (d projectDefinition) fingerprint() string {
	raw, err := json.Marshal(d)
	if err != nil {
		// Fall back to a value that always differs so the runtime is rebuilt
		// rather than silently kept with stale config.
		return "unmarshalable-" + d.ProjectRef + "-" + time.Now().String()
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type projectRegistry struct {
	version  string
	projects map[string]projectDefinition
	hosts    map[string]string
}

type projectDefinition struct {
	ProjectRef string             `json:"project_ref"`
	Hosts      []string           `json:"hosts"`
	Config     projectConfigPatch `json:"config"`
}

type projectConfigPatch struct {
	API               *conf.APIConfiguration         `json:"api"`
	DB                *conf.DBConfiguration          `json:"db"`
	External          *conf.ProviderConfiguration    `json:"external"`
	SMTP              *conf.SMTPConfiguration        `json:"smtp"`
	SiteURL           *string                        `json:"site_url"`
	URIAllowList      *[]string                      `json:"uri_allow_list"`
	Password          *conf.PasswordConfiguration    `json:"password"`
	JWT               *conf.JWTConfiguration         `json:"jwt"`
	Mailer            *conf.MailerConfiguration      `json:"mailer"`
	Sms               *conf.SmsProviderConfiguration `json:"sms"`
	DisableSignup     *bool                          `json:"disable_signup"`
	EmailEnabled      *bool                          `json:"email_enabled"`
	GoogleEnabled     *bool                          `json:"google_enabled"`
	MailerAutoConfirm *bool                          `json:"mailer_autoconfirm"`
	Hook              *conf.HookConfiguration        `json:"hook"`
	Security          *conf.SecurityConfiguration    `json:"security"`
	Sessions          *conf.SessionsConfiguration    `json:"sessions"`
	MFA               *conf.MFAConfiguration         `json:"mfa"`
	Cookie            *conf.CookieConfiguration      `json:"cookies"`
	SAML              *conf.SAMLConfiguration        `json:"saml"`
	CORS              *conf.CORSConfiguration        `json:"cors"`
}

type projectResolution struct {
	ref         string
	source      string
	strippedURL bool
	path        string
	rawPath     string
}

func NewMultiProjectAPIWithVersion(globalConfig *conf.GlobalConfiguration, version string) (*API, error) {
	dialConcurrency := globalConfig.MultiProject.RuntimeDialConcurrency
	if dialConcurrency <= 0 {
		dialConcurrency = defaultRuntimeDialConcurrency
	}
	dialFailureBackoff := globalConfig.MultiProject.RuntimeDialFailureBackoff
	if dialFailureBackoff <= 0 {
		dialFailureBackoff = defaultRuntimeDialFailureBackoff
	}
	runtime := &multiProjectRuntime{
		baseConfig:         globalConfig,
		version:            version,
		runtimes:           make(map[string]*projectRuntime),
		runtimeLoads:       make(map[string]*projectRuntimeLoad),
		runtimeFailures:    make(map[string]projectRuntimeFailure),
		dialSlots:          make(chan struct{}, dialConcurrency),
		dialFailureBackoff: dialFailureBackoff,
		dialProject:        storage.Dial,
	}
	if _, err := runtime.refreshRegistry(context.Background(), true); err != nil {
		return nil, err
	}
	return &API{
		handler:      runtime,
		config:       globalConfig,
		version:      version,
		multiProject: runtime,
	}, nil
}

func (m *multiProjectRuntime) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/health" {
		_ = sendJSON(w, http.StatusOK, HealthCheckResponse{
			Version:     m.version,
			Name:        "GoTrue",
			Description: "GoTrue is a user registration and authentication API",
		})
		return
	}
	if r.URL.Path == "/admin/projects/reload" {
		m.handleReload(w, r)
		return
	}

	registry, err := m.refreshRegistry(r.Context(), false)
	if err != nil {
		writeMultiProjectError(w, http.StatusInternalServerError, "project_config_unavailable", err.Error())
		return
	}

	resolution, err := m.resolveProject(r, registry)
	if err != nil {
		writeMultiProjectError(w, http.StatusBadRequest, "project_resolution_failed", err.Error())
		return
	}

	project, err := m.projectRuntime(r.Context(), registry, resolution.ref)
	if err != nil {
		if errors.Is(err, errProjectNotFound) {
			writeMultiProjectError(w, http.StatusNotFound, "project_not_found", fmt.Sprintf("project %q not found", resolution.ref))
			return
		}
		writeMultiProjectError(w, http.StatusInternalServerError, "project_runtime_unavailable", err.Error())
		return
	}

	req := r
	if resolution.strippedURL {
		req = r.Clone(r.Context())
		req.URL.Path = resolution.path
		req.URL.RawPath = resolution.rawPath
		req.RequestURI = ""
	}
	req.Header.Set(m.baseConfig.MultiProject.ProjectRefHeader, resolution.ref)

	logrus.WithFields(logrus.Fields{
		"component":   "multi_project",
		"project_ref": resolution.ref,
		"source":      resolution.source,
		"path":        req.URL.Path,
	}).Debug("dispatching request to project runtime")

	project.api.handler.ServeHTTP(w, req)
}

func (m *multiProjectRuntime) handleReload(w http.ResponseWriter, r *http.Request) {
	config := m.baseConfig.MultiProject
	if config.ReloadSecret == "" {
		writeMultiProjectError(w, http.StatusNotFound, "not_found", "project reload endpoint is disabled")
		return
	}
	if r.Header.Get(config.ReloadHeader) != config.ReloadSecret {
		writeMultiProjectError(w, http.StatusUnauthorized, "no_authorization", "invalid reload credentials")
		return
	}
	registry, err := m.refreshRegistry(r.Context(), true)
	if err != nil {
		writeMultiProjectError(w, http.StatusInternalServerError, "project_config_unavailable", err.Error())
		return
	}
	_ = sendJSON(w, http.StatusOK, map[string]interface{}{
		"reloaded":       true,
		"project_count":  len(registry.projects),
		"config_version": registry.version,
	})
}

func (m *multiProjectRuntime) refreshRegistry(ctx context.Context, force bool) (*projectRegistry, error) {
	config := m.baseConfig.MultiProject

	m.mu.Lock()
	if !force && m.registry != nil && (config.CacheTTL == 0 || time.Since(m.registryLoadedAt) < config.CacheTTL) {
		registry := m.registry
		m.mu.Unlock()
		return registry, nil
	}
	m.mu.Unlock()

	// Only one request refreshes the remote registry after the cache expires.
	// Recheck after acquiring the lock because another request may have already
	// completed the refresh while this request was waiting.
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	m.mu.Lock()
	if !force && m.registry != nil && (config.CacheTTL == 0 || time.Since(m.registryLoadedAt) < config.CacheTTL) {
		registry := m.registry
		m.mu.Unlock()
		return registry, nil
	}
	m.mu.Unlock()

	registry, err := m.loadRegistry(ctx)
	if err != nil {
		m.mu.Lock()
		if m.registry != nil {
			// Keep serving the last known-good configuration. Advancing the cache
			// timestamp provides bounded retry backoff and prevents every Auth
			// request from hammering an unavailable registry service.
			stale := m.registry
			m.registryLoadedAt = time.Now()
			m.mu.Unlock()
			logrus.WithError(err).WithFields(logrus.Fields{
				"component":      "multi_project",
				"config_version": stale.version,
			}).Warn("multi-project registry refresh failed; using last known-good config")
			return stale, nil
		}
		m.mu.Unlock()
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if force || m.registry == nil || m.registry.version != registry.version {
		m.reconcileRuntimesLocked(registry)
		m.registry = registry
	}
	m.registryLoadedAt = time.Now()
	return m.registry, nil
}

// reconcileRuntimesLocked evicts only the runtimes whose project definition
// changed or no longer exists, leaving unchanged runtimes (and their warm DB
// pools) untouched. Evicted runtimes are closed after a grace period so that
// in-flight requests already dispatched to them can complete. Must be called
// with m.mu held.
func (m *multiProjectRuntime) reconcileRuntimesLocked(next *projectRegistry) {
	for ref, runtime := range m.runtimes {
		definition, ok := next.projects[ref]
		switch {
		case !ok && next.version == "derived-config":
			// Derived registries carry no explicit project list; keep the
			// existing derived runtimes and let TTL/idle eviction handle them.
			continue
		case !ok:
			// Project removed from the config: evict.
			m.evictRuntimeLocked(ref, runtime)
		case runtime.fingerprint != definition.fingerprint():
			// Project definition changed: evict so the next request rebuilds it.
			m.evictRuntimeLocked(ref, runtime)
		default:
			// Unchanged: keep the warm runtime as-is.
		}
	}
}

// evictRuntimeLocked removes a runtime from the active map and schedules its DB
// connection to be closed after runtimeCloseGrace, so requests already holding
// a reference can finish. Must be called with m.mu held.
func (m *multiProjectRuntime) evictRuntimeLocked(ref string, runtime *projectRuntime) {
	delete(m.runtimes, ref)
	if runtime == nil || runtime.db == nil {
		return
	}
	db := runtime.db
	grace := runtimeCloseGrace
	if grace <= 0 {
		db.Close()
		return
	}
	go func() {
		time.Sleep(grace)
		db.Close()
		logrus.WithFields(logrus.Fields{
			"component":   "multi_project",
			"project_ref": ref,
		}).Debug("closed evicted project runtime after grace period")
	}()
}

func (m *multiProjectRuntime) loadRegistry(ctx context.Context) (*projectRegistry, error) {
	_ = ctx
	config := m.baseConfig.MultiProject
	if config.DerivedConfigEnabled && config.ConfigFile == "" && config.ProjectsJSON == "" && config.ConfigURL == "" {
		return &projectRegistry{
			version:  "derived-config",
			projects: make(map[string]projectDefinition),
			hosts:    make(map[string]string),
		}, nil
	}
	raw, err := m.readRegistryBytes(ctx)
	if err != nil {
		return nil, err
	}
	definitions, err := parseProjectDefinitions(raw)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	registry := &projectRegistry{
		version:  hex.EncodeToString(sum[:]),
		projects: make(map[string]projectDefinition, len(definitions)),
		hosts:    make(map[string]string),
	}
	for _, definition := range definitions {
		if err := validateProjectDefinitionForMode(definition, config.DerivedConfigEnabled); err != nil {
			return nil, err
		}
		if _, ok := registry.projects[definition.ProjectRef]; ok {
			return nil, fmt.Errorf("duplicate project_ref %q", definition.ProjectRef)
		}
		registry.projects[definition.ProjectRef] = definition
		for _, host := range definition.Hosts {
			normalized := normalizeHost(host)
			if normalized == "" {
				return nil, fmt.Errorf("project %q has empty host entry", definition.ProjectRef)
			}
			if existing, ok := registry.hosts[normalized]; ok && existing != definition.ProjectRef {
				return nil, fmt.Errorf("host %q is assigned to both %q and %q", normalized, existing, definition.ProjectRef)
			}
			registry.hosts[normalized] = definition.ProjectRef
		}
	}
	if len(registry.projects) == 0 && !config.DerivedConfigEnabled {
		return nil, errors.New("multi-project config has no projects")
	}
	return registry, nil
}

func (m *multiProjectRuntime) readRegistryBytes(ctx context.Context) ([]byte, error) {
	config := m.baseConfig.MultiProject
	if config.ConfigFile != "" {
		return os.ReadFile(config.ConfigFile)
	}
	if config.ProjectsJSON != "" {
		return []byte(config.ProjectsJSON), nil
	}
	if config.ConfigURL != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, config.ConfigURL, nil)
		if err != nil {
			return nil, fmt.Errorf("create multi-project config request: %w", err)
		}
		if config.ConfigBearerToken != "" {
			req.Header.Set("Authorization", "Bearer "+config.ConfigBearerToken)
		}
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("fetch multi-project config: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			return nil, fmt.Errorf("fetch multi-project config returned %d", resp.StatusCode)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20+1))
		if err != nil {
			return nil, fmt.Errorf("read multi-project config: %w", err)
		}
		if len(raw) > 10<<20 {
			return nil, errors.New("multi-project config exceeds 10 MiB")
		}
		return raw, nil
	}
	return nil, errors.New("multi-project config source is empty")
}

func parseProjectDefinitions(raw []byte) ([]projectDefinition, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, errors.New("multi-project config is empty")
	}
	if strings.HasPrefix(trimmed, "[") {
		var definitions []projectDefinition
		if err := json.Unmarshal(raw, &definitions); err != nil {
			return nil, err
		}
		return definitions, nil
	}

	var file struct {
		Projects json.RawMessage `json:"projects"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, err
	}
	if len(file.Projects) == 0 {
		return nil, errors.New("multi-project config must contain projects")
	}

	projects := strings.TrimSpace(string(file.Projects))
	if strings.HasPrefix(projects, "[") {
		var definitions []projectDefinition
		if err := json.Unmarshal(file.Projects, &definitions); err != nil {
			return nil, err
		}
		return definitions, nil
	}

	projectMap := make(map[string]projectDefinition)
	if err := json.Unmarshal(file.Projects, &projectMap); err != nil {
		return nil, err
	}
	definitions := make([]projectDefinition, 0, len(projectMap))
	for ref, definition := range projectMap {
		if definition.ProjectRef == "" {
			definition.ProjectRef = ref
		}
		definitions = append(definitions, definition)
	}
	return definitions, nil
}

func validateProjectDefinition(definition projectDefinition) error {
	if !projectRefPattern.MatchString(definition.ProjectRef) {
		return fmt.Errorf("invalid project_ref %q", definition.ProjectRef)
	}
	if definition.Config.DB == nil || definition.Config.DB.URL == "" {
		return fmt.Errorf("project %q config requires db.url", definition.ProjectRef)
	}
	if definition.Config.JWT == nil || (definition.Config.JWT.Secret == "" && len(definition.Config.JWT.Keys) == 0) {
		return fmt.Errorf("project %q config requires jwt.secret or jwt.keys", definition.ProjectRef)
	}
	if definition.Config.API == nil || definition.Config.API.ExternalURL == "" {
		return fmt.Errorf("project %q config requires api.external_url", definition.ProjectRef)
	}
	if definition.Config.SiteURL == nil || *definition.Config.SiteURL == "" {
		return fmt.Errorf("project %q config requires site_url", definition.ProjectRef)
	}
	return nil
}

func validateProjectDefinitionForMode(definition projectDefinition, derived bool) error {
	if !derived {
		return validateProjectDefinition(definition)
	}
	if !projectRefPattern.MatchString(definition.ProjectRef) {
		return fmt.Errorf("invalid project_ref %q", definition.ProjectRef)
	}
	return nil
}

var errProjectNotFound = errors.New("project not found")

func (m *multiProjectRuntime) projectRuntime(ctx context.Context, registry *projectRegistry, projectRef string) (*projectRuntime, error) {
	definition, err := m.projectDefinition(registry, projectRef)
	if err != nil {
		return nil, err
	}
	fingerprint := definition.fingerprint()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("multi-project runtime is closed")
	}
	if runtime, ok := m.runtimes[projectRef]; ok {
		if runtime.fingerprint == fingerprint {
			m.mu.Unlock()
			return runtime, nil
		}
		m.evictRuntimeLocked(projectRef, runtime)
	}
	if failure, ok := m.runtimeFailures[projectRef]; ok {
		if failure.fingerprint == fingerprint && time.Now().Before(failure.retryAt) {
			m.mu.Unlock()
			return nil, failure.err
		}
		delete(m.runtimeFailures, projectRef)
	}
	if load, ok := m.runtimeLoads[projectRef]; ok {
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-load.done:
			if load.fingerprint == fingerprint {
				return load.runtime, load.err
			}
			return m.projectRuntime(ctx, m.currentRegistry(), projectRef)
		}
	}
	load := &projectRuntimeLoad{fingerprint: fingerprint, done: make(chan struct{})}
	m.runtimeLoads[projectRef] = load
	m.mu.Unlock()

	projectConfig, builtDefinition, buildErr := m.projectConfiguration(registry, projectRef)
	cacheFailure := buildErr != nil
	var runtime *projectRuntime
	if buildErr == nil {
		if buildErr = m.acquireDialSlot(ctx); buildErr == nil {
			var db *storage.Connection
			db, buildErr = m.dialProject(projectConfig)
			m.releaseDialSlot()
			cacheFailure = buildErr != nil
			if buildErr == nil {
				runtime = &projectRuntime{
					api: NewAPIWithVersion(projectConfig, db, m.version), db: db,
					fingerprint: builtDefinition.fingerprint(),
				}
			}
		}
	}

	m.mu.Lock()
	delete(m.runtimeLoads, projectRef)
	if buildErr == nil {
		activeDefinition, activeErr := m.projectDefinition(m.registry, projectRef)
		if m.closed || activeErr != nil || activeDefinition.fingerprint() != runtime.fingerprint {
			buildErr = errors.New("project configuration changed while opening its runtime")
		} else {
			m.runtimes[projectRef] = runtime
			delete(m.runtimeFailures, projectRef)
		}
	} else if cacheFailure && !m.closed {
		m.cacheRuntimeFailureLocked(projectRef, fingerprint, buildErr)
	}
	load.runtime = runtime
	load.err = buildErr
	close(load.done)
	m.mu.Unlock()

	if buildErr != nil && runtime != nil && runtime.db != nil {
		runtime.db.Close()
	}
	return runtime, buildErr
}

func (m *multiProjectRuntime) acquireDialSlot(ctx context.Context) error {
	select {
	case m.dialSlots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *multiProjectRuntime) releaseDialSlot() {
	<-m.dialSlots
}

// cacheRuntimeFailureLocked bounds negative-cache memory for derived mode,
// where project refs are not limited to the explicit registry. Must hold m.mu.
func (m *multiProjectRuntime) cacheRuntimeFailureLocked(projectRef, fingerprint string, err error) {
	now := time.Now()
	if len(m.runtimeFailures) >= maxRuntimeFailureCacheEntries {
		for ref, failure := range m.runtimeFailures {
			if !now.Before(failure.retryAt) {
				delete(m.runtimeFailures, ref)
			}
		}
	}
	if len(m.runtimeFailures) >= maxRuntimeFailureCacheEntries {
		return
	}
	m.runtimeFailures[projectRef] = projectRuntimeFailure{
		fingerprint: fingerprint,
		err:         err,
		retryAt:     now.Add(m.dialFailureBackoff),
	}
}

func (m *multiProjectRuntime) currentRegistry() *projectRegistry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.registry
}

func (m *multiProjectRuntime) projectDefinition(registry *projectRegistry, projectRef string) (projectDefinition, error) {
	if registry == nil {
		return projectDefinition{}, errors.New("project registry is unavailable")
	}
	if definition, ok := registry.projects[projectRef]; ok {
		return definition, nil
	}
	if !m.baseConfig.MultiProject.DerivedConfigEnabled {
		return projectDefinition{}, errProjectNotFound
	}
	return m.derivedProjectDefinition(projectRef)
}

func (m *multiProjectRuntime) projectConfiguration(registry *projectRegistry, projectRef string) (*conf.GlobalConfiguration, projectDefinition, error) {
	definition, explicit := registry.projects[projectRef]
	if !explicit {
		if !m.baseConfig.MultiProject.DerivedConfigEnabled {
			return nil, projectDefinition{}, errProjectNotFound
		}
		var err error
		definition, err = m.derivedProjectDefinition(projectRef)
		if err != nil {
			return nil, projectDefinition{}, err
		}
	}
	var projectConfig *conf.GlobalConfiguration
	var err error
	if explicit && m.baseConfig.MultiProject.DerivedConfigEnabled {
		derived, deriveErr := m.derivedProjectDefinition(projectRef)
		if deriveErr != nil {
			return nil, projectDefinition{}, deriveErr
		}
		derivedConfig, applyErr := derived.Config.apply(m.baseConfig, projectRef)
		if applyErr != nil {
			return nil, projectDefinition{}, applyErr
		}
		projectConfig, err = definition.Config.apply(derivedConfig, projectRef)
	} else {
		projectConfig, err = definition.Config.apply(m.baseConfig, definition.ProjectRef)
	}
	if err != nil {
		return nil, projectDefinition{}, err
	}
	return projectConfig, definition, nil
}

func (m *multiProjectRuntime) derivedProjectDefinition(projectRef string) (projectDefinition, error) {
	if !projectRefPattern.MatchString(projectRef) {
		return projectDefinition{}, fmt.Errorf("invalid project_ref %q", projectRef)
	}
	config := m.baseConfig.MultiProject
	dbURL, err := derivedDBURL(config, projectRef)
	if err != nil {
		return projectDefinition{}, err
	}
	publicBase := strings.TrimRight(config.PublicAPIBase, "/")
	siteURL := publicBase + "/p/" + projectRef
	apiURL := siteURL + "/auth/v1"
	return projectDefinition{
		ProjectRef: projectRef,
		Config: projectConfigPatch{
			API: &conf.APIConfiguration{
				ExternalURL: apiURL,
			},
			DB: &conf.DBConfiguration{
				Driver:            "postgres",
				URL:               dbURL,
				Namespace:         "auth",
				MaxPoolSize:       m.baseConfig.DB.MaxPoolSize,
				MaxIdlePoolSize:   m.baseConfig.DB.MaxIdlePoolSize,
				ConnMaxLifetime:   m.baseConfig.DB.ConnMaxLifetime,
				ConnMaxIdleTime:   m.baseConfig.DB.ConnMaxIdleTime,
				HealthCheckPeriod: m.baseConfig.DB.HealthCheckPeriod,
				MigrationsPath:    m.baseConfig.DB.MigrationsPath,
			},
			JWT: &conf.JWTConfiguration{
				Secret:           deriveSharedJWTSecret(config.JWTMasterSecret, projectRef),
				Exp:              m.baseConfig.JWT.Exp,
				Aud:              firstNonEmpty(m.baseConfig.JWT.Aud, "authenticated"),
				AdminGroupName:   firstNonEmpty(m.baseConfig.JWT.AdminGroupName, "admin"),
				AdminRoles:       append([]string(nil), m.baseConfig.JWT.AdminRoles...),
				DefaultGroupName: firstNonEmpty(m.baseConfig.JWT.DefaultGroupName, "authenticated"),
				Issuer:           firstNonEmpty(m.baseConfig.JWT.Issuer, "supabase"),
			},
			SiteURL: &siteURL,
		},
	}, nil
}

func derivedDBURL(config conf.MultiProjectConfiguration, projectRef string) (string, error) {
	if config.DBHost == "" || config.DBUser == "" || config.DBPassword == "" {
		return "", errors.New("multi-project derived DB settings are incomplete")
	}
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(config.DBUser, config.DBPassword),
		Host:   net.JoinHostPort(config.DBHost, firstNonEmpty(config.DBPort, "5432")),
		Path:   "/" + firstNonEmpty(config.DBNamePrefix, "tenant_") + projectRef,
	}
	q := u.Query()
	q.Set("search_path", "auth")
	q.Set("sslmode", firstNonEmpty(config.DBSSLMode, "require"))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func deriveSharedJWTSecret(master, ref string) string {
	mac := hmac.New(sha256.New, []byte(master))
	mac.Write([]byte("supabase-shared-project-jwt:" + ref))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func (p projectConfigPatch) apply(base *conf.GlobalConfiguration, projectRef string) (*conf.GlobalConfiguration, error) {
	config := *base
	if p.API != nil {
		config.API = *p.API
	}
	if p.DB != nil {
		config.DB = *p.DB
	}
	if p.External != nil {
		config.External = *p.External
	}
	if p.SMTP != nil {
		config.SMTP = *p.SMTP
	}
	if p.SiteURL != nil {
		config.SiteURL = *p.SiteURL
	}
	if p.URIAllowList != nil {
		config.URIAllowList = *p.URIAllowList
	}
	if p.Password != nil {
		config.Password = *p.Password
	}
	if p.JWT != nil {
		config.JWT = *p.JWT
		config.JWT.ValidMethods = nil
	}
	if p.Mailer != nil {
		config.Mailer = *p.Mailer
	}
	if p.Sms != nil {
		config.Sms = *p.Sms
	}
	if p.DisableSignup != nil {
		config.DisableSignup = *p.DisableSignup
	}
	if p.EmailEnabled != nil {
		config.External.Email.Enabled = *p.EmailEnabled
	}
	if p.GoogleEnabled != nil {
		config.External.Google.Enabled = *p.GoogleEnabled
	}
	if p.MailerAutoConfirm != nil {
		config.Mailer.Autoconfirm = *p.MailerAutoConfirm
	}
	if p.Hook != nil {
		config.Hook = *p.Hook
	}
	if p.Security != nil {
		config.Security = *p.Security
	}
	if p.Sessions != nil {
		config.Sessions = *p.Sessions
	}
	if p.MFA != nil {
		config.MFA = *p.MFA
	}
	if p.Cookie != nil {
		config.Cookie = *p.Cookie
	}
	if p.SAML != nil {
		config.SAML = *p.SAML
	}
	if p.CORS != nil {
		config.CORS = *p.CORS
	}

	config.ProjectRef = projectRef
	config.MultiProject.Enabled = false
	config.MultiProject.RequireProjectScopedAdmin = true
	config.URIAllowListMap = nil

	if err := config.Prepare(); err != nil {
		return nil, fmt.Errorf("prepare project %q config: %w", projectRef, err)
	}
	return &config, nil
}

func (m *multiProjectRuntime) resolveProject(r *http.Request, registry *projectRegistry) (projectResolution, error) {
	var resolution projectResolution

	if ref := strings.TrimSpace(r.Header.Get(m.baseConfig.MultiProject.ProjectRefHeader)); ref != "" {
		if err := setProjectResolution(&resolution, ref, "header", false, "", ""); err != nil {
			return resolution, err
		}
	}

	if ref, strippedPath, ok := m.projectFromPath(r.URL.Path); ok {
		if err := setProjectResolution(&resolution, ref, "path", true, strippedPath, ""); err != nil {
			return resolution, err
		}
	}

	if ref := m.projectFromHost(r.Host, registry); ref != "" {
		if err := setProjectResolution(&resolution, ref, "host", false, "", ""); err != nil {
			return resolution, err
		}
	}

	if resolution.ref == "" {
		return resolution, errors.New("missing project ref; provide project host, path prefix, or project ref header")
	}
	return resolution, nil
}

func setProjectResolution(resolution *projectResolution, ref, source string, stripped bool, path string, rawPath string) error {
	if !projectRefPattern.MatchString(ref) {
		return fmt.Errorf("invalid project_ref %q from %s", ref, source)
	}
	if resolution.ref != "" && resolution.ref != ref {
		return fmt.Errorf("conflicting project_ref values: %q from %s and %q from %s", resolution.ref, resolution.source, ref, source)
	}
	if resolution.ref == "" {
		resolution.ref = ref
		resolution.source = source
	}
	if stripped {
		resolution.strippedURL = true
		resolution.path = path
		resolution.rawPath = rawPath
	}
	return nil
}

func (m *multiProjectRuntime) projectFromPath(requestPath string) (string, string, bool) {
	prefix := m.baseConfig.MultiProject.PathPrefix
	if !strings.HasPrefix(requestPath, prefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(requestPath, prefix)
	if rest == "" {
		return "", "", false
	}
	nextSlash := strings.Index(rest, "/")
	if nextSlash < 0 {
		return rest, "/", true
	}
	ref := rest[:nextSlash]
	stripped := rest[nextSlash:]
	if stripped == "" {
		stripped = "/"
	}
	return ref, stripped, true
}

func (m *multiProjectRuntime) projectFromHost(host string, registry *projectRegistry) string {
	normalized := normalizeHost(host)
	if normalized == "" {
		return ""
	}
	if ref := registry.hosts[normalized]; ref != "" {
		return ref
	}
	suffix := normalizeHost(m.baseConfig.MultiProject.HostSuffix)
	if suffix == "" {
		return ""
	}
	if !strings.HasPrefix(suffix, ".") {
		suffix = "." + suffix
	}
	if strings.HasSuffix(normalized, suffix) {
		ref := strings.TrimSuffix(normalized, suffix)
		if projectRefPattern.MatchString(ref) {
			return ref
		}
	}
	return ""
}

func normalizeHost(host string) string {
	host = strings.TrimSpace(strings.ToLower(host))
	if host == "" {
		return ""
	}
	if strings.Contains(host, ":") {
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
	}
	return strings.TrimSuffix(host, ".")
}

func (m *multiProjectRuntime) closeRuntimesLocked() {
	for projectRef, runtime := range m.runtimes {
		if runtime.db != nil {
			runtime.db.Close()
		}
		delete(m.runtimes, projectRef)
	}
}

func (m *multiProjectRuntime) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	m.closeRuntimesLocked()
}

// writeMultiProjectError writes a JSON error response. For 5xx responses the
// internal detail is logged but NOT echoed to the client (it may contain DSNs,
// hostnames, or driver errors); a generic message is returned instead. Client
// errors (4xx) keep their message since they describe how to fix the request.
func writeMultiProjectError(w http.ResponseWriter, status int, code string, message string) {
	clientMessage := message
	if status >= http.StatusInternalServerError {
		logrus.WithFields(logrus.Fields{
			"component": "multi_project",
			"code":      code,
			"status":    status,
			"detail":    message,
		}).Error("multi-project request failed")
		clientMessage = genericServerErrorMessage(code)
	}
	_ = sendJSON(w, status, map[string]string{
		"code":  code,
		"error": clientMessage,
	})
}

func genericServerErrorMessage(code string) string {
	switch code {
	case "project_config_unavailable":
		return "project configuration is temporarily unavailable"
	case "project_runtime_unavailable":
		return "project runtime is temporarily unavailable"
	default:
		return "internal server error"
	}
}
