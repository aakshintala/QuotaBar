package antigravity_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"quotad/monitor"
	"quotad/providers/antigravity"
)

var asOf = time.Date(2026, 12, 25, 22, 30, 0, 0, time.UTC)

// call is one stubbed CLI run: what it returns, and the environment it got.
type call struct {
	stdout, stderr string
	err            error
}

type stub struct {
	replies []call
	envs    [][]string
	args    []string
	now     time.Time
}

func (s *stub) run(_ context.Context, _ string, env []string, args ...string) ([]byte, []byte, error) {
	r := s.replies[min(len(s.envs), len(s.replies)-1)]
	s.envs, s.args = append(s.envs, env), args
	return []byte(r.stdout), []byte(r.stderr), r.err
}

func (s *stub) providers() (gemini, claudeGPT monitor.Provider) {
	s.now = asOf
	ps := antigravity.New(
		antigravity.WithNow(func() time.Time { return s.now }),
		antigravity.WithLookupEnv(func(k string) string { return map[string]string{"AGY_BIN": "/opt/agy"}[k] }),
		antigravity.WithRunner(s.run),
	)
	return ps[0], ps[1]
}

func fixture(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("testdata/usage.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func fetch(t *testing.T, p monitor.Provider) monitor.Snapshot {
	t.Helper()
	snap, err := p.Fetch(t.Context())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	return snap
}

func TestBothAllowancesComeFromOneRun(t *testing.T) {
	s := &stub{replies: []call{{stdout: fixture(t)}}}
	gemini, claudeGPT := s.providers()

	snap := fetch(t, gemini)
	if snap.ProviderID != "antigravity" || !snap.CapturedAt.Equal(asOf) || len(snap.Quotas) != 2 {
		t.Fatalf("snap = %+v", snap)
	}
	weekly, session := snap.Quotas[0], snap.Quotas[1]
	if weekly.Type.Key() != "weekly" || *weekly.PercentRemaining != 62.5 || weekly.ResetsAt == nil {
		t.Errorf("weekly = %+v", weekly)
	}
	if session.Type.Key() != "session" || *session.PercentRemaining != 90 {
		t.Errorf("session = %+v", session)
	}

	// An allowance nobody has used yet has no reset time.
	other := fetch(t, claudeGPT)
	if other.ProviderID != "antigravity-claude-gpt" || len(other.Quotas) != 2 ||
		*other.Quotas[0].PercentRemaining != 100 || other.Quotas[0].ResetsAt != nil {
		t.Errorf("other = %+v", other)
	}
	if len(s.envs) != 1 || !slices.Contains(s.args, "usage") {
		t.Errorf("runs = %d, args = %v", len(s.envs), s.args)
	}

	s.now = asOf.Add(5 * time.Minute)
	if snap := fetch(t, gemini); len(s.envs) != 2 || !snap.CapturedAt.Equal(s.now) {
		t.Errorf("after the cooldown: runs = %d, captured %v", len(s.envs), snap.CapturedAt)
	}
}

func TestFindsALoginMadeOverSSH(t *testing.T) {
	signedOut := call{stderr: "Error: Please sign in to view account usage.", err: errors.New("exit status 1")}
	s := &stub{replies: []call{signedOut, {stdout: fixture(t)}}}
	gemini, _ := s.providers()
	fetch(t, gemini)
	if len(s.envs) != 2 || strings.Contains(strings.Join(s.envs[0], " "), "SSH_CONNECTION") ||
		!strings.Contains(strings.Join(s.envs[1], " "), "SSH_CONNECTION=") {
		t.Errorf("envs = %v", s.envs)
	}

	s = &stub{replies: []call{signedOut}}
	gemini, _ = s.providers()
	if _, err := gemini.Fetch(t.Context()); err == nil || !strings.Contains(err.Error(), "agy login") {
		t.Errorf("err = %v", err)
	}
}

func TestBadOutputIsAnErrorAndIsNotRetriedAtOnce(t *testing.T) {
	for name, reply := range map[string]call{
		"not JSON":  {stdout: "oops"},
		"no quota":  {stdout: `{"command":{"data":{"groups":[]}}}`},
		"no amount": {stdout: `{"command":{"data":{"groups":[{"buckets":[{"id":"gemini-5h","window":"5h"}]}]}}}`},
		"crash":     {stderr: "boom", err: errors.New("exit status 2")},
	} {
		s := &stub{replies: []call{reply}}
		gemini, _ := s.providers()
		for range 2 {
			if _, err := gemini.Fetch(t.Context()); err == nil {
				t.Errorf("%s: no error", name)
			}
		}
		if len(s.envs) != 1 {
			t.Errorf("%s: runs = %d, want 1", name, len(s.envs))
		}
	}
}
