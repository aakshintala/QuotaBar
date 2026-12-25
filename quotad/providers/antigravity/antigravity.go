// Package antigravity reads Google Antigravity quota by running the CLI's own
// `agy usage --json`. quotad never reads the CLI's stored login.
//
// The CLI reports two allowances that run out separately: Gemini models, and
// Claude and GPT models. Each is its own provider here, so a reader sees one
// session and one weekly meter per allowance. Both share one CLI run.
package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"quotad/monitor"
)

const (
	// GeminiID is the feed id of the Gemini models' allowance.
	GeminiID = "antigravity"
	// ClaudeGPTID is the feed id of the Claude and GPT models' allowance.
	ClaudeGPTID = "antigravity-claude-gpt"

	cooldown         = 5 * time.Minute
	runTimeout       = 20 * time.Second
	maxStderrExcerpt = 200
)

// Runner runs bin with args and extra environment entries, with no stdin,
// and returns its stdout and stderr. Tests stub it.
type Runner func(ctx context.Context, bin string, env []string, args ...string) (stdout, stderr []byte, err error)

// CLI runs `agy usage` at most once every five minutes and keeps the outcome
// for both providers.
type CLI struct {
	now       func() time.Time
	lookupEnv func(string) string
	lookPath  func(string) (string, error)
	run       Runner

	mu     sync.Mutex
	ranAt  time.Time
	groups map[string][]monitor.Quota // by provider id
	err    error
}

// Option customizes a CLI.
type Option func(*CLI)

// WithNow pins the clock.
func WithNow(now func() time.Time) Option { return func(c *CLI) { c.now = now } }

// WithLookupEnv pins environment lookups so tests never read the real home.
func WithLookupEnv(f func(string) string) Option { return func(c *CLI) { c.lookupEnv = f } }

// WithLookPath pins the PATH search for the agy binary.
func WithLookPath(f func(string) (string, error)) Option { return func(c *CLI) { c.lookPath = f } }

// WithRunner pins the process runner.
func WithRunner(r Runner) Option { return func(c *CLI) { c.run = r } }

// New returns the Gemini and the Claude and GPT providers.
func New(opts ...Option) []monitor.Provider {
	c := &CLI{now: time.Now, lookupEnv: os.Getenv, lookPath: exec.LookPath, run: runCLI}
	for _, opt := range opts {
		opt(c)
	}
	return []monitor.Provider{&provider{GeminiID, c}, &provider{ClaudeGPTID, c}}
}

// runCLI is the production Runner. Stdin stays unset (/dev/null).
func runCLI(ctx context.Context, bin string, env []string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = os.TempDir() // agy takes its working directory as the project
	cmd.Env = append(os.Environ(), env...)
	cmd.WaitDelay = 2 * time.Second // do not hang on pipes a child keeps open
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

type provider struct {
	id  string
	cli *CLI
}

// ID returns the provider id (settings key and feed id).
func (p *provider) ID() string { return p.id }

// Available is cheap: an agy binary resolves, without running it.
func (p *provider) Available() bool {
	_, ok := p.cli.binary()
	return ok
}

// Fetch returns this allowance's snapshot from the shared CLI run.
func (p *provider) Fetch(ctx context.Context) (monitor.Snapshot, error) {
	c := p.cli
	c.mu.Lock()
	defer c.mu.Unlock()

	if now := c.now(); c.ranAt.IsZero() || !now.Before(c.ranAt.Add(cooldown)) {
		c.ranAt = now
		c.groups, c.err = c.usage(ctx)
	}
	if c.err != nil {
		return monitor.Snapshot{}, c.err
	}
	quotas := c.groups[p.id]
	if len(quotas) == 0 {
		return monitor.Snapshot{}, errors.New("Antigravity returned no quota for these models.")
	}
	return monitor.Snapshot{ProviderID: p.id, Quotas: quotas, CapturedAt: c.ranAt}, nil
}

// binary resolves the CLI: $AGY_BIN when set, else ~/.local/bin/agy when
// present (launchd gives quotad a minimal PATH), else a PATH search.
func (c *CLI) binary() (string, bool) {
	if bin := c.lookupEnv("AGY_BIN"); bin != "" {
		return bin, true
	}
	if home := c.lookupEnv("HOME"); home != "" {
		local := filepath.Join(home, ".local/bin/agy")
		if info, err := os.Stat(local); err == nil && !info.IsDir() {
			return local, true
		}
	}
	bin, err := c.lookPath("agy")
	return bin, err == nil
}

// usage runs `agy usage --json` and parses it.
func (c *CLI) usage(ctx context.Context) (map[string][]monitor.Quota, error) {
	bin, ok := c.binary()
	if !ok {
		return nil, errors.New("Antigravity CLI not found. Install it in ~/.local/bin or set AGY_BIN.")
	}
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()

	// Each run would otherwise leave a log file behind.
	args := []string{"--log-file", os.DevNull, "usage", "--json"}
	env := []string{"AGY_CLI_DISABLE_AUTO_UPDATE=true"}
	stdout, stderr, err := c.run(ctx, bin, env, args...)
	// agy keeps a login made over SSH apart from any other, and only looks
	// for it when it is itself run over SSH. A daemon never is, so say so
	// before giving up.
	if err != nil && strings.Contains(string(stderr), "sign in") && c.lookupEnv("SSH_CONNECTION") == "" {
		env = append(env, "SSH_CONNECTION=127.0.0.1 1 127.0.0.1 22")
		stdout, stderr, err = c.run(ctx, bin, env, args...)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("`agy usage` timed out after %v", runTimeout)
	}
	if err != nil {
		if strings.Contains(string(stderr), "sign in") {
			return nil, errors.New("Antigravity is not signed in. Run `agy login`.")
		}
		return nil, fmt.Errorf("`agy usage` failed: %w: %s", err, excerpt(stderr))
	}
	return parseUsage(stdout)
}

// excerpt trims stderr to one short line for error messages.
func excerpt(stderr []byte) string {
	r := []rune(strings.Join(strings.Fields(string(stderr)), " "))
	return string(r[:min(len(r), maxStderrExcerpt)])
}

// parseUsage decodes `agy usage --json`. A bucket is known by its id's prefix
// and its window; ones this version does not know are ignored. A bucket with
// no remaining fraction is left out, since the CLI omits it when unknown.
func parseUsage(data []byte) (map[string][]monitor.Quota, error) {
	var resp struct {
		Command struct {
			Data struct {
				Groups []struct {
					Buckets []struct {
						ID        string     `json:"id"`
						Window    string     `json:"window"`
						Remaining *float64   `json:"remaining_fraction"`
						ResetTime *time.Time `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, errors.New("`agy usage --json` output could not be decoded")
	}
	groups := map[string][]monitor.Quota{}
	for _, group := range resp.Command.Data.Groups {
		for _, b := range group.Buckets {
			prefix, _, _ := strings.Cut(b.ID, "-")
			id, ok := map[string]string{"gemini": GeminiID, "3p": ClaudeGPTID}[prefix]
			typ, known := map[string]monitor.QuotaType{
				"5h": monitor.SessionType(), "weekly": monitor.WeeklyType(),
			}[b.Window]
			if !ok || !known || b.Remaining == nil {
				continue
			}
			q := monitor.NewPercentQuota(*b.Remaining*100, typ, id)
			q.ResetsAt = b.ResetTime
			groups[id] = append(groups[id], q)
		}
	}
	return groups, nil
}
