package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestSSHKeyAndSettingCommands(t *testing.T) {
	c := newCluster(t, noGPU)
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "id.pub")
	if err := os.WriteFile(file, ssh.MarshalAuthorizedKey(key), 0o600); err != nil {
		t.Fatal(err)
	}
	c.admin.succeeds(t, "", "ssh-key", "add", file, "--name", "laptop")
	listed := c.admin.succeeds(t, "", "ssh-key", "list")
	if !strings.Contains(listed.stdout, ssh.FingerprintSHA256(key)) || !strings.Contains(listed.stdout, "laptop") {
		t.Fatalf("ssh-key list = %v, want the key added", listed)
	}
	id := strings.Fields(strings.Split(listed.stdout, "\n")[1])[0]
	c.admin.succeeds(t, "", "ssh-key", "rm", id)
	if listed := c.admin.succeeds(t, "", "ssh-key", "list"); strings.Contains(listed.stdout, "laptop") {
		t.Errorf("ssh-key list = %v after rm", listed)
	}

	if got := c.admin.succeeds(t, "", "setting", "list"); !strings.Contains(got.stdout, "git-port       7422") {
		t.Errorf("setting list = %v, want the default git port", got)
	}
	port := freeAddr(t)
	port = port[strings.LastIndex(port, ":")+1:]
	c.admin.succeeds(t, "", "setting", "set", "--git-port", port)
	if got := c.admin.succeeds(t, "", "setting", "list"); !strings.Contains(got.stdout, "git-port       "+port) {
		t.Errorf("setting list = %v, want the port set, %s", got, port)
	}
}
