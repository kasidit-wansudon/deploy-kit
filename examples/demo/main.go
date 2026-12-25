// Command demo deploys a tiny web page three times on this machine: two good
// versions and a broken one. It needs git and nothing else, and removes what
// it made.
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kasidit-wansudon/deploy-kit/deployer"
)

const config = `
project: hello
environments:
  demo:
    servers: [{ host: local }]
    deploy_path: %[1]s/www
    repo: %[1]s/repo
    build_steps:
      - test -f index.html
      - echo "<!-- $RELEASE -->" >> index.html
    health_check: { url: "%[2]s", timeout: 2s, retries: 4 }
`

func main() {
	dir, err := os.MkdirTemp("", "deploy-kit-demo")
	check(err)
	defer os.RemoveAll(dir)

	// The web server reads through the current link, like nginx would.
	page := filepath.Join(dir, "www", "current", "index.html")
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		data, err := os.ReadFile(page)
		if err != nil || strings.Contains(string(data), "Fatal error") {
			w.WriteHeader(http.StatusInternalServerError)
		}
		w.Write(data)
	}))
	defer web.Close()

	repo := filepath.Join(dir, "repo")
	git("init", "-q", "-b", "main", repo)
	c, err := deployer.ParseConfig(fmt.Appendf(nil, config, dir, web.URL))
	check(err)
	d, err := deployer.New(c, "demo", os.Stdout, nil)
	check(err)

	for _, content := range []string{"Hello", "Hello again", "Fatal error"} {
		fmt.Printf("\n--- commit %q and deploy\n", content)
		check(os.WriteFile(filepath.Join(repo, "index.html"), []byte(content+"\n"), 0o644))
		git("-C", repo, "add", ".")
		git("-C", repo, "-c", "user.name=demo", "-c", "user.email=demo@example.com", "commit", "-q", "-m", content)
		if err := d.Run(context.Background(), "", true); err != nil {
			fmt.Println("error:", err)
		}
		show(web.URL)
		time.Sleep(time.Second)
	}
	fmt.Println("\n--- roll back by hand")
	check(d.Rollback(context.Background(), ""))
	show(web.URL)
}

func show(address string) {
	res, err := http.Get(address)
	check(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	check(err)
	fmt.Printf("visitors see: %s", strings.ReplaceAll(string(body), "\n<", " <"))
}

func git(args ...string) {
	out, err := exec.Command("git", args...).CombinedOutput()
	if err != nil {
		log.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
