// Package deployer puts a git branch live on one or more servers: every server
// builds first, then all of them switch, and if the result is not healthy all
// of them go back.
package deployer

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Config is the content of deploy.yaml.
type Config struct {
	Project      string                  `yaml:"project"`
	ReleasesKeep int                     `yaml:"releases_keep"`
	Environments map[string]*Environment `yaml:"environments"`
}

// Environment is one place the project is deployed to.
type Environment struct {
	Servers     []Server      `yaml:"servers"`
	DeployPath  string        `yaml:"deploy_path"`
	Repo        string        `yaml:"repo"`
	Branch      string        `yaml:"branch"`
	Shared      []string      `yaml:"shared"`       // paths kept in shared/ and linked into every release
	BuildSteps  []string      `yaml:"build_steps"`  // on every server, before anything is switched
	RunOnce     []string      `yaml:"run_once"`     // on the first server only, when every build is done
	AfterSwitch []string      `yaml:"after_switch"` // on every server, when current has moved
	StepTimeout time.Duration `yaml:"step_timeout"`
	HealthCheck *HealthCheck  `yaml:"health_check"`
	Notify      Notify        `yaml:"notify"`
}

// Server is a machine reached over ssh, or this machine when Host is "local".
type Server struct {
	Host   string `yaml:"host"`
	User   string `yaml:"user"`
	Port   int    `yaml:"port"`
	SSHKey string `yaml:"ssh_key"`
}

// HealthCheck asks URL up to Retries times, spread over Timeout.
type HealthCheck struct {
	URL          string        `yaml:"url"`
	ExpectStatus int           `yaml:"expect_status"`
	ExpectBody   string        `yaml:"expect_body"`
	Timeout      time.Duration `yaml:"timeout"`
	Retries      int           `yaml:"retries"`
}

// Notify holds webhook addresses. ${NAME} is read from the environment.
type Notify struct {
	SlackWebhook    string `yaml:"slack_webhook"`
	DingTalkWebhook string `yaml:"dingtalk_webhook"`
	DingTalkSecret  string `yaml:"dingtalk_secret"`
}

// LoadConfig reads and checks a deploy.yaml.
func LoadConfig(file string) (*Config, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	c, err := ParseConfig(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return c, nil
}

// ParseConfig checks everything that can be checked without a server and
// reports all mistakes at once. Unknown keys are mistakes: a misspelt
// "health_chek" must not silently switch the health check off.
func ParseConfig(data []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("the file is empty")
		}
		return nil, err
	}
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if c.Project == "" {
		fail("project is missing")
	}
	if c.ReleasesKeep == 0 {
		c.ReleasesKeep = 5
	}
	if c.ReleasesKeep < 2 {
		fail("releases_keep must be at least 2, otherwise there is nothing to roll back to")
	}
	if len(c.Environments) == 0 {
		fail("environments is empty")
	}
	for _, name := range c.names() {
		if e := c.Environments[name]; e == nil {
			fail("%s: is empty", name)
		} else {
			e.check(func(format string, args ...any) { fail(name+": "+format, args...) })
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) names() []string {
	names := make([]string, 0, len(c.Environments))
	for n := range c.Environments {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Environment returns the named environment. The name may be left out when
// there is only one.
func (c *Config) Environment(name string) (string, *Environment, error) {
	names := c.names()
	if name == "" && len(names) == 1 {
		name = names[0]
	}
	if e := c.Environments[name]; e != nil {
		return name, e, nil
	}
	if name == "" {
		return "", nil, fmt.Errorf("choose an environment with --env: %s", strings.Join(names, ", "))
	}
	return "", nil, fmt.Errorf("no environment %q, there is: %s", name, strings.Join(names, ", "))
}

var branchName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/-]*$`)

func (e *Environment) check(fail func(string, ...any)) {
	if len(e.Servers) == 0 {
		fail("servers is empty")
	}
	seen := map[string]bool{}
	for _, s := range e.Servers {
		switch {
		case s.Host == "":
			fail("a server has no host")
		case strings.HasPrefix(s.Host, "-") || strings.ContainsAny(s.Host, " @/"):
			fail("host %q is not a host name", s.Host)
		case strings.HasPrefix(s.User, "-"):
			fail("user %q is not a user name", s.User)
		case seen[s.name()]:
			fail("server %s is listed twice", s.name())
		}
		seen[s.name()] = true
	}
	if !path.IsAbs(e.DeployPath) || path.Clean(e.DeployPath) != strings.TrimSuffix(e.DeployPath, "/") {
		fail("deploy_path must be an absolute path without \"..\", not %q", e.DeployPath)
	}
	e.DeployPath = path.Clean(e.DeployPath)
	if e.Repo == "" {
		fail("repo is missing")
	}
	if e.Branch == "" {
		e.Branch = "main"
	}
	if !branchName.MatchString(e.Branch) {
		fail("branch %q is not a branch name", e.Branch)
	}
	for i, p := range e.Shared {
		clean := path.Clean(p)
		if p == "" || clean == "." || path.IsAbs(p) || clean == ".." || strings.HasPrefix(clean, "../") {
			fail("shared path %q must be inside the project", p)
		}
		for _, q := range e.Shared[:i] {
			a, b := clean+"/", path.Clean(q)+"/"
			if strings.HasPrefix(a, b) || strings.HasPrefix(b, a) {
				fail("shared paths %q and %q overlap", q, p)
			}
		}
	}
	for _, s := range slices.Concat(e.BuildSteps, e.RunOnce, e.AfterSwitch) {
		if strings.TrimSpace(s) == "" {
			fail("there is an empty step")
		}
	}
	if e.StepTimeout == 0 {
		e.StepTimeout = 15 * time.Minute
	}
	if e.StepTimeout < time.Second {
		fail("step_timeout must be at least 1s")
	}
	if h := e.HealthCheck; h != nil {
		h.check(fail)
	}
}

func (h *HealthCheck) check(fail func(string, ...any)) {
	u, err := url.Parse(strings.ReplaceAll(h.URL, "{host}", "host"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		fail("health_check.url must be an http or https address")
	}
	if h.ExpectStatus == 0 {
		h.ExpectStatus = 200
	}
	if h.Timeout == 0 {
		h.Timeout = 30 * time.Second
	}
	if h.Retries == 0 {
		h.Retries = 5
	}
	if h.Retries < 0 || h.Timeout < time.Duration(max(h.Retries, 1))*100*time.Millisecond {
		fail("health_check.timeout must be at least 100ms per retry")
	}
}

// Warnings lists settings that are allowed but probably not intended.
func (c *Config) Warnings() []string {
	var out []string
	for _, name := range c.names() {
		e := c.Environments[name]
		if e.HealthCheck == nil {
			out = append(out, name+": no health_check, so a broken release is only noticed when a step fails")
		} else if len(e.Servers) > 1 && !strings.Contains(e.HealthCheck.URL, "{host}") {
			out = append(out, name+": health_check.url has no {host}, so one address is asked for all servers")
		}
		if _, err := e.Notify.expand(); err != nil {
			out = append(out, name+": "+err.Error())
		}
	}
	return out
}

var variable = regexp.MustCompile(`\$\{(\w+)\}`)

// expand fills in ${NAME}. A variable that is set but empty switches the
// webhook off; one that is not set is an error, because a deploy that cannot
// report should not start.
func (n Notify) expand() (Notify, error) {
	var errs []error
	for _, field := range []*string{&n.SlackWebhook, &n.DingTalkWebhook, &n.DingTalkSecret} {
		*field = variable.ReplaceAllStringFunc(*field, func(m string) string {
			name := variable.FindStringSubmatch(m)[1]
			v, ok := os.LookupEnv(name)
			if !ok {
				errs = append(errs, fmt.Errorf("notify: %s is not set", name))
			}
			return v
		})
	}
	return n, errors.Join(errs...)
}
