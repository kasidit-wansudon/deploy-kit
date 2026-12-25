package deployer

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// name is how the server is called in output.
func (s Server) name() string {
	if s.Port != 0 {
		return s.Host + ":" + strconv.Itoa(s.Port)
	}
	return s.Host
}

// host runs shell scripts on a server with the ssh program of this machine, so
// ~/.ssh/config, known_hosts, agents and jump hosts work as usual.
type host struct {
	Server
	ssh []string // the ssh program and leading arguments
	out io.Writer
}

// command prepares script with args as $1, $2, ... Arguments are never pasted
// into the script.
func (h *host) command(ctx context.Context, script string, args ...string) *exec.Cmd {
	argv := append([]string{"sh", "-c", script, "deploy"}, args...)
	if h.Host != "local" {
		for i := range argv {
			argv[i] = quote(argv[i])
		}
		remote := strings.Join(argv, " ")
		argv = append([]string{}, h.ssh...)
		argv = append(argv, "-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10",
			"-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=3")
		if h.Port != 0 {
			argv = append(argv, "-p", strconv.Itoa(h.Port))
		}
		if h.User != "" {
			argv = append(argv, "-l", h.User)
		}
		if h.SSHKey != "" {
			argv = append(argv, "-i", h.SSHKey, "-o", "IdentitiesOnly=yes")
		}
		argv = append(argv, "--", h.Host, remote)
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	// Its own process group: Ctrl-C reaches this program only, which then
	// decides what to stop and still needs ssh to roll back.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// read runs a script of this package and returns what it printed.
func (h *host) read(ctx context.Context, script string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := h.command(ctx, script, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", h.explain(ctx, err, stderr.String())
	}
	return strings.TrimSpace(stdout.String()), nil
}

// stream runs a step of the user and shows its output while it runs.
func (h *host) stream(ctx context.Context, script string, args ...string) error {
	w := &lineWriter{prefix: "[" + h.name() + "] ", out: h.out}
	defer w.flush()
	cmd := h.command(ctx, script, args...)
	cmd.Stdout, cmd.Stderr = w, w
	return h.explain(ctx, cmd.Run(), "")
}

func (h *host) explain(ctx context.Context, err error, stderr string) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 255 && h.Host != "local" {
		err = errors.New("ssh failed or lost the connection")
	}
	if stderr = strings.TrimSpace(stderr); stderr != "" {
		return fmt.Errorf("%w: %s", err, stderr)
	}
	return err
}

// lock takes the deploy lock and keeps it until release is called. The lock
// lives as long as the connection: if this program is killed or the network
// goes away, the shell on the server reaches the end of its input and removes
// it. lost is called when that happens before release.
func (h *host) lock(ctx context.Context, deployPath, owner string, lost func(error)) (release func(), err error) {
	hold, stop := context.WithCancel(context.WithoutCancel(ctx))
	cmd := h.command(hold, lockScript, deployPath, owner)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		stop()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stop()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		stop()
		return nil, err
	}
	undo := context.AfterFunc(ctx, stop) // Ctrl-C while still waiting for the lock
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	if undo(); line != "locked\n" {
		err := cmd.Wait()
		stop()
		if err == nil {
			err = errors.New("the server gave no lock")
		}
		return nil, h.explain(ctx, err, stderr.String())
	}
	var released sync.Once
	closing := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cmd.Wait()
		select {
		case <-closing:
		default:
			lost(fmt.Errorf("%s: lost the connection that holds the deploy lock", h.name()))
		}
	}()
	return func() {
		released.Do(func() {
			close(closing)
			_ = stdin.Close()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
			}
			stop()
			<-done
		})
	}, nil
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// syncWriter lets several servers write to one output.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// lineWriter passes on whole lines with a prefix, so that the output of
// parallel servers does not mix inside a line.
type lineWriter struct {
	prefix string
	out    io.Writer
	buf    []byte
}

func (l *lineWriter) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		fmt.Fprintf(l.out, "%s%s\n", l.prefix, l.buf[:i])
		l.buf = l.buf[i+1:]
	}
}

func (l *lineWriter) flush() {
	if len(l.buf) > 0 {
		fmt.Fprintf(l.out, "%s%s\n", l.prefix, l.buf)
		l.buf = nil
	}
}
