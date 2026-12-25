package deployer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// farm is a git repository, a few "servers" and a web server that shows what
// is live on them. The servers are directories. A stand-in for ssh runs the
// real scripts in them; TestRealSSH covers ssh itself.
type farm struct {
	t      *testing.T
	root   string
	origin string
	web    *httptest.Server
	cfg    *Config
	env    *Environment
	log    bytes.Buffer
	clock  time.Time
}

// The stand-in gives each host its own directory instead of /srv/my app. A
// file hosts/NAME.hook is sourced first and can change what happens.
const fakeSSH = `#!/bin/sh
while [ "$1" != -- ]; do shift; done
host=$2 root=$(dirname "$0")
command=$(printf '%s' "$3" | sed "s#/srv/my app#$root/hosts/$host#g")
after=:
[ -e "$root/hosts/$host.hook" ] && . "$root/hosts/$host.hook"
sh -c "$command"
status=$?
$after
exit $status
`

func newFarm(t *testing.T, hosts ...string) *farm {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &farm{t: t, root: root, origin: filepath.Join(root, "origin"), clock: time.Date(2026, 4, 11, 10, 0, 0, 0, time.UTC)}
	f.write("ssh", fakeSSH)
	f.must(os.Chmod(filepath.Join(root, "ssh"), 0o755))
	f.must(os.MkdirAll(filepath.Join(root, "hosts"), 0o755))
	f.must(os.MkdirAll(f.origin, 0o755))
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	f.git("init", "-q", "-b", "main")

	// http://web/HOST answers with the live release of HOST.
	f.web = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		live := filepath.Join(root, "hosts", r.URL.Path, "current")
		if _, err := os.Stat(filepath.Join(live, "broken")); err == nil {
			w.WriteHeader(500)
			return
		}
		data, err := os.ReadFile(filepath.Join(live, "REVISION"))
		if err != nil {
			w.WriteHeader(404)
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(f.web.Close)

	f.env = &Environment{
		DeployPath: "/srv/my app", Repo: f.origin,
		HealthCheck: &HealthCheck{URL: f.web.URL + "/{host}", ExpectBody: "{revision}", Timeout: 300 * time.Millisecond, Retries: 3},
	}
	for _, h := range hosts {
		f.env.Servers = append(f.env.Servers, Server{Host: h})
	}
	f.cfg = &Config{Project: "shop", ReleasesKeep: 5, Environments: map[string]*Environment{"production": f.env}}
	f.env.check(func(format string, args ...any) { t.Errorf(format, args...) })
	return f
}

func (f *farm) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *farm) write(name, content string) {
	f.t.Helper()
	p := filepath.Join(f.root, name)
	f.must(os.MkdirAll(filepath.Dir(p), 0o755))
	f.must(os.WriteFile(p, []byte(content), 0o644))
}

func (f *farm) read(name string) string {
	data, err := os.ReadFile(filepath.Join(f.root, name))
	if err != nil {
		return "missing"
	}
	return strings.TrimSpace(string(data))
}

func (f *farm) git(args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", f.origin, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit replaces the content of the repository and returns the commit.
func (f *farm) commit(files map[string]string) string {
	f.t.Helper()
	f.git("rm", "-rqf", "--ignore-unmatch", ".")
	for name, content := range files {
		f.write("origin/"+name, content)
	}
	f.git("add", "-A", "-f")
	f.git("commit", "-q", "--allow-empty", "-m", "change")
	return f.git("rev-parse", "HEAD")
}

func (f *farm) deployer() *Deployer {
	f.t.Helper()
	d, err := New(f.cfg, "production", &f.log, []string{filepath.Join(f.root, "ssh")})
	f.must(err)
	d.now = func() time.Time { return f.clock }
	return d
}

func (f *farm) deploy() error {
	f.t.Helper()
	f.clock = f.clock.Add(time.Minute)
	return f.deployer().Run(context.Background(), "", true)
}

func (f *farm) deployOK() {
	f.t.Helper()
	if err := f.deploy(); err != nil {
		f.t.Fatalf("%v\n%s", err, f.log.String())
	}
}

func (f *farm) live(host string) string {
	target, err := os.Readlink(filepath.Join(f.root, "hosts", host, "current"))
	if err != nil {
		return "none"
	}
	return filepath.Base(target)
}

func (f *farm) wantLive(host, release string) {
	f.t.Helper()
	if got := f.live(host); got != release {
		f.t.Errorf("%s: live is %s, want %s\n%s", host, got, release, f.log.String())
	}
}

func (f *farm) noLocks() {
	f.t.Helper()
	left, _ := filepath.Glob(filepath.Join(f.root, "hosts", "*", "deploy.lock"))
	if len(left) > 0 {
		f.t.Errorf("locks left behind: %v", left)
	}
}

func wantError(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want one with %q", parts)
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("error %q does not contain %q", err, p)
		}
	}
}

func TestDeployThenRollback(t *testing.T) {
	f := newFarm(t, "a")
	f.env.Shared = []string{".env", "storage/", "it's here/"}
	f.env.BuildSteps = []string{`test -f .env; echo "it's $RELEASE" > built`, "cat"} // cat: input must be closed
	f.env.AfterSwitch = []string{`pwd >> "$DEPLOY_PATH/restarts"`}
	f.write("hosts/a/shared/.env", "KEY=1")

	first := f.commit(map[string]string{"storage/framework/keep": "x", ".env": "from git"})
	f.deployOK()
	f.wantLive("a", "20260411_100100")
	f.write("hosts/a/current/storage/upload", "photo")
	f.commit(map[string]string{"v2": ""})
	f.deployOK()
	f.wantLive("a", "20260411_100200")

	for name, want := range map[string]string{
		"current/built":                             "it's 20260411_100200",
		"current/.env":                              "KEY=1", // the server's file wins over the one in git
		"current/storage/framework/keep":            "x",     // came with the first deploy
		"current/storage/upload":                    "photo",
		"releases/20260411_100100/REVISION":         first,
		"current/storage/../storage/framework/none": "missing",
	} {
		if got := f.read("hosts/a/" + name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if fi, err := os.Stat(filepath.Join(f.root, "hosts/a/shared/it's here")); err != nil || !fi.IsDir() {
		t.Error("a missing shared directory was not made")
	}

	f.must(f.deployer().Rollback(context.Background(), ""))
	f.wantLive("a", "20260411_100100")
	if got := strings.Split(f.read("hosts/a/restarts"), "\n"); len(got) != 3 || filepath.Base(got[2]) != "20260411_100100" {
		t.Errorf("after_switch ran in %v", got)
	}
	wantError(t, f.deployer().Rollback(context.Background(), ""), "no earlier healthy release")
	f.must(f.deployer().Rollback(context.Background(), "20260411_100200"))
	f.wantLive("a", "20260411_100200")
	wantError(t, f.deployer().Rollback(context.Background(), "20260411_109900"), "not a healthy release")
	f.noLocks()
}

func TestBuildFailureOnOneServerChangesNothing(t *testing.T) {
	f := newFarm(t, "a", "b")
	f.commit(nil)
	f.deployOK()
	f.env.BuildSteps = []string{`case $DEPLOY_PATH in */b) false;; *) sleep 30;; esac`}
	f.env.RunOnce = []string{`touch "$DEPLOY_PATH/migrated"`}
	f.commit(map[string]string{"v2": ""})
	start := time.Now()
	err := f.deploy()
	wantError(t, err, "no server was switched", "b: step", "exit status 1")
	if took := time.Since(start); took > 20*time.Second || strings.Contains(err.Error(), "a: ") {
		t.Errorf("a should be stopped quietly when b fails, took %s: %v", took, err)
	}
	for _, h := range []string{"a", "b"} {
		f.wantLive(h, "20260411_100100")
		if f.read("hosts/"+h+"/migrated") != "missing" {
			t.Errorf("%s: run_once ran although a build had failed", h)
		}
		if f.read("hosts/"+h+"/releases/20260411_100200/REVISION") != "missing" {
			t.Errorf("%s: the half-built release is still there", h)
		}
	}
	f.noLocks()
}

func TestMissingSharedFile(t *testing.T) {
	f := newFarm(t, "a")
	f.env.Shared = []string{".env"}
	f.commit(nil)
	wantError(t, f.deploy(), "shared/.env does not exist")
	f.wantLive("a", "none")
}

func TestRunOnceRunsOnFirstServerOnly(t *testing.T) {
	f := newFarm(t, "a", "b")
	f.env.RunOnce = []string{`test ! -e "$DEPLOY_PATH/current"; touch "$DEPLOY_PATH/migrated"`}
	f.commit(nil)
	f.deployOK()
	if f.read("hosts/a/migrated") == "missing" || f.read("hosts/b/migrated") != "missing" {
		t.Error("run_once must run on a and not on b")
	}
}

func TestUnhealthyServerRollsBackAll(t *testing.T) {
	f := newFarm(t, "a", "b")
	f.env.AfterSwitch = []string{`echo "$RELEASE" >> "$DEPLOY_PATH/restarts"`}
	f.commit(nil)
	f.deployOK()
	f.env.BuildSteps = []string{`case $DEPLOY_PATH in */b) touch broken; esac`}
	f.commit(map[string]string{".deploy-ok": "not from the repository"})
	wantError(t, f.deploy(), "rolled back to the previous release", "b: health check failed 3 times", "status 500")
	for _, h := range []string{"a", "b"} {
		f.wantLive(h, "20260411_100100")
		if got := f.read("hosts/" + h + "/restarts"); !strings.HasSuffix(got, "20260411_100200\n20260411_100100") {
			t.Errorf("%s: the old release was not restarted: %q", h, got)
		}
	}

	// The failed release is never a target for a rollback and goes away with
	// the next good deploy.
	wantError(t, f.deployer().Rollback(context.Background(), "20260411_100200"), "not a healthy release")
	f.env.BuildSteps = nil
	f.deployOK()
	f.wantLive("b", "20260411_100300")
	if f.read("hosts/b/releases/20260411_100200/REVISION") != "missing" {
		t.Error("the failed release was not removed")
	}
}

func TestProcessThatWasNotRestartedIsNoticed(t *testing.T) {
	f := newFarm(t, "a")
	old := f.commit(nil)
	f.deployOK()
	stale := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, old) }))
	defer stale.Close()
	f.env.HealthCheck.URL = stale.URL
	f.commit(map[string]string{"v2": ""})
	wantError(t, f.deploy(), "rolled back", "is not in the answer")
	f.wantLive("a", "20260411_100100")
}

func TestFirstDeployFails(t *testing.T) {
	f := newFarm(t, "a")
	f.commit(map[string]string{"broken": ""})
	wantError(t, f.deploy(), "this was the first deploy")
	f.wantLive("a", "none")
	f.noLocks()
}

func TestKeepFailedRelease(t *testing.T) {
	f := newFarm(t, "a")
	f.commit(map[string]string{"broken": ""})
	wantError(t, f.deployer().Run(context.Background(), "", false), "stays live although it failed")
	f.wantLive("a", "20260411_100000")
}

func TestRollbackThatFailsIsLoud(t *testing.T) {
	f := newFarm(t, "a", "b")
	f.commit(nil)
	f.deployOK()
	f.env.AfterSwitch = []string{`echo "$RELEASE" >> "$DEPLOY_PATH/restarts"`}
	// b goes down as soon as the new release is live there.
	f.write("hosts/b.hook", `case $command in *current.new*"'releases/20260411_100200' ''"*) after="touch $root/down";; esac
[ -e "$root/down" ] && exit 255`)
	f.commit(map[string]string{"broken": ""})
	wantError(t, f.deploy(), "ROLLBACK FAILED", "b: ssh failed or lost the connection", "because of")
	f.wantLive("a", "20260411_100100") // a is not given up because of b
	if got := f.read("hosts/a/restarts"); !strings.HasSuffix(got, "20260411_100100") {
		t.Errorf("a was not restarted: %q", got)
	}
}

func TestConnectionLostWhileSwitching(t *testing.T) {
	f := newFarm(t, "a", "b")
	f.commit(nil)
	f.deployOK()
	// b switches, but the answer never arrives.
	f.write("hosts/b.hook", `case $command in *current.new*"'releases/20260411_100200' ''"*) sh -c "$command"; exit 255;; esac`)
	f.commit(map[string]string{"v2": ""})
	wantError(t, f.deploy(), "rolled back", "lost the connection")
	f.wantLive("a", "20260411_100100")
	f.wantLive("b", "20260411_100100")
}

func TestAllServersGetTheSameCommit(t *testing.T) {
	f := newFarm(t, "a", "b")
	f.commit(nil)
	// Somebody pushes after a has fetched and before b does.
	f.write("hosts/b.hook", `case $command in *"fetch -q"*) git -C "$root/origin" -c user.name=x -c user.email=x@example.com commit -q --allow-empty -m later;; esac`)
	f.deployOK()
	a, b := f.read("hosts/a/current/REVISION"), f.read("hosts/b/current/REVISION")
	if a != b || a == f.git("rev-parse", "HEAD") {
		t.Errorf("a has %s, b has %s", a, b)
	}
}

func TestGivenCommit(t *testing.T) {
	f := newFarm(t, "a", "b")
	first := f.commit(map[string]string{"v1": ""})
	f.commit(map[string]string{"v2": ""})
	f.must(f.deployer().Run(context.Background(), first, true))
	for _, h := range []string{"a", "b"} {
		if f.read("hosts/"+h+"/current/REVISION") != first || f.read("hosts/"+h+"/current/v1") != "" {
			t.Errorf("%s does not have the commit that was asked for", h)
		}
	}
	f.git("checkout", "-q", "-b", "feature")
	other := f.commit(map[string]string{"v3": ""})
	f.git("checkout", "-q", "main")
	wantError(t, f.deployer().Run(context.Background(), other, true), "is not on branch main")
	wantError(t, f.deployer().Run(context.Background(), "--output=x", true), "not a commit id")
}

func TestOneDeployAtATime(t *testing.T) {
	f := newFarm(t, "a")
	f.env.BuildSteps = []string{`touch "$DEPLOY_PATH/building"; while [ ! -e "$DEPLOY_PATH/go" ]; do sleep 0.05; done`}
	f.commit(nil)
	first, second := f.deployer(), f.deployer()
	result := make(chan error, 1)
	go func() { result <- first.Run(context.Background(), "", true) }()
	waitFor(t, func() bool { return f.read("hosts/a/building") != "missing" })
	wantError(t, second.Run(context.Background(), "", true), "another deploy is running", "since 2026-04-11T10:00:00Z")
	if f.read("hosts/a/deploy.lock/owner") == "missing" {
		t.Error("the refused deploy removed the lock of the running one")
	}
	f.write("hosts/a/go", "")
	f.must(<-result)
	f.noLocks()
}

func TestLockEndsWithTheConnection(t *testing.T) {
	f := newFarm(t, "local")
	dir := filepath.Join(f.root, "hosts", "x")
	h := f.deployer().hosts[0]
	lost := make(chan error, 1)
	release, err := h.lock(context.Background(), dir, "me", func(err error) { lost <- err })
	f.must(err)
	defer release()
	pid := f.read("hosts/x/deploy.lock/pid")
	f.must(exec.Command("pkill", "-P", pid).Run()) // what the shell reads from is gone
	select {
	case err := <-lost:
		wantError(t, err, "lost the connection")
	case <-time.After(5 * time.Second):
		t.Fatal("nobody noticed")
	}
	waitFor(t, func() bool { return f.read("hosts/x/deploy.lock/pid") == "missing" })

	// After a crash of the server the lock stays, and the message says so.
	f.write("hosts/x/deploy.lock/pid", pid)
	_, err = h.lock(context.Background(), dir, "me", func(error) {})
	wantError(t, err, "its process is gone", "rm -r")
}

func TestInterrupt(t *testing.T) {
	for _, tc := range []struct{ name, step, want string }{
		{"while building", "build", "no server was switched"},
		{"while waiting for health", "health", "rolled back"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFarm(t, "a", "b")
			f.commit(nil)
			f.deployOK()
			ctx, cancel := context.WithCancelCause(context.Background())
			interrupt := func() { cancel(errors.New("interrupted")) }
			if tc.step == "build" {
				f.env.BuildSteps = []string{`touch "$DEPLOY_PATH/building"; sleep 30`}
				go func() {
					waitFor(t, func() bool { return f.read("hosts/a/building") != "missing" && f.read("hosts/b/building") != "missing" })
					interrupt()
				}()
			} else {
				f.env.HealthCheck.Timeout = time.Minute
				var once sync.Once
				slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.Contains(f.live(r.URL.Path), "100200") {
						once.Do(interrupt)
						<-r.Context().Done()
					}
				}))
				defer slow.Close()
				f.env.HealthCheck.URL, f.env.HealthCheck.ExpectBody = slow.URL+"/{host}", ""
			}
			f.clock = f.clock.Add(time.Minute)
			start := time.Now()
			wantError(t, f.deployer().Run(ctx, "", true), "interrupted", tc.want)
			if took := time.Since(start); took > 20*time.Second {
				t.Errorf("took %s", took)
			}
			f.wantLive("a", "20260411_100100")
			f.wantLive("b", "20260411_100100")
			f.noLocks()
		})
	}
}

func TestInterruptWhileAServerDoesNotAnswer(t *testing.T) {
	f := newFarm(t, "a")
	f.write("hosts/a.hook", `touch "$root/asked"; sleep 30`)
	ctx, cancel := context.WithCancelCause(context.Background())
	go func() {
		waitFor(t, func() bool { return f.read("asked") != "missing" })
		cancel(errors.New("interrupted"))
	}()
	start := time.Now()
	wantError(t, f.deployer().Run(ctx, "", true), "interrupted")
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("took %s", took)
	}
}

func TestStepTimeout(t *testing.T) {
	f := newFarm(t, "a")
	f.env.StepTimeout = time.Second
	f.env.BuildSteps = []string{"sleep 60 | cat"}
	f.commit(nil)
	start := time.Now()
	wantError(t, f.deploy(), "took longer than 1s")
	// Killing only the shell would leave sleep, and its open output, behind.
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("took %s", took)
	}
}

// A reader that opens files through current all the time must never miss one.
func TestSwitchIsAtomic(t *testing.T) {
	f := newFarm(t, "local")
	dir := filepath.Join(f.root, "hosts", "x")
	f.write("hosts/x/releases/1/page", "x")
	f.write("hosts/x/releases/2/page", "x")
	h := f.deployer().hosts[0]
	swap := func(to string) {
		if _, err := h.read(context.Background(), switchScript, dir, "releases/"+to, ""); err != nil {
			t.Fatal(err)
		}
	}
	swap("1")
	stop, misses := make(chan struct{}), make(chan int)
	for range 4 {
		go func() {
			n := 0
			for {
				select {
				case <-stop:
					misses <- n
					return
				default:
					if _, err := os.Lstat(filepath.Join(dir, "current")); err != nil {
						n++
					}
				}
			}
		}()
	}
	for i := range 60 {
		swap(fmt.Sprint(i%2 + 1))
	}
	close(stop)
	for range 4 {
		if n := <-misses; n > 0 {
			t.Errorf("current was missing %d times", n)
		}
	}
	if f.read("hosts/x/releases/1/current.new/page") != "missing" {
		t.Error("the link was moved into the old release instead of replacing current")
	}
}

func TestCurrentThatIsADirectory(t *testing.T) {
	f := newFarm(t, "a")
	f.write("hosts/a/current/index.php", "precious")
	f.commit(nil)
	wantError(t, f.deploy(), "is not a symlink")
	if f.read("hosts/a/current/index.php") != "precious" {
		t.Error("the directory was touched")
	}
	f.noLocks()
}

func TestOldReleasesAreRemoved(t *testing.T) {
	f := newFarm(t, "a")
	f.cfg.ReleasesKeep = 3
	f.commit(nil)
	for range 5 {
		f.deployOK()
	}
	states, err := f.deployer().State(context.Background())
	f.must(err)
	var names []string
	for _, r := range states[0].Releases {
		names = append(names, r.Name)
	}
	if got := strings.Join(names, " "); got != "20260411_100300 20260411_100400 20260411_100500" {
		t.Errorf("left: %s", got)
	}
}

func TestObsolete(t *testing.T) {
	r := []Release{{Name: "1", OK: true, Live: true}, {Name: "2", OK: true}, {Name: "3"}, {Name: "4", OK: true}, {Name: "5", OK: true}}
	if got := strings.Join(obsolete(r, 2), " "); got != "4 3 2" { // 1 is live after a rollback
		t.Errorf("got %q", got)
	}
}

func TestRollbackNeedsTheReleaseOnEveryServer(t *testing.T) {
	states := []ServerState{
		{Server: "a", Releases: []Release{{Name: "1", OK: true, Revision: "one"}, {Name: "2", OK: true}, {Name: "3", OK: true, Live: true}}},
		{Server: "b", Releases: []Release{{Name: "1", OK: true, Revision: "one"}, {Name: "3", OK: true, Live: true}}},
	}
	to := ""
	if revision, err := pickRollback(states, &to); err != nil || to != "1" || revision != "one" {
		t.Errorf("got %q %q %v", to, revision, err)
	}
	to = "2"
	_, err := pickRollback(states, &to)
	wantError(t, err, "2 is not a healthy release on every server")
}

func TestClockGoingBackwards(t *testing.T) {
	f := newFarm(t, "a")
	f.commit(nil)
	f.deployOK()
	f.clock = f.clock.Add(-time.Hour)
	f.deployOK()
	f.wantLive("a", "20260411_100101") // still sorted after 100100
	f.must(f.deployer().Rollback(context.Background(), ""))
	f.wantLive("a", "20260411_100100")
}

func TestNotification(t *testing.T) {
	f := newFarm(t, "a")
	f.commit(nil)
	f.env.Notify.SlackWebhook = "${TEST_SLACK_HOOK}"
	wantError(t, f.deploy(), "TEST_SLACK_HOOK is not set")
	f.wantLive("a", "none")

	var got string
	slack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		got = string(data)
		w.WriteHeader(500)
	}))
	defer slack.Close()
	t.Setenv("TEST_SLACK_HOOK", slack.URL+"/s3cret")
	f.deployOK() // a chat that fails does not fail the deploy
	if !strings.Contains(got, "is live on production") {
		t.Errorf("sent %s", got)
	}
	if log := f.log.String(); !strings.Contains(log, "warning: slack: status 500") || strings.Contains(log, "s3cret") {
		t.Errorf("log: %s", log)
	}
	f.commit(map[string]string{"broken": ""})
	wantError(t, f.deploy(), "rolled back")
	if !strings.Contains(got, "deploy to production failed") || !strings.Contains(got, "status 500 instead of 200") {
		t.Errorf("sent %s", got)
	}
}

// Tools like Deployer and Capistrano leave an absolute link behind.
func TestTakingOverFromAnotherTool(t *testing.T) {
	f := newFarm(t, "a")
	f.write("hosts/a/releases/41/REVISION", "old")
	f.must(os.Symlink(filepath.Join(f.root, "hosts/a/releases/41"), filepath.Join(f.root, "hosts/a/current")))
	f.env.AfterSwitch = []string{`pwd >> "$DEPLOY_PATH/restarts"`}
	f.commit(map[string]string{"broken": ""})
	wantError(t, f.deploy(), "rolled back to the previous release")
	if got := f.read("hosts/a/restarts"); !strings.HasSuffix(got, "/releases/41") {
		t.Errorf("the old release was not restarted: %q", got)
	}
}

// A laptop wakes up, its deploy fails, and a colleague has deployed meanwhile.
func TestRollbackLeavesANewerDeployAlone(t *testing.T) {
	f := newFarm(t, "a", "b")
	f.commit(nil)
	f.deployOK()
	f.env.AfterSwitch = []string{`case $DEPLOY_PATH in */a) ln -s releases/20260411_100900 x; mv -fh x "$DEPLOY_PATH/current" 2>/dev/null || mv -Tf x "$DEPLOY_PATH/current"; false;; esac`}
	f.commit(map[string]string{"v2": ""})
	wantError(t, f.deploy(), "ROLLBACK FAILED", "a: ", "releases/20260411_100900 by somebody else")
	f.wantLive("a", "20260411_100900")
	f.wantLive("b", "20260411_100100")
}

func TestLockOfSomebodyElseStays(t *testing.T) {
	f := newFarm(t, "local")
	dir := filepath.Join(f.root, "hosts", "x")
	h := f.deployer().hosts[0]
	release, err := h.lock(context.Background(), dir, "sleeping laptop", func(error) {})
	f.must(err)
	f.must(os.RemoveAll(filepath.Join(dir, "deploy.lock"))) // by hand, because it hung
	second, err := h.lock(context.Background(), dir, "colleague", func(error) {})
	f.must(err)
	release()
	if got := f.read("hosts/x/deploy.lock/owner"); got != "colleague" {
		t.Errorf("the lock belongs to %q", got)
	}
	second()
	f.noLocks()
}

func TestUnpackingThatFailsIsNoticed(t *testing.T) {
	f := newFarm(t, "local")
	h := f.deployer().hosts[0]
	f.must(os.MkdirAll(filepath.Join(f.root, "x/releases"), 0o755))
	f.git("init", "-q", "--bare", filepath.Join(f.root, "x/repo"))
	if _, err := h.read(context.Background(), extractScript, filepath.Join(f.root, "x"), "1", strings.Repeat("0", 40)); err == nil {
		t.Error("an empty release would have gone live")
	}
}

func TestSSHArguments(t *testing.T) {
	h := &host{Server: Server{Host: "web1", User: "deploy", Port: 2222, SSHKey: "~/key"}, ssh: []string{"ssh", "-F", "x"}}
	got := strings.Join(h.command(context.Background(), "exit 0", "it's").Args, " ")
	// Without BatchMode ssh would ask for a password and wait for ever.
	for _, want := range []string{"ssh -F x ", " -o BatchMode=yes ", " -p 2222 -l deploy -i ~/key ", ` -- web1 'sh' '-c' 'exit 0' 'deploy' 'it'\''s'`} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is not in %s", want, got)
		}
	}
}

func TestIPv6Address(t *testing.T) {
	d := &Deployer{}
	for name, want := range map[string]string{"local": "localhost", "web1": "web1", "2001:db8::1": "[2001:db8::1]"} {
		if got := d.address(&host{Server: Server{Host: name}}); got != want {
			t.Errorf("%s: %s", name, got)
		}
	}
}

func waitFor(t *testing.T, ok func() bool) {
	for range 600 {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("waited in vain")
}
