package models

import (
	"github.com/flatrun/agent/pkg/securityprofile"
	"time"
)

type Deployment struct {
	Name      string           `json:"name"`
	Path      string           `json:"path" cli:"-"`
	Status    string           `json:"status"`
	CreatedAt time.Time        `json:"created_at"`
	UpdatedAt time.Time        `json:"updated_at"`
	Services  []Service        `json:"services,omitempty"`
	Metadata  *ServiceMetadata `json:"metadata,omitempty"`
	Workspace string           `json:"workspace,omitempty"`
	// LogoVersion changes whenever the file the project's logo names is replaced, and is empty
	// when the logo is not a file.
	LogoVersion string `json:"logo_version,omitempty"`
}

type Service struct {
	Name        string    `json:"name"`
	ContainerID string    `json:"container_id"`
	Image       string    `json:"image"`
	Status      string    `json:"status"`
	Health      string    `json:"health,omitempty"`
	Ports       []string  `json:"ports,omitempty"`
	Networks    []string  `json:"networks,omitempty"`
	IsPrimary   bool      `json:"is_primary"`
	CreatedAt   time.Time `json:"created_at"`
	// Mounts are the service's volumes as written in the compose file.
	Mounts []ServiceMount `json:"mounts,omitempty"`
	// Replicas is how many containers the compose file asks for, and
	// RunningReplicas how many of the service's containers are running.
	Replicas        int `json:"replicas"`
	RunningReplicas int `json:"running_replicas"`
	// Domains are the hostnames routed to this service.
	Domains []string `json:"domains,omitempty"`
	// DependsOn names the services this one waits for.
	DependsOn []string `json:"depends_on,omitempty"`
	// RunsOnce is set when another service waits for this one with
	// service_completed_successfully, so it is expected to exit.
	RunsOnce bool `json:"runs_once,omitempty"`
	// Profiles are the compose profiles the service belongs to.
	Profiles []string `json:"profiles,omitempty"`
	// Inactive is set when none of the service's profiles is enabled, so
	// compose does not start it.
	Inactive bool `json:"inactive,omitempty"`
	// HandedOff is set while autoscaling runs the service outside Compose,
	// which stops its Compose container.
	HandedOff bool `json:"handed_off,omitempty"`
}

type ServiceMount struct {
	// Type is bind for a host path and volume for a named volume.
	Type     string `json:"type"`
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// ApplyServiceDomains fills each service's domains from the metadata. A
// domain that names no service belongs to the primary service.
func ApplyServiceDomains(services []Service, meta *ServiceMetadata) {
	if meta == nil {
		return
	}
	primary := meta.EffectivePrimaryService()
	for _, d := range meta.GetDomains() {
		target := d.Service
		if target == "" {
			target = primary
		}
		for i := range services {
			if services[i].Name == target && d.Domain != "" {
				services[i].Domains = append(services[i].Domains, d.Domain)
			}
		}
	}
}

type WorkerPool struct {
	ReadyList         string   `yaml:"ready_list,omitempty" json:"ready_list,omitempty"`
	ProcessingList    string   `yaml:"processing_list,omitempty" json:"processing_list,omitempty"`
	JobsPerWorker     int      `yaml:"jobs_per_worker,omitempty" json:"jobs_per_worker,omitempty"`
	Services          []string `yaml:"services,omitempty" json:"services,omitempty"`
	Type              string   `yaml:"type,omitempty" json:"type,omitempty"`
	Service           string   `yaml:"service,omitempty" json:"service,omitempty"`
	ProbeService      string   `yaml:"probe_service,omitempty" json:"probe_service,omitempty"`
	Min               int      `yaml:"min,omitempty" json:"min,omitempty"`
	Max               int      `yaml:"max,omitempty" json:"max,omitempty"`
	Lane              string   `yaml:"lane,omitempty" json:"lane,omitempty"`
	IdleSeconds       int      `yaml:"idle_seconds,omitempty" json:"idle_seconds,omitempty"`
	DrainOnTerm       bool     `yaml:"drain_on_term,omitempty" json:"drain_on_term,omitempty"`
	WorkerMemoryBytes uint64   `yaml:"worker_memory_bytes" json:"worker_memory_bytes"`
}

func (p WorkerPool) WorkerLane() string {
	if p.Lane == "" {
		return "all"
	}
	return p.Lane
}

func (p WorkerPool) DemandCommand() []string {
	switch p.Type {
	case "sourceant":
		return []string{"sourceant", "work", "--lane", p.WorkerLane(), "--print-demand"}
	case "redis-lists":
		return []string{"redis-cli", "--raw", "EVAL_RO", `return redis.call("LLEN", KEYS[1])+redis.call("LLEN", KEYS[2])`, "2", p.ReadyList, p.ProcessingList}
	default:
		return nil
	}
}

type ServiceMetadata struct {
	WorkerPools []WorkerPool `yaml:"worker_pools,omitempty" json:"worker_pools,omitempty"`
	Name        string       `yaml:"name" json:"name"`
	Type        string       `yaml:"type" json:"type"`
	Kind        string       `yaml:"kind,omitempty" json:"kind,omitempty"`
	Logo        Logo         `yaml:"logo,omitempty" json:"logo,omitempty"`
	// Template is the template the project was created from.
	Template        string                   `yaml:"template,omitempty" json:"template,omitempty"`
	SecurityProfile *securityprofile.Profile `yaml:"security_profile,omitempty" json:"security_profile,omitempty"`
	LogSources      []LogSource              `yaml:"log_sources,omitempty" json:"log_sources,omitempty"`
	// PrimaryService is the user-pinned primary service. When set it overrides
	// auto-detection for the default-domain upstream and is preserved across
	// compose updates and re-discovery.
	PrimaryService     string                    `yaml:"primary_service,omitempty" json:"primary_service,omitempty"`
	Networking         NetworkingConfig          `yaml:"networking" json:"networking"`
	SSL                SSLConfig                 `yaml:"ssl" json:"ssl"`
	HealthCheck        HealthCheckConfig         `yaml:"healthcheck" json:"healthcheck"`
	HealthChecks       []HealthCheckConfig       `yaml:"healthchecks,omitempty" json:"healthchecks,omitempty"`
	QuickActions       []QuickAction             `yaml:"quick_actions,omitempty" json:"quick_actions,omitempty"`
	Security           *DeploymentSecurityConfig `yaml:"security,omitempty" json:"security,omitempty"`
	Backup             *BackupSpec               `yaml:"backup,omitempty" json:"backup,omitempty"`
	Migration          *MigrationSpec            `yaml:"migration,omitempty" json:"migration,omitempty"`
	Scaling            *ScalingConfig            `yaml:"scaling,omitempty" json:"scaling,omitempty"`
	ProtectedMode      *ProtectedModeConfig      `yaml:"protected_mode,omitempty" json:"protected_mode,omitempty"`
	RequirePlan        bool                      `yaml:"require_plan,omitempty" json:"require_plan,omitempty"`
	CredentialID       string                    `yaml:"credential_id,omitempty" json:"credential_id,omitempty"`
	ServiceCredentials map[string]string         `yaml:"service_credentials,omitempty" json:"service_credentials,omitempty"`
	Domains            []DomainConfig            `yaml:"domains,omitempty" json:"domains,omitempty"`
	Databases          []DatabaseConfig          `yaml:"databases,omitempty" json:"databases,omitempty"`
	Source             *SourceConfig             `yaml:"source,omitempty" json:"source,omitempty"`
	Environment        *EnvironmentInfo          `yaml:"environment,omitempty" json:"environment,omitempty"`
	Sleep              *SleepConfig              `yaml:"sleep,omitempty" json:"sleep,omitempty"`
	Workspace          string                    `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	// ServiceSettings is keyed by compose service name.
	ServiceSettings map[string]ServiceSettings `yaml:"service_settings,omitempty" json:"service_settings,omitempty"`
	// ServiceSleep lets single services sleep, keyed by compose service name.
	// It applies only while Sleep, which sleeps the whole deployment, is off.
	ServiceSleep map[string]SleepConfig `yaml:"service_sleep,omitempty" json:"service_sleep,omitempty"`
}

// ServiceSleepEnabled reports whether the service sleeps on its own.
func (m *ServiceMetadata) ServiceSleepEnabled(service string) bool {
	if m == nil || (m.Sleep != nil && m.Sleep.Enabled) {
		return false
	}
	cfg, ok := m.ServiceSleep[service]
	return ok && cfg.Enabled
}

// SleepConfig stops a deployment after a stretch without traffic and starts
// it again on the next request. Sleeping is set by the agent.
type SleepConfig struct {
	Enabled     bool `yaml:"enabled" json:"enabled"`
	IdleMinutes int  `yaml:"idle_minutes" json:"idle_minutes"`
	Sleeping    bool `yaml:"sleeping,omitempty" json:"sleeping"`
}

// EnvironmentInfo marks a deployment as another environment of a base
// deployment: a copy that follows its own branch. A PR number marks it as a
// preview that is removed when the pull request closes.
type EnvironmentInfo struct {
	Base string `yaml:"base" json:"base"`
	Name string `yaml:"name" json:"name"`
	PR   int    `yaml:"pr,omitempty" json:"pr,omitempty"`
}

// SourceConfig records where a deployment's files came from so it can be
// fetched again on redeploy, on a push, or at an earlier revision.
type SourceConfig struct {
	Type         string `yaml:"type" json:"type"`
	Ref          string `yaml:"ref" json:"ref"`
	Branch       string `yaml:"branch,omitempty" json:"branch,omitempty"`
	Subpath      string `yaml:"subpath,omitempty" json:"subpath,omitempty"`
	CredentialID string `yaml:"credential_id,omitempty" json:"credential_id,omitempty"`
	AutoDeploy   bool   `yaml:"auto_deploy,omitempty" json:"auto_deploy"`
	Previews     bool   `yaml:"previews,omitempty" json:"previews"`
	Builder      string `yaml:"builder,omitempty" json:"builder,omitempty"`
	LastRevision string `yaml:"last_revision,omitempty" json:"last_revision,omitempty"`
	// WebhookCredentialID names the stored secret for incoming push webhooks.
	WebhookCredentialID string `yaml:"webhook_credential_id,omitempty" json:"-"`
}

type MigrationSpec struct {
	Source            string          `yaml:"source" json:"source"`
	Sites             []MigrationSite `yaml:"sites,omitempty" json:"sites,omitempty"`
	InventoryComplete bool            `yaml:"inventory_complete" json:"inventory_complete"`
	InitialTransferAt *time.Time      `yaml:"initial_transfer_at,omitempty" json:"initial_transfer_at,omitempty"`
	LastSyncAt        *time.Time      `yaml:"last_sync_at,omitempty" json:"last_sync_at,omitempty"`
	CutoverAt         *time.Time      `yaml:"cutover_at,omitempty" json:"cutover_at,omitempty"`
	ExpectedAddress   string          `yaml:"expected_address,omitempty" json:"expected_address,omitempty"`
	Notes             string          `yaml:"notes,omitempty" json:"notes,omitempty"`
}

type MigrationSite struct {
	Hostname      string     `yaml:"hostname" json:"hostname"`
	SourcePath    string     `yaml:"source_path,omitempty" json:"source_path,omitempty"`
	Bytes         int64      `yaml:"bytes,omitempty" json:"bytes,omitempty"`
	Transferred   bool       `yaml:"transferred" json:"transferred"`
	LastSyncedAt  *time.Time `yaml:"last_synced_at,omitempty" json:"last_synced_at,omitempty"`
	Resolved      []string   `yaml:"resolved,omitempty" json:"resolved,omitempty"`
	DNSPropagated bool       `yaml:"dns_propagated,omitempty" json:"dns_propagated"`
}

type ScalingConfig struct {
	Service   string               `yaml:"service" json:"service"`
	Stateless bool                 `yaml:"stateless" json:"stateless"`
	Storage   ScalingStorageConfig `yaml:"storage,omitempty" json:"storage,omitempty"`
}

type ScalingStorageConfig struct {
	Mode  string `yaml:"mode,omitempty" json:"mode,omitempty"`
	Class string `yaml:"class,omitempty" json:"class,omitempty"`
}

type DomainConfig struct {
	ID            string    `yaml:"id" json:"id"`
	Service       string    `yaml:"service" json:"service"`
	ContainerPort int       `yaml:"container_port" json:"container_port"`
	Domain        string    `yaml:"domain" json:"domain"`
	PathPrefix    string    `yaml:"path_prefix,omitempty" json:"path_prefix,omitempty"`
	StripPrefix   bool      `yaml:"strip_prefix,omitempty" json:"strip_prefix,omitempty"`
	SSL           SSLConfig `yaml:"ssl" json:"ssl"`
	Aliases       []string  `yaml:"aliases,omitempty" json:"aliases,omitempty"`
	// RouteOnlyAliases are extra hostnames routed to this deployment but excluded
	// from certificate issuance and renewal, for a hostname whose TLS is
	// terminated by an external proxy (e.g. Cloudflare) whose DNS does not point
	// at FlatRun. They share the primary domain's certificate over the proxy's
	// SNI; issuing a certificate for them would fail ACME validation.
	RouteOnlyAliases []string `yaml:"route_only_aliases,omitempty" json:"route_only_aliases,omitempty"`
	// ProxyTimeout is the proxy read/send timeout in seconds. Defaults to 60
	// when unset; raise it for domains that proxy long-lived WebSocket
	// connections so idle sockets are not closed mid-connection.
	ProxyTimeout int `yaml:"proxy_timeout,omitempty" json:"proxy_timeout,omitempty"`
	// StaticCache opts this domain into a long browser cache for static assets
	// (css, js, images, fonts). It applies only to responses whose path has a
	// static extension; dynamic responses keep the app's own cache headers.
	StaticCache bool `yaml:"static_cache,omitempty" json:"static_cache,omitempty"`
	// ClientMaxBodySize is the largest request this domain accepts, in nginx
	// size syntax (512k, 64m, 1g; 0 for no limit). Empty uses the agent-wide
	// default. It bounds the whole request, so it must sit above the app's
	// per-file upload limit to leave room for multipart boundaries and headers.
	ClientMaxBodySize string `yaml:"client_max_body_size,omitempty" json:"client_max_body_size,omitempty"`
	// UploadLimitPage replaces the plain 413 nginx sends for a request over
	// ClientMaxBodySize with a page, or JSON for API clients, stating the
	// limit. A 413 sent by the app itself is passed through unchanged.
	UploadLimitPage bool `yaml:"upload_limit_page,omitempty" json:"upload_limit_page,omitempty"`
	// ProxyBuffering set to false sends the app's response to the client as
	// it is written, for server-sent events and other streaming endpoints.
	ProxyBuffering *bool `yaml:"proxy_buffering,omitempty" json:"proxy_buffering,omitempty"`
	// ResponseHeaders are added to every response for this domain. One named
	// like a default security header replaces that header.
	ResponseHeaders map[string]string `yaml:"response_headers,omitempty" json:"response_headers,omitempty"`
	// CanonicalRedirect "primary" answers requests for Aliases with a
	// permanent redirect to Domain instead of serving the app on them.
	CanonicalRedirect string           `yaml:"canonical_redirect,omitempty" json:"canonical_redirect,omitempty"`
	BasicAuth         *BasicAuthConfig `yaml:"basic_auth,omitempty" json:"basic_auth,omitempty"`
	// AllowIPs limits the domain to these addresses and CIDR ranges; every
	// other client gets 403.
	AllowIPs []string            `yaml:"allow_ips,omitempty" json:"allow_ips,omitempty"`
	Access   *DomainAccessConfig `yaml:"access,omitempty" json:"access,omitempty"`
}

// CanonicalRedirectPrimary sends a domain's aliases to its primary hostname.
const CanonicalRedirectPrimary = "primary"

// BasicAuthConfig asks visitors for a username and password before the
// request reaches the app.
type BasicAuthConfig struct {
	Enabled bool            `yaml:"enabled" json:"enabled"`
	Users   []BasicAuthUser `yaml:"users,omitempty" json:"users,omitempty"`
}

// BasicAuthUser holds a crypt hash only. Password is accepted on write, is
// hashed into PasswordHash before anything is saved, and is never stored.
type BasicAuthUser struct {
	Username     string `yaml:"username" json:"username"`
	Password     string `yaml:"-" json:"password,omitempty"`
	PasswordHash string `yaml:"password_hash" json:"password_hash,omitempty"`
}

type DomainAccessConfig struct {
	Enabled       bool     `yaml:"enabled" json:"enabled"`
	Mode          string   `yaml:"mode" json:"mode"`
	AllowedEmails []string `yaml:"allowed_emails,omitempty" json:"allowed_emails,omitempty"`
	EmailTargetID string   `yaml:"email_target_id" json:"email_target_id"`
	SessionHours  int      `yaml:"session_hours,omitempty" json:"session_hours,omitempty"`
	// Method is how visitors prove their email: "link", "code", or empty for both.
	Method string `yaml:"method,omitempty" json:"method,omitempty"`
}

type DatabaseConfig struct {
	ID           string `yaml:"id" json:"id"`
	Alias        string `yaml:"alias" json:"alias"`
	Type         string `yaml:"type" json:"type"`
	Mode         string `yaml:"mode" json:"mode"`
	Service      string `yaml:"service,omitempty" json:"service,omitempty"`
	Host         string `yaml:"host,omitempty" json:"host,omitempty"`
	Port         int    `yaml:"port,omitempty" json:"port,omitempty"`
	Container    string `yaml:"container,omitempty" json:"container,omitempty"`
	DatabaseName string `yaml:"database_name,omitempty" json:"database_name,omitempty"`
	Username     string `yaml:"username,omitempty" json:"username,omitempty"`
	EnvPrefix    string `yaml:"env_prefix,omitempty" json:"env_prefix,omitempty"`
	IsShared     bool   `yaml:"is_shared,omitempty" json:"is_shared,omitempty"`
}

// EffectivePrimaryService returns the service treated as the deployment's primary:
// the user-pinned PrimaryService when set, otherwise the auto-detected routing service.
func (m *ServiceMetadata) EffectivePrimaryService() string {
	if m.PrimaryService != "" {
		return m.PrimaryService
	}
	return m.Networking.Service
}

func (m *ServiceMetadata) GetDomains() []DomainConfig {
	if len(m.Domains) > 0 {
		return m.Domains
	}
	if !m.Networking.Expose || m.Networking.Domain == "" {
		return nil
	}
	service := m.Networking.Service
	if m.PrimaryService != "" {
		service = m.PrimaryService
	}
	if service == "" {
		service = m.Name
	}
	return []DomainConfig{{
		ID:            "default",
		Service:       service,
		ContainerPort: m.Networking.ContainerPort,
		Domain:        m.Networking.Domain,
		SSL:           m.SSL,
	}}
}

// MaterializeDomains stores the domain GetDomains derives from the legacy
// networking settings as an explicit entry, so it can carry per-domain
// settings. It does nothing when explicit domains already exist.
func (m *ServiceMetadata) MaterializeDomains() {
	if len(m.Domains) == 0 {
		m.Domains = m.GetDomains()
	}
}

func (m *ServiceMetadata) GetUniqueDomainNames() []string {
	domains := m.GetDomains()
	domainSet := make(map[string]struct{})
	for _, d := range domains {
		domainSet[d.Domain] = struct{}{}
		for _, alias := range d.Aliases {
			domainSet[alias] = struct{}{}
		}
		for _, alias := range d.RouteOnlyAliases {
			domainSet[alias] = struct{}{}
		}
	}
	result := make([]string, 0, len(domainSet))
	for name := range domainSet {
		result = append(result, name)
	}
	return result
}

func (m *ServiceMetadata) HasMultipleDomains() bool {
	return len(m.Domains) > 1
}

func (m *ServiceMetadata) GetDatabases() []DatabaseConfig {
	return m.Databases
}

func (m *ServiceMetadata) GetPrimaryDatabase() *DatabaseConfig {
	if len(m.Databases) == 0 {
		return nil
	}
	for i := range m.Databases {
		if m.Databases[i].Alias == "primary" {
			return &m.Databases[i]
		}
	}
	return &m.Databases[0]
}

func (m *ServiceMetadata) HasMultipleDatabases() bool {
	return len(m.Databases) > 1
}

const (
	LogSourceStdout        = "stdout"
	LogSourceFile          = "file"
	LogSourceContainerFile = "container_file"
)

// LogSource is one place a deployment's logs can be read from: container output,
// a deployment file on the host, or a file inside one service container.
type LogSource struct {
	ID      string `yaml:"id" json:"id"`
	Name    string `yaml:"name" json:"name"`
	Type    string `yaml:"type" json:"type"`
	Service string `yaml:"service,omitempty" json:"service,omitempty"`
	Path    string `yaml:"path,omitempty" json:"path,omitempty"`
	Format  string `yaml:"format,omitempty" json:"format,omitempty"`
	Builtin bool   `yaml:"-" json:"builtin,omitempty"`
}

var builtinLogProfiles = map[string][]LogSource{
	"laravel": {
		{ID: "laravel-app", Name: "Laravel application", Type: LogSourceFile, Path: "storage/logs/laravel.log", Format: "text", Builtin: true},
	},
	"wordpress": {
		{ID: "wordpress-debug", Name: "WordPress debug", Type: LogSourceFile, Path: "wp-content/debug.log", Format: "text", Builtin: true},
	},
	"nginx": {
		{ID: "nginx-access", Name: "nginx access", Type: LogSourceFile, Path: "logs/access.log", Format: "text", Builtin: true},
		{ID: "nginx-error", Name: "nginx error", Type: LogSourceFile, Path: "logs/error.log", Format: "text", Builtin: true},
	},
}

func BuiltinLogSourcesForKind(kind string) []LogSource {
	return builtinLogProfiles[kind]
}

// EffectiveLogSources is every source a viewer can pick: the stdout stream, the
// kind's built-in file profiles, and any the user added (which override built-ins by id).
func (m *ServiceMetadata) EffectiveLogSources() []LogSource {
	sources := []LogSource{{ID: LogSourceStdout, Name: "Container output", Type: LogSourceStdout}}

	seen := map[string]int{LogSourceStdout: 0}
	add := func(s LogSource) {
		if s.ID == "" {
			s.ID = s.Path
		}
		if idx, ok := seen[s.ID]; ok {
			sources[idx] = s
			return
		}
		seen[s.ID] = len(sources)
		sources = append(sources, s)
	}

	for _, s := range BuiltinLogSourcesForKind(m.Kind) {
		add(s)
	}
	for _, s := range m.LogSources {
		s.Builtin = false
		add(s)
	}
	return sources
}

func (m *ServiceMetadata) FindLogSource(id string) (LogSource, bool) {
	if id == "" || id == LogSourceStdout {
		return LogSource{ID: LogSourceStdout, Name: "Container output", Type: LogSourceStdout}, true
	}
	for _, s := range m.EffectiveLogSources() {
		if s.ID == id {
			return s, true
		}
	}
	return LogSource{}, false
}

type BackupSpec struct {
	ContainerPaths  []ContainerBackupPath `yaml:"container_paths,omitempty" json:"container_paths,omitempty"`
	Databases       []DatabaseBackupSpec  `yaml:"databases,omitempty" json:"databases,omitempty"`
	PreHooks        []BackupHookSpec      `yaml:"pre_hooks,omitempty" json:"pre_hooks,omitempty"`
	PostHooks       []BackupHookSpec      `yaml:"post_hooks,omitempty" json:"post_hooks,omitempty"`
	ExcludePatterns []string              `yaml:"exclude_patterns,omitempty" json:"exclude_patterns,omitempty"`
	Destinations    []string              `yaml:"destinations,omitempty" json:"destinations,omitempty"`
	RetentionCount  int                   `yaml:"retention_count,omitempty" json:"retention_count,omitempty"`
	SizeAlertBytes  int64                 `yaml:"size_alert_bytes,omitempty" json:"size_alert_bytes,omitempty"`
}

type ContainerBackupPath struct {
	Service       string `yaml:"service" json:"service"`
	ContainerPath string `yaml:"container_path" json:"container_path"`
	Description   string `yaml:"description,omitempty" json:"description,omitempty"`
	Required      bool   `yaml:"required" json:"required"`
}

type DatabaseBackupSpec struct {
	Service string `yaml:"service" json:"service"`
	Type    string `yaml:"type" json:"type"`
	// Container, when set, is the exact container to exec the dump in, overriding
	// the name derived from the deployment and service.
	Container string `yaml:"container,omitempty" json:"container,omitempty"`
	// AllDatabases dumps the whole server (pg_dumpall / mysqldump --all-databases)
	// with root credentials, used to back up a database-server deployment such as
	// the shared infrastructure database.
	AllDatabases bool   `yaml:"all_databases,omitempty" json:"all_databases,omitempty"`
	HostEnv      string `yaml:"host_env,omitempty" json:"host_env,omitempty"`
	PortEnv      string `yaml:"port_env,omitempty" json:"port_env,omitempty"`
	UserEnv      string `yaml:"user_env,omitempty" json:"user_env,omitempty"`
	PasswordEnv  string `yaml:"password_env,omitempty" json:"password_env,omitempty"`
	DatabaseEnv  string `yaml:"database_env,omitempty" json:"database_env,omitempty"`
	Host         string `yaml:"host,omitempty" json:"host,omitempty"`
	Port         int    `yaml:"port,omitempty" json:"port,omitempty"`
	User         string `yaml:"user,omitempty" json:"user,omitempty"`
	Password     string `yaml:"password,omitempty" json:"password,omitempty"`
	Database     string `yaml:"database,omitempty" json:"database,omitempty"`
}

type BackupHookSpec struct {
	Service string `yaml:"service" json:"service"`
	Command string `yaml:"command" json:"command"`
	Timeout int    `yaml:"timeout,omitempty" json:"timeout,omitempty"`
}

type QuickAction struct {
	ID          string `yaml:"id" json:"id"`
	Name        string `yaml:"name" json:"name"`
	Command     string `yaml:"command" json:"command"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	Icon        string `yaml:"icon,omitempty" json:"icon,omitempty"`
	Service     string `yaml:"service,omitempty" json:"service,omitempty"`
}

type ProtectedModeConfig struct {
	Enabled             bool                   `yaml:"enabled" json:"enabled"`
	BlockedActions      []string               `yaml:"blocked_actions,omitempty" json:"blocked_actions,omitempty"`
	BlockedCommandRules []ProtectedCommandRule `yaml:"blocked_command_rules,omitempty" json:"blocked_command_rules,omitempty"`
	DisableTerminal     bool                   `yaml:"disable_terminal,omitempty" json:"disable_terminal,omitempty"`
}

type ProtectedCommandRule struct {
	ID            string `yaml:"id,omitempty" json:"id,omitempty"`
	Name          string `yaml:"name,omitempty" json:"name,omitempty"`
	Match         string `yaml:"match" json:"match"`
	Pattern       string `yaml:"pattern" json:"pattern"`
	CaseSensitive bool   `yaml:"case_sensitive,omitempty" json:"case_sensitive,omitempty"`
	Description   string `yaml:"description,omitempty" json:"description,omitempty"`
}

type NetworkingConfig struct {
	Expose        bool   `yaml:"expose" json:"expose"`
	Domain        string `yaml:"domain" json:"domain"`
	Service       string `yaml:"service,omitempty" json:"service,omitempty"`
	ContainerPort int    `yaml:"container_port" json:"container_port"`
	Protocol      string `yaml:"protocol" json:"protocol"`
	ProxyType     string `yaml:"proxy_type" json:"proxy_type"`
}

type SSLConfig struct {
	Enabled  bool `yaml:"enabled" json:"enabled"`
	AutoCert bool `yaml:"auto_cert" json:"auto_cert"`
}

type HealthCheckConfig struct {
	Type             string `yaml:"type,omitempty" json:"type,omitempty"`
	Service          string `yaml:"service,omitempty" json:"service,omitempty"`
	Port             int    `yaml:"port,omitempty" json:"port,omitempty"`
	Path             string `yaml:"path" json:"path"`
	Interval         string `yaml:"interval" json:"interval"`
	SuccessStatuses  []int  `yaml:"success_statuses,omitempty" json:"success_statuses,omitempty"`
	ResponseContains string `yaml:"response_contains,omitempty" json:"response_contains,omitempty"`
	Command          string `yaml:"command,omitempty" json:"command,omitempty"`
}

func (m *ServiceMetadata) EffectiveHealthChecks() []HealthCheckConfig {
	if m.HealthChecks != nil {
		return m.HealthChecks
	}
	if m.HealthCheck.Type != "" || m.HealthCheck.Path != "" || m.HealthCheck.Command != "" || m.HealthCheck.Port != 0 {
		return []HealthCheckConfig{m.HealthCheck}
	}
	return nil
}

type DeploymentStatus string

const (
	StatusRunning DeploymentStatus = "running"
	StatusPaused  DeploymentStatus = "paused"
	StatusStopped DeploymentStatus = "stopped"
	StatusError   DeploymentStatus = "error"
	StatusUnknown DeploymentStatus = "unknown"
	// StatusDegraded is a deployment with containers up while a service it
	// needs has none running.
	StatusDegraded DeploymentStatus = "degraded"
)

// StatusIsUp reports whether a deployment status means its containers are
// serving, which a degraded deployment still is.
func StatusIsUp(status string) bool {
	return status == string(StatusRunning) || status == string(StatusDegraded)
}

type DeploymentSecurityConfig struct {
	Enabled        bool                  `yaml:"enabled" json:"enabled"`
	BlockedIPs     []string              `yaml:"blocked_ips,omitempty" json:"blocked_ips,omitempty"`
	ProtectedPaths []ProtectedPath       `yaml:"protected_paths,omitempty" json:"protected_paths,omitempty"`
	RateLimits     []DeploymentRateLimit `yaml:"rate_limits,omitempty" json:"rate_limits,omitempty"`
}

type ProtectedPath struct {
	Pattern string `yaml:"pattern" json:"pattern"`
	Enabled bool   `yaml:"enabled" json:"enabled"`
}

type DeploymentRateLimit struct {
	Path    string `yaml:"path" json:"path"`
	Rate    int    `yaml:"rate" json:"rate"`
	Burst   int    `yaml:"burst" json:"burst"`
	Enabled bool   `yaml:"enabled" json:"enabled"`
}
