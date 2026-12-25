package deployer

import (
	"strings"
	"testing"
	"time"
)

const minimal = `
project: shop
environments:
  production:
    servers: [{host: web1}]
    deploy_path: /var/www/shop/
    repo: git@example.com:shop.git
`

func TestDefaults(t *testing.T) {
	c, err := ParseConfig([]byte(minimal + "    health_check: {url: 'https://shop.example.com/health'}\n"))
	if err != nil {
		t.Fatal(err)
	}
	_, e, err := c.Environment("")
	if err != nil {
		t.Fatal(err)
	}
	h := e.HealthCheck
	if c.ReleasesKeep != 5 || e.Branch != "main" || e.DeployPath != "/var/www/shop" || e.StepTimeout != 15*time.Minute ||
		h.ExpectStatus != 200 || h.Timeout != 30*time.Second || h.Retries != 5 {
		t.Errorf("%+v %+v %+v", c, e, h)
	}
}

func TestMistakes(t *testing.T) {
	for _, tc := range []struct{ change, to, want string }{
		{"project: shop", "", "project is missing"},
		{"project: shop", "project: shop\nreleases_keep: 1", "at least 2"},
		{"repo:", "health_chek: {}\n    repo:", "health_chek not found"},
		{"host: web1", "host: -oProxyCommand=id", "not a host name"},
		{"host: web1", "host: root@web1", "not a host name"},
		{"{host: web1}", "{host: web1}, {host: web1}", "listed twice"},
		{"/var/www/shop/", "/var/www/../..", "absolute path"},
		{"/var/www/shop/", "www", "absolute path"},
		{"repo:", "branch: --upload-pack=id\n    repo:", "not a branch name"},
		{"repo:", "shared: [../other]\n    repo:", "inside the project"},
		{"repo:", "shared: [/etc]\n    repo:", "inside the project"},
		{"repo:", "shared: [storage/, storage/logs]\n    repo:", "overlap"},
		{"repo:", "build_steps: ['']\n    repo:", "empty step"},
		{"repo:", "step_timeout: 10\n    repo:", "cannot unmarshal"},
		{"repo:", "health_check: {url: shop.example.com}\n    repo:", "http or https"},
		{"repo:", "health_check: {url: 'http://x', timeout: 30ns}\n    repo:", "at least 100ms"},
	} {
		data := strings.Replace(minimal, tc.change, tc.to, 1)
		if _, err := ParseConfig([]byte(data)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: got %v, want %q", tc.to, err, tc.want)
		}
	}
	if _, err := ParseConfig([]byte("project: ''\nenvironments: {a: , b: {}}")); err == nil ||
		strings.Count(err.Error(), "\n") < 4 {
		t.Errorf("all mistakes should be listed at once, got: %v", err)
	}
	if _, err := ParseConfig(nil); err == nil {
		t.Error("an empty file is not a configuration")
	}
}

func TestEnvironmentMustBeChosen(t *testing.T) {
	c := &Config{Environments: map[string]*Environment{"staging": {}, "production": {}}}
	for _, name := range []string{"", "prod"} {
		if _, _, err := c.Environment(name); err == nil || !strings.Contains(err.Error(), "production, staging") {
			t.Errorf("%q: %v", name, err)
		}
	}
}

func TestExampleFiles(t *testing.T) {
	for _, name := range []string{"laravel", "nodejs", "go"} {
		c, err := LoadConfig("../examples/" + name + ".yaml")
		if err != nil {
			t.Error(err)
			continue
		}
		for _, w := range c.Warnings() {
			if !strings.Contains(w, "is not set") {
				t.Errorf("%s: %s", name, w)
			}
		}
	}
}
