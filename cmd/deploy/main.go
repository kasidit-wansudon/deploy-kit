// Command deploy puts a git branch live on servers and takes it back when it
// is not healthy.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/kasidit-wansudon/deploy-kit/deployer"
)

const usage = `deploy puts a git branch live on servers.

  deploy run              fetch, build, switch, check; go back if it is not healthy
  deploy rollback         make an earlier release live (--to RELEASE)
  deploy releases         list the releases on every server
  deploy status           show what is live
  deploy config validate  check deploy.yaml without connecting

Flags:
  --env NAME                  environment, may be left out if there is only one
  --config FILE               default deploy.yaml
  --to RELEASE                rollback: this release instead of the previous one
  --commit ID                 run: this commit of the branch, not the newest one
  --rollback-on-fail=false    run: leave a failed release live to look at it

DEPLOY_SSH_COMMAND replaces "ssh", for example "ssh -F ./ssh_config".
Exit status: 0 done, 1 failed, 2 wrong usage.
`

func main() {
	ctx, cancel := context.WithCancelCause(context.Background())
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-signals
		signal.Stop(signals) // a second Ctrl-C ends the program at once
		cancel(errors.New("interrupted"))
	}()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var words []string
	for len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		words, args = append(words, args[0]), args[1:]
	}
	command := strings.Join(words, " ")
	fs := flag.NewFlagSet("deploy", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	file := fs.String("config", "deploy.yaml", "")
	env := fs.String("env", "", "")
	commit, to, rollback := new(string), new(string), new(bool)
	switch command {
	case "run":
		commit = fs.String("commit", "", "")
		rollback = fs.Bool("rollback-on-fail", true, "")
	case "rollback":
		to = fs.String("to", "", "")
	case "releases", "status", "config validate":
	default:
		if err := fs.Parse(args); command == "" && errors.Is(err, flag.ErrHelp) || command == "help" {
			fmt.Fprint(stdout, usage)
			return 0
		}
		if command != "" {
			fmt.Fprintf(stderr, "unknown command %q\n\n", command)
		}
		fmt.Fprint(stderr, usage)
		return 2
	}
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if err == nil && fs.NArg() > 0 {
		err = fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if err != nil {
		fmt.Fprintf(stderr, "%v\n\n%s", err, usage)
		return 2
	}

	config, err := deployer.LoadConfig(*file)
	if err == nil {
		err = execute(ctx, command, config, *env, *commit, *to, *rollback, stdout)
	}
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return 0
}

func execute(ctx context.Context, command string, c *deployer.Config, env, commit, to string, rollback bool, out io.Writer) error {
	if command == "config validate" {
		for _, w := range c.Warnings() {
			fmt.Fprintln(out, "warning:", w)
		}
		fmt.Fprintln(out, "the configuration is valid")
		return nil
	}
	d, err := deployer.New(c, env, out, strings.Fields(os.Getenv("DEPLOY_SSH_COMMAND")))
	if err != nil {
		return err
	}
	switch command {
	case "run":
		return d.Run(ctx, commit, rollback)
	case "rollback":
		return d.Rollback(ctx, to)
	}
	states, err := d.State(ctx)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SERVER\tRELEASE\tCOMMIT\tSTATE")
	for _, s := range states {
		if command == "status" && s.Live() == nil {
			state := "nothing is live"
			if s.Target != "" {
				state = "live: " + s.Target
			}
			fmt.Fprintf(w, "%s\t-\t-\t%s\n", s.Server, state)
		}
		for _, r := range s.Releases {
			if command == "status" && !r.Live {
				continue
			}
			state := "healthy"
			if !r.OK {
				state = "failed"
			}
			if r.Live {
				state = "live, " + state
			}
			fmt.Fprintf(w, "%s\t%s\t%.10s\t%s\n", s.Server, r.Name, r.Revision, state)
		}
	}
	return w.Flush()
}
