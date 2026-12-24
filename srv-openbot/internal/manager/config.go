package manager

import (
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Mode says which threads of an agent get a VM.
type Mode string

const (
	// ModeLocal runs tools on the host; no VM.
	ModeLocal Mode = "local"
	// ModeAgent shares one VM between all of the agent's threads.
	ModeAgent Mode = "agent"
	// ModeThread gives every thread, main included, its own VM.
	ModeThread Mode = "thread"
	// ModeHybrid gives the main thread the agent's VM and every other thread
	// its own.
	ModeHybrid Mode = "hybrid"
)

func (m *Mode) UnmarshalText(text []byte) error {
	switch v := Mode(text); v {
	case ModeLocal, ModeAgent, ModeThread, ModeHybrid:
		*m = v
		return nil
	}
	return fmt.Errorf("invalid mode %q: want local, agent, thread or hybrid", text)
}

// Duration is a time.Duration that decodes from strings such as "5m".
type Duration struct {
	time.Duration
}

func (d *Duration) UnmarshalText(text []byte) error {
	v, err := time.ParseDuration(string(text))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", text, err)
	}
	d.Duration = v
	return nil
}

// Size is a memory or disk size in MiB, written as "8G" or "512M".
type Size int64

var sizeRE = regexp.MustCompile(`^([1-9][0-9]{0,8})([MG])$`)

func (s *Size) UnmarshalText(text []byte) error {
	m := sizeRE.FindSubmatch(text)
	if m == nil {
		return fmt.Errorf("invalid size %q: want e.g. 8G or 512M", text)
	}
	n, err := strconv.ParseInt(string(m[1]), 10, 64)
	if err != nil {
		return err
	}
	if m[2][0] == 'G' {
		n *= 1024
	}
	*s = Size(n)
	return nil
}

func (s Size) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

func (s Size) String() string {
	if s%1024 == 0 {
		return strconv.FormatInt(int64(s/1024), 10) + "G"
	}
	return strconv.FormatInt(int64(s), 10) + "M"
}

// Shape is what a VM is created from. A warm VM can stand in for a new one
// only if their shapes are equal.
type Shape struct {
	Image string `json:"image"`
	CPUs  int    `json:"cpus"`
	RAM   Size   `json:"ram"`
	Disk  Size   `json:"disk"`
}

func (s Shape) srvArgs() []string {
	return []string{"--cpus", strconv.Itoa(s.CPUs), "--ram", s.RAM.String(), "--rootfs-size", s.Disk.String()}
}

// Agent is the policy of one OpenBot agent. Zero sizes and an empty mode
// inherit the top-level values.
type Agent struct {
	Mode Mode `toml:"mode"`
	// Repo is cloned into the workspace; BaseRef is checked out first.
	Repo    string `toml:"repo"`
	BaseRef string `toml:"base_ref"`
	CPUs    int    `toml:"cpus"`
	RAM     Size   `toml:"ram"`
	Disk    Size   `toml:"disk"`
	// SetupScript is a script on this host that runs once in each new VM.
	SetupScript string `toml:"setup_script"`
	// Services names the services the agent's VMs reach with a key.
	Services []string `toml:"services"`
}

// Service is an API that VMs reach through the bridge, which adds a key from
// 1Password.
type Service struct {
	// URL is what requests go to; their paths are appended to its path.
	URL string `toml:"url"`
	// Secret is the key's 1Password reference, op://vault/item/[section/]field.
	Secret string `toml:"secret"`
	// Header carries Format, in which {value} is the key.
	Header string    `toml:"header"`
	Format string    `toml:"format"`
	Ref    SecretRef `toml:"-"`
}

// SecretRef is a parsed Secret. Each part is an id or a name.
type SecretRef struct {
	Vault, Item, Section, Field string
}

func parseSecretRef(s string) (r SecretRef, ok bool) {
	rest, ok := strings.CutPrefix(s, "op://")
	parts := strings.Split(rest, "/")
	if !ok || slices.Contains(parts, "") {
		return r, false
	}
	switch len(parts) {
	case 3:
		return SecretRef{Vault: parts[0], Item: parts[1], Field: parts[2]}, true
	case 4:
		return SecretRef{Vault: parts[0], Item: parts[1], Section: parts[2], Field: parts[3]}, true
	}
	return r, false
}

// Config is the daemon's configuration file.
type Config struct {
	// SrvHost is the ssh destination of the srv control plane.
	SrvHost  string `toml:"srv_host"`
	Socket   string `toml:"socket"`
	StateDir string `toml:"state_dir"`
	Image    string `toml:"image"`
	CPUs     int    `toml:"cpus"`
	RAM      Size   `toml:"ram"`
	Disk     Size   `toml:"disk"`
	// IdleTimeout is how long a VM without a lease keeps running.
	IdleTimeout Duration `toml:"idle_timeout"`
	// Retention is how long the VM of a removed thread is kept.
	Retention Duration `toml:"retention"`
	// MaxRunning bounds the running VMs, spares included.
	MaxRunning int `toml:"max_running"`
	// WarmPool is the total number of booted spare VMs.
	WarmPool    int  `toml:"warm_pool"`
	DefaultMode Mode `toml:"default_mode"`
	// ReadyTimeout bounds each wait while a VM boots: `srv new`, srv
	// readiness and guest SSH.
	ReadyTimeout Duration `toml:"ready_timeout"`
	// OMPVersion is the omp release installed in every VM; its linux-x64
	// binary must have the checksum OMPSHA256.
	OMPVersion string `toml:"omp_version"`
	OMPSHA256  string `toml:"omp_sha256"`
	// ModelUpstream is the model API on this host that omp in a VM reaches
	// through the bridge, which adds the key in ModelKeyFile.
	ModelUpstream string `toml:"model_upstream"`
	ModelKeyFile  string `toml:"model_key_file"`
	// ModelProvider is the one provider of this host's omp models.yml that
	// VMs get.
	ModelProvider string `toml:"model_provider"`
	// ConnectURL is the 1Password Connect server that has the services' keys,
	// and ConnectTokenFile holds the token for it.
	ConnectURL       string             `toml:"connect_url"`
	ConnectTokenFile string             `toml:"connect_token_file"`
	Services         map[string]Service `toml:"services"`
	Agents           map[string]Agent   `toml:"agents"`
}

// DefaultConfigPath is ~/.config/srv-openbot/config.toml.
func DefaultConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config/srv-openbot/config.toml"), nil
}

// LoadConfig reads and validates the TOML config at path. Unknown keys are
// rejected so typos do not silently fall back to defaults.
func LoadConfig(path string) (*Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	state := filepath.Join(home, ".local/state/srv-openbot")
	cfg := &Config{
		SrvHost:       "srv-front",
		Socket:        filepath.Join(state, "api.sock"),
		StateDir:      state,
		Image:         "arch",
		CPUs:          4,
		RAM:           8 * 1024,
		Disk:          40 * 1024,
		IdleTimeout:   Duration{2 * time.Hour},
		Retention:     Duration{168 * time.Hour},
		MaxRunning:    60,
		DefaultMode:   ModeLocal,
		ReadyTimeout:  Duration{5 * time.Minute},
		OMPVersion:    "19.8.9",
		OMPSHA256:     "9e7bc1217986edbf40c013fa89b41bced3b8befd427bace736d0aa74415108e9",
		ModelUpstream: "http://127.0.0.1:8318",
		ModelKeyFile:  filepath.Join(home, ".config/cliproxyapi/token-proxy-key"),
		ModelProvider: "tokens",

		ConnectTokenFile: filepath.Join(home, ".config/srv-openbot/connect-token"),
	}
	md, err := toml.DecodeFile(path, cfg)
	if err != nil {
		return nil, fmt.Errorf("decoding %s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		slices.Sort(keys)
		return nil, fmt.Errorf("%s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

var (
	versionRE = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)
	sha256RE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	serviceRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`) // part of a variable's name
	headerRE  = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
)

// imageRE is the name contract srv enforces for instances and images.
var imageRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// maxSocketPath leaves room for the temporary name the socket is bound under
// within macOS's 104-byte sun_path.
const maxSocketPath = 85

func (c *Config) validate() error {
	switch {
	case c.SrvHost == "" || strings.HasPrefix(c.SrvHost, "-"):
		return fmt.Errorf("srv_host must be a non-empty ssh destination")
	case !filepath.IsAbs(c.Socket):
		return fmt.Errorf("socket must be an absolute path")
	case len(c.Socket) > maxSocketPath:
		return fmt.Errorf("socket must be at most %d bytes long", maxSocketPath)
	case !filepath.IsAbs(c.StateDir):
		return fmt.Errorf("state_dir must be an absolute path")
	case !imageRE.MatchString(c.Image):
		return fmt.Errorf("invalid srv image name %q", c.Image)
	case c.CPUs < 1:
		return fmt.Errorf("cpus must be at least 1")
	case c.IdleTimeout.Duration <= 0:
		return fmt.Errorf("idle_timeout must be positive")
	case c.Retention.Duration <= 0:
		return fmt.Errorf("retention must be positive")
	case c.ReadyTimeout.Duration <= 0:
		return fmt.Errorf("ready_timeout must be positive")
	case c.MaxRunning < 1:
		return fmt.Errorf("max_running must be at least 1")
	case c.WarmPool < 0 || c.WarmPool >= c.MaxRunning:
		return fmt.Errorf("warm_pool must be at least 0 and below max_running")
	case !versionRE.MatchString(c.OMPVersion):
		return fmt.Errorf("invalid omp_version %q: want e.g. 19.8.9", c.OMPVersion)
	case !sha256RE.MatchString(c.OMPSHA256):
		return fmt.Errorf("omp_sha256 must be 64 lowercase hex digits")
	case !filepath.IsAbs(c.ModelKeyFile):
		return fmt.Errorf("model_key_file must be an absolute path")
	case c.ModelProvider == "":
		return fmt.Errorf("model_provider must not be empty")
	}
	if u, err := url.Parse(c.ModelUpstream); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || c.ModelUpstream != u.Scheme+"://"+u.Host {
		return fmt.Errorf("model_upstream must be scheme://host:port and nothing more")
	}
	if err := c.validateServices(); err != nil {
		return err
	}
	for id, a := range c.Agents {
		seen := map[string]bool{}
		for _, name := range a.Services {
			if _, ok := c.Services[name]; !ok || seen[name] {
				return fmt.Errorf("agents.%q: service %q is listed twice or has no [services.%s]", id, name, name)
			}
			seen[name] = true
		}
		switch {
		case len(a.Services) > 0 && c.agent(id).Mode == ModeLocal:
			return fmt.Errorf("agents.%q: services need a VM, and its mode is local", id)
		case a.CPUs < 0:
			return fmt.Errorf("agents.%q: cpus must be at least 1", id)
		case strings.HasPrefix(a.Repo, "-"):
			return fmt.Errorf("agents.%q: invalid repo %q", id, a.Repo)
		case strings.HasPrefix(a.BaseRef, "-"):
			return fmt.Errorf("agents.%q: invalid base_ref %q", id, a.BaseRef)
		case a.BaseRef != "" && a.Repo == "":
			return fmt.Errorf("agents.%q: base_ref needs repo", id)
		case a.SetupScript != "" && !filepath.IsAbs(a.SetupScript):
			return fmt.Errorf("agents.%q: setup_script must be an absolute path", id)
		}
	}
	return nil
}

func (c *Config) validateServices() error {
	if len(c.Services) == 0 {
		return nil
	}
	if u, err := url.Parse(c.ConnectURL); err != nil || !keepsSecrets(u) || c.ConnectURL != u.Scheme+"://"+u.Host {
		return fmt.Errorf("services need connect_url: https://host[:port] and nothing more")
	}
	if !filepath.IsAbs(c.ConnectTokenFile) {
		return fmt.Errorf("connect_token_file must be an absolute path")
	}
	for name, s := range c.Services {
		if !serviceRE.MatchString(name) {
			return fmt.Errorf("invalid service name %q: want %s", name, serviceRE)
		}
		u, err := url.Parse(s.URL)
		if err != nil || !keepsSecrets(u) || u.User != nil || strings.ContainsAny(s.URL, "?#") {
			return fmt.Errorf("services.%s: url must be https://host[:port][/path]", name)
		}
		if _, ok := parseSecretRef(s.Secret); !ok {
			return fmt.Errorf("services.%s: secret must be op://vault/item/field or op://vault/item/section/field", name)
		}
		if s.Header != "" && !headerRE.MatchString(s.Header) {
			return fmt.Errorf("services.%s: invalid header %q", name, s.Header)
		}
		if s.Format != "" && (!strings.Contains(s.Format, "{value}") || strings.ContainsAny(s.Format, "\r\n")) {
			return fmt.Errorf("services.%s: format must be one line with {value}", name)
		}
	}
	return nil
}

// keepsSecrets reports whether a request to u is encrypted or stays on this
// host.
func keepsSecrets(u *url.URL) bool {
	ip := net.ParseIP(u.Hostname())
	return u.Host != "" && (u.Scheme == "https" || u.Scheme == "http" && ip != nil && ip.IsLoopback())
}

// Service returns a configured service with defaults filled in.
func (c *Config) Service(name string) Service {
	s := c.Services[name]
	if s.Header == "" {
		s.Header = "Authorization"
		if s.Format == "" {
			s.Format = "Bearer {value}"
		}
	}
	if s.Format == "" {
		s.Format = "{value}"
	}
	s.Ref, _ = parseSecretRef(s.Secret)
	return s
}

// ServiceNames returns the configured services in order.
func (c *Config) ServiceNames() []string {
	return slices.Sorted(maps.Keys(c.Services))
}

// agent returns the policy of an agent with inherited values filled in.
func (c *Config) agent(id string) Agent {
	a := c.Agents[id]
	if a.Mode == "" {
		a.Mode = c.DefaultMode
	}
	if a.CPUs == 0 {
		a.CPUs = c.CPUs
	}
	if a.RAM == 0 {
		a.RAM = c.RAM
	}
	if a.Disk == 0 {
		a.Disk = c.Disk
	}
	return a
}

func (c *Config) shape(a Agent) Shape {
	return Shape{Image: c.Image, CPUs: a.CPUs, RAM: a.RAM, Disk: a.Disk}
}

// owner maps a thread to the owner of its VM. ok is false if the thread runs
// on the host.
func (a Agent) owner(serverID, agentID, threadID string, main bool) (o Owner, ok bool) {
	o = Owner{ServerID: serverID, AgentID: agentID}
	switch a.Mode {
	case ModeAgent:
	case ModeThread:
		o.ThreadID = threadID
	case ModeHybrid:
		if !main {
			o.ThreadID = threadID
		}
	default:
		return Owner{}, false
	}
	return o, true
}

// spares spreads the warm pool over the shapes the configured agents can ask
// for.
func (c *Config) spares() map[Shape]int {
	var shapes []Shape
	add := func(a Agent) {
		if s := c.shape(a); a.Mode != ModeLocal && !slices.Contains(shapes, s) {
			shapes = append(shapes, s)
		}
	}
	add(c.agent(""))
	ids := make([]string, 0, len(c.Agents))
	for id := range c.Agents {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		add(c.agent(id))
	}
	want := make(map[Shape]int, len(shapes))
	for i := range c.WarmPool {
		if len(shapes) > 0 {
			want[shapes[i%len(shapes)]]++
		}
	}
	return want
}
