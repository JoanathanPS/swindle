// Package agent runs next to Ollama and works for one coordinator.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/JoanathanPS/swindle/internal/ollama"
	"github.com/JoanathanPS/swindle/internal/openai"
	"github.com/JoanathanPS/swindle/internal/protocol"
)

// Version is set at build time.
var Version = "dev"

// Config is stored in a file only its owner can read, because it holds the credential.
type Config struct {
	Server         string `json:"server"`
	WorkerID       string `json:"worker_id"`
	Credential     string `json:"credential"`
	Name           string `json:"name"`
	OllamaURL      string `json:"ollama_url"`
	MaxConcurrency int    `json:"max_concurrency"`
	// AllowPull lets the coordinator make this machine download models.
	AllowPull bool `json:"allow_pull"`
	// MinFreeRAMMB stops a job when free RAM stays below it, so the machine stays usable.
	MinFreeRAMMB int64 `json:"min_free_ram_mb"`
}

// DefaultPath is where the config lives unless --config says otherwise.
func DefaultPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "agent.json"
	}
	return filepath.Join(dir, "workpool", "agent.json")
}

// Load reads and checks a config file.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no config at %s; run \"workpool-agent join\" first", path)
	}
	if err != nil {
		return nil, err
	}
	c := Config{OllamaURL: ollama.DefaultURL, MaxConcurrency: 1, MinFreeRAMMB: 150}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.Server == "" || c.Credential == "" {
		return nil, fmt.Errorf("%s is incomplete; run \"workpool-agent join\" again", path)
	}
	if c.MaxConcurrency < 1 {
		return nil, fmt.Errorf("%s: max_concurrency must be at least 1", path)
	}
	return &c, nil
}

// Save writes the config with owner-only permissions.
func (c *Config) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// CheckServer decides whether it is safe to send the credential to a server URL.
// warning is set when the connection is unencrypted but stays on a private network.
func CheckServer(raw string, insecure bool) (base *url.URL, warning string, err error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, "", fmt.Errorf("invalid server URL %q; it should look like https://pool.example.com", raw)
	}
	if u.Scheme == "https" {
		return u, "", nil
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	if host == "localhost" || (ip != nil && ip.IsLoopback()) {
		return u, "", nil
	}
	const text = "prompts, answers and the worker credential travel unencrypted to "
	// Tailscale addresses are encrypted by the tailnet itself.
	_, tailnet, _ := net.ParseCIDR("100.64.0.0/10")
	if (ip != nil && tailnet.Contains(ip)) || strings.HasSuffix(host, ".ts.net") {
		return u, "", nil
	}
	private := ip != nil && (ip.IsPrivate() || ip.IsLinkLocalUnicast()) || strings.HasSuffix(host, ".local") || !strings.Contains(host, ".") && ip == nil
	if private || insecure {
		return u, text + host + "; anyone on the network can read them. Use HTTPS if you do not trust everyone on it", nil
	}
	return nil, "", errors.New(text + host + "; use an https:// address, or pass --insecure if you accept that")
}

// Join spends a join token and returns the config to save.
func Join(ctx context.Context, base *url.URL, token, name string) (*Config, error) {
	body, err := json.Marshal(protocol.JoinRequest{Token: token, Name: name, OS: runtime.GOOS, Arch: runtime.GOARCH, AgentVersion: Version})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base.JoinPath("/worker/join").String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := noRedirect.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach the coordinator: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the coordinator refused: %s", openai.ErrorMessage(b))
	}
	var j protocol.JoinResponse
	if err := json.Unmarshal(b, &j); err != nil || j.Credential == "" {
		return nil, errors.New("unexpected answer; is this address really a workpool coordinator?")
	}
	return &Config{Server: base.String(), WorkerID: j.WorkerID, Credential: j.Credential, Name: name,
		OllamaURL: ollama.DefaultURL, MaxConcurrency: 1, MinFreeRAMMB: 150}, nil
}

// noRedirect never forwards a credential to another address.
var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
