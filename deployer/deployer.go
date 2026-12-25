package deployer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kasidit-wansudon/deploy-kit/notifier"
)

// undoTime is what a rollback gets for its shell commands, without the health
// check. It runs also after Ctrl-C, so it needs a limit of its own.
const undoTime = 5 * time.Minute

// Deployer works on one environment.
type Deployer struct {
	project  string
	envName  string
	keep     int
	env      *Environment
	hosts    []*host
	out      io.Writer
	notifier []notifier.Notifier
	now      func() time.Time
}

// New prepares a Deployer. ssh is the ssh program with leading arguments, for
// example {"ssh", "-F", "deploy_ssh_config"}; empty means "ssh".
func New(c *Config, envName string, out io.Writer, ssh []string) (*Deployer, error) {
	name, env, err := c.Environment(envName)
	if err != nil {
		return nil, err
	}
	if len(ssh) == 0 {
		ssh = []string{"ssh"}
	}
	d := &Deployer{
		project: c.Project, envName: name, keep: c.ReleasesKeep, env: env,
		out: &syncWriter{w: out}, now: time.Now,
	}
	for _, s := range env.Servers {
		d.hosts = append(d.hosts, &host{Server: s, ssh: ssh, out: d.out})
	}
	return d, nil
}

// Release is one directory below releases/.
type Release struct {
	Name     string
	Revision string
	OK       bool // it was healthy once
	Live     bool
}

// ServerState is what is on one server.
type ServerState struct {
	Server   string
	Target   string // where the link current points to, "" if there is none
	Releases []Release
}

// Live returns the release that is live, or nil.
func (s ServerState) Live() *Release {
	for i := range s.Releases {
		if s.Releases[i].Live {
			return &s.Releases[i]
		}
	}
	return nil
}

func (s ServerState) revision() string {
	if r := s.Live(); r != nil {
		return r.Revision
	}
	return ""
}

var releaseName = regexp.MustCompile(`^\d{8}_\d{6}$`)

var commitID = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

const releaseLayout = "20060102_150405"

func parseState(server, out string) ServerState {
	s := ServerState{Server: server}
	for _, line := range strings.Split(out, "\n") {
		if t, ok := strings.CutPrefix(line, "current "); ok {
			s.Target = t
			continue
		}
		f := strings.Fields(line)
		if len(f) < 3 || f[0] != "release" || !releaseName.MatchString(f[1]) {
			continue
		}
		r := Release{Name: f[1], OK: f[2] == "ok", Live: path.Base(s.Target) == f[1]}
		if len(f) > 3 {
			r.Revision = f[3]
		}
		s.Releases = append(s.Releases, r)
	}
	slices.SortFunc(s.Releases, func(a, b Release) int { return strings.Compare(a.Name, b.Name) })
	return s
}

// State reads all servers.
func (d *Deployer) State(ctx context.Context) ([]ServerState, error) {
	states := make([]ServerState, len(d.hosts))
	err := d.each(ctx, func(ctx context.Context, i int, h *host) error {
		out, err := h.read(ctx, stateScript, d.env.DeployPath)
		states[i] = parseState(h.name(), out)
		return err
	})
	return states, err
}

// all runs f for all servers at the same time and waits for every one.
func (d *Deployer) all(ctx context.Context, f func(ctx context.Context, i int, h *host) error) error {
	errs := make([]error, len(d.hosts))
	var wg sync.WaitGroup
	for i, h := range d.hosts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := f(ctx, i, h); err != nil {
				errs[i] = fmt.Errorf("%s: %w", h.name(), err)
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// each is all, but the first failure stops the others, and only real failures
// are reported. Not for a rollback: that must not be given up on one server
// because it failed on another one.
func (d *Deployer) each(ctx context.Context, f func(ctx context.Context, i int, h *host) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stopped := errors.New("stopped because another server failed")
	return d.all(ctx, func(ctx context.Context, i int, h *host) error {
		err := f(ctx, i, h)
		if errors.Is(err, stopped) {
			return nil
		}
		if err != nil {
			cancel(stopped)
		}
		return err
	})
}

func (d *Deployer) say(format string, args ...any) { fmt.Fprintf(d.out, "==> "+format+"\n", args...) }

// begin takes the lock on every server and reads their state. The returned
// context ends when a lock is lost.
func (d *Deployer) begin(ctx context.Context) (context.Context, []ServerState, func(), error) {
	n, err := d.env.Notify.expand()
	if err != nil {
		return nil, nil, nil, err
	}
	d.notifier = nil
	if n.SlackWebhook != "" {
		d.notifier = append(d.notifier, notifier.Slack{Webhook: n.SlackWebhook})
	}
	if n.DingTalkWebhook != "" {
		d.notifier = append(d.notifier, notifier.DingTalk{Webhook: n.DingTalkWebhook, Secret: n.DingTalkSecret})
	}

	ctx, cancel := context.WithCancelCause(ctx)
	releases := make([]func(), len(d.hosts))
	end := func() {
		var wg sync.WaitGroup
		for _, release := range releases {
			if release != nil {
				wg.Add(1)
				go func() { defer wg.Done(); release() }()
			}
		}
		wg.Wait()
		cancel(nil)
	}
	me, _ := os.Hostname()
	owner := fmt.Sprintf("%s@%s since %s", os.Getenv("USER"), me, d.now().UTC().Format(time.RFC3339))
	err = d.each(ctx, func(ctx context.Context, i int, h *host) (err error) {
		releases[i], err = h.lock(ctx, d.env.DeployPath, owner, cancel)
		return err
	})
	var states []ServerState
	if err == nil {
		states, err = d.State(ctx)
	}
	if err != nil {
		end()
		return nil, nil, nil, err
	}
	return ctx, states, end, nil
}

// Run deploys commit, or the newest one of the branch if it is empty. When the
// new release does not become healthy and rollback is set, all servers go back
// to what they had.
func (d *Deployer) Run(ctx context.Context, commit string, rollback bool) error {
	if commit != "" && !commitID.MatchString(commit) {
		return fmt.Errorf("%q is not a commit id", commit)
	}
	start := d.now()
	ctx, before, end, err := d.begin(ctx)
	if err != nil {
		return err
	}
	defer end()

	name := d.newName(before)
	revision, err := d.prepare(ctx, name, commit)
	if err != nil {
		d.undo(ctx, func(ctx context.Context, _ int, h *host) error {
			_, err := h.read(ctx, removeScript, d.env.DeployPath, name)
			return err
		})
		return d.finish(ctx, start, name, revision, fmt.Errorf("no server was switched: %w", err))
	}

	d.say("switching to %s", name)
	target := "releases/" + name
	err = d.each(ctx, func(ctx context.Context, _ int, h *host) error {
		return d.link(ctx, h, target, "")
	})
	if err == nil {
		err = d.each(ctx, func(ctx context.Context, _ int, h *host) error {
			return d.restart(ctx, h, target, revision)
		})
	}
	if err != nil {
		if !rollback {
			return d.finish(ctx, start, name, revision, fmt.Errorf("%s stays live although it failed: %w", name, err))
		}
		return d.finish(ctx, start, name, revision, d.goBack(ctx, target, before, err))
	}

	d.undo(ctx, func(ctx context.Context, i int, h *host) error {
		if _, err := h.read(ctx, markScript, d.env.DeployPath, name); err != nil {
			return err
		}
		old := append([]string{d.env.DeployPath}, obsolete(before[i].Releases, d.keep-1)...)
		_, err := h.read(ctx, removeScript, old...)
		return err
	})
	return d.finish(ctx, start, name, revision, nil)
}

// newName is the current time, or later when a server already has a release
// from the future: the order of the names is the order of the deploys.
func (d *Deployer) newName(states []ServerState) string {
	t := d.now().UTC().Truncate(time.Second)
	for _, s := range states {
		if n := len(s.Releases); n > 0 {
			if last, err := time.Parse(releaseLayout, s.Releases[n-1].Name); err == nil && !t.After(last) {
				t = last.Add(time.Second)
			}
		}
	}
	return t.Format(releaseLayout)
}

// prepare builds the release on every server without touching what is live.
func (d *Deployer) prepare(ctx context.Context, name, commit string) (revision string, err error) {
	p, e := d.env.DeployPath, d.env
	d.say("%s: fetching %s", d.envName, e.Branch)
	// The first server decides which commit it is. The others fetch later and
	// so have it too, even when somebody pushes in between.
	first := d.hosts[0]
	if revision, err = first.read(ctx, fetchScript, p, e.Repo, e.Branch, commit); err != nil {
		return "", fmt.Errorf("%s: %w", first.name(), err)
	}
	d.say("building %s from %.10s", name, revision)
	err = d.each(ctx, func(ctx context.Context, i int, h *host) error {
		if i > 0 {
			if _, err := h.read(ctx, fetchScript, p, e.Repo, e.Branch, commit); err != nil {
				return err
			}
		}
		if _, err := h.read(ctx, extractScript, p, name, revision); err != nil {
			return err
		}
		for _, s := range e.Shared {
			kind := "file"
			if strings.HasSuffix(s, "/") {
				kind = "dir"
			}
			if _, err := h.read(ctx, shareScript, p, name, path.Clean(s), kind); err != nil {
				return err
			}
		}
		return d.steps(ctx, h, e.BuildSteps, "releases/"+name, revision)
	})
	if err != nil {
		return revision, err
	}
	if err := d.steps(ctx, first, e.RunOnce, "releases/"+name, revision); err != nil {
		return revision, fmt.Errorf("%s: %w", first.name(), err)
	}
	return revision, context.Cause(ctx)
}

func (d *Deployer) steps(ctx context.Context, h *host, steps []string, target, revision string) error {
	for _, step := range steps {
		fmt.Fprintf(d.out, "[%s] $ %s\n", h.name(), step)
		c, cancel := context.WithTimeoutCause(ctx, d.env.StepTimeout, fmt.Errorf("took longer than %s", d.env.StepTimeout))
		err := h.stream(c, stepScript, d.env.DeployPath, target, path.Base(target), revision, step)
		cancel()
		if err != nil {
			return fmt.Errorf("step %q: %w", step, err)
		}
	}
	return nil
}

// link points current to target. With from it does so only where from is still
// live, or target already.
func (d *Deployer) link(ctx context.Context, h *host, target, from string) error {
	_, err := h.read(ctx, switchScript, d.env.DeployPath, target, from)
	return err
}

// restart runs after_switch and waits until the health check is satisfied.
func (d *Deployer) restart(ctx context.Context, h *host, target, revision string) error {
	if err := d.steps(ctx, h, d.env.AfterSwitch, target, revision); err != nil {
		return err
	}
	if d.env.HealthCheck == nil {
		return nil
	}
	return d.env.HealthCheck.wait(ctx, d.address(h), revision)
}

// address is what {host} stands for in a URL.
func (d *Deployer) address(h *host) string {
	switch {
	case h.Host == "local":
		return "localhost"
	case strings.Contains(h.Host, ":"): // IPv6
		return "[" + h.Host + "]"
	}
	return h.Host
}

// goBack restores the links that were there before. It also touches servers
// whose switch failed: after a lost connection nobody knows how far it came.
func (d *Deployer) goBack(ctx context.Context, failed string, before []ServerState, reason error) error {
	d.say("failed: %v", reason)
	d.say("rolling back")
	limit := undoTime
	if d.env.HealthCheck != nil {
		limit += d.env.HealthCheck.Timeout
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
	defer cancel()
	err := d.all(ctx, func(ctx context.Context, i int, h *host) error {
		if err := d.link(ctx, h, before[i].Target, failed); err != nil || before[i].Target == "" {
			return err
		}
		return d.restart(ctx, h, before[i].Target, before[i].revision())
	})
	if err != nil {
		return fmt.Errorf("ROLLBACK FAILED, look at the servers now: %w\nthe deploy failed because of: %w", err, reason)
	}
	back := "the previous release"
	if before[0].Target == "" {
		back = "nothing, this was the first deploy"
	}
	return fmt.Errorf("rolled back to %s: %w", back, reason)
}

// undo does work that must happen even after Ctrl-C and whose failure does not
// change the result of the deploy.
func (d *Deployer) undo(ctx context.Context, f func(context.Context, int, *host) error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoTime)
	defer cancel()
	if err := d.all(ctx, f); err != nil {
		d.say("warning: could not tidy up: %v", err)
	}
}

// obsolete picks the releases to delete: everything unfinished, and healthy
// ones beyond the newest keep. The live one always stays, because it is what
// a rollback goes back to.
func obsolete(releases []Release, keep int) []string {
	var out []string
	if slices.ContainsFunc(releases, func(r Release) bool { return r.Live }) {
		keep--
	}
	for _, r := range slices.Backward(releases) {
		switch {
		case r.Live:
		case r.OK && keep > 0:
			keep--
		default:
			out = append(out, r.Name)
		}
	}
	return out
}

// Rollback makes an earlier release live, by default the newest healthy one
// before the current one. All servers get the same release.
func (d *Deployer) Rollback(ctx context.Context, to string) error {
	start := d.now()
	ctx, states, end, err := d.begin(ctx)
	if err != nil {
		return err
	}
	defer end()
	revision, err := pickRollback(states, &to)
	if err != nil {
		return err
	}
	d.say("%s: switching back to %s", d.envName, to)
	err = d.all(ctx, func(ctx context.Context, _ int, h *host) error {
		if err := d.link(ctx, h, "releases/"+to, ""); err != nil {
			return err
		}
		return d.restart(ctx, h, "releases/"+to, revision)
	})
	if err != nil {
		err = fmt.Errorf("switching back to %s: %w", to, err)
	}
	return d.finish(ctx, start, to, revision, err)
}

func pickRollback(states []ServerState, to *string) (revision string, err error) {
	common := map[string]int{}
	for _, s := range states {
		live := s.Live()
		if live == nil && *to == "" {
			return "", fmt.Errorf("%s: no release is live, choose one with --to", s.Server)
		}
		for _, r := range s.Releases {
			if r.OK && (*to == r.Name || *to == "" && r.Name < live.Name) {
				common[r.Name]++
				revision = r.Revision
			}
		}
	}
	best := ""
	for name, n := range common {
		if n == len(states) && name > best {
			best = name
		}
	}
	switch {
	case best == "" && *to == "":
		return "", errors.New("there is no earlier healthy release that every server has")
	case best == "":
		return "", fmt.Errorf("%s is not a healthy release on every server, see \"deploy releases\"", *to)
	}
	*to = best
	for _, r := range states[0].Releases {
		if r.Name == best {
			revision = r.Revision
		}
	}
	return revision, nil
}

// finish reports the result and passes err on. A chat that cannot be reached
// does not make a good deploy fail.
func (d *Deployer) finish(ctx context.Context, start time.Time, name, revision string, err error) error {
	took := d.now().Sub(start).Round(time.Second)
	m := notifier.Message{Title: fmt.Sprintf("%s: %s is live on %s", d.project, name, d.envName)}
	if err != nil {
		m.Title = fmt.Sprintf("%s: deploy to %s failed", d.project, d.envName)
		m.Lines = append(m.Lines, "error: "+err.Error())
	} else {
		d.say("%s is live (%s)", name, took)
	}
	var servers []string
	for _, h := range d.hosts {
		servers = append(servers, h.name())
	}
	m.Lines = append(m.Lines, "release: "+name, "commit: "+fmt.Sprintf("%.10s", revision),
		"servers: "+strings.Join(servers, ", "), "took: "+took.String())
	for _, n := range d.notifier {
		if err := n.Notify(context.WithoutCancel(ctx), m); err != nil {
			d.say("warning: %v", err)
		}
	}
	return err
}
