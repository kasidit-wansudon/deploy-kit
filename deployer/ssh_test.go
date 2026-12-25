package deployer

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestRealSSH deploys through a real OpenSSH server that runs as the current
// user on a free port of this machine.
func TestRealSSH(t *testing.T) {
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		if sshd = "/usr/sbin/sshd"; !exists(sshd) {
			t.Skip("needs sshd")
		}
	}
	f := newFarm(t, "local")
	key := func(name string) {
		out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", filepath.Join(f.root, name)).CombinedOutput()
		if err != nil {
			t.Fatalf("ssh-keygen: %v: %s", err, out)
		}
	}
	key("host_key")
	key("user_key")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	f.must(err)
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	f.write("authorized_keys", f.read("user_key.pub")+"\n")
	f.write("known_hosts", fmt.Sprintf("[127.0.0.1]:%d %s\n", port, f.read("host_key.pub")))
	f.write("sshd_config", fmt.Sprintf(`ListenAddress 127.0.0.1:%d
HostKey %[2]s/host_key
AuthorizedKeysFile %[2]s/authorized_keys
PidFile none
StrictModes no
UsePAM no
PasswordAuthentication no
`, port, f.root))
	server := exec.Command(sshd, "-D", "-e", "-f", filepath.Join(f.root, "sshd_config"))
	f.must(server.Start())
	t.Cleanup(func() { _ = server.Process.Kill(); _ = server.Wait() })
	waitFor(t, func() bool {
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			c.Close()
		}
		return err == nil
	})

	f.env.DeployPath = filepath.Join(f.root, "hosts", "it's a")
	f.env.Servers = []Server{{Host: "127.0.0.1", Port: port, SSHKey: filepath.Join(f.root, "user_key")}}
	f.env.HealthCheck.URL = f.web.URL + "/it's%20a"
	f.env.BuildSteps = []string{`echo "it's $RELEASE" >built`}
	known := filepath.Join(f.root, "known_hosts")
	deployer := func() *Deployer {
		d := f.deployer()
		d.hosts[0].ssh = []string{"ssh", "-F", "/dev/null", "-o", "UserKnownHostsFile=" + known}
		return d
	}
	f.commit(nil)
	f.must(deployer().Run(context.Background(), "", true))
	f.wantLive("it's a", "20260411_100000")
	if got := f.read("hosts/it's a/current/built"); got != "it's 20260411_100000" {
		t.Errorf("built = %q", got)
	}
	f.noLocks()

	t.Run("killed client gives the lock back", func(t *testing.T) {
		lost := make(chan error, 1)
		release, err := deployer().hosts[0].lock(context.Background(), f.env.DeployPath, "me", func(err error) { lost <- err })
		f.must(err)
		defer release()
		out, err := exec.Command("pgrep", "-f", known+".*deploy.lock").Output()
		if err != nil {
			t.Fatal("cannot find the ssh client")
		}
		var pid int
		_, err = fmt.Sscan(string(out), &pid)
		f.must(err)
		f.must(syscall.Kill(pid, syscall.SIGKILL))
		select {
		case <-lost:
		case <-time.After(5 * time.Second):
			t.Error("nobody noticed")
		}
		waitFor(t, func() bool { return !exists(filepath.Join(f.env.DeployPath, "deploy.lock")) })
	})

	t.Run("unknown host key is refused", func(t *testing.T) {
		f.write("known_hosts", "")
		_, err := deployer().State(context.Background())
		wantError(t, err, "ssh failed", "Host key verification failed")
	})
}

func exists(file string) bool {
	_, err := os.Stat(file)
	return err == nil
}
