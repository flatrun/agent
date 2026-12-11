package firewall

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestFirewallSyntaxInIsolatedNamespace(t *testing.T) {
	if os.Getenv("FLATRUN_FIREWALL_SYNTAX_TEST") != "1" {
		t.Skip("requires an isolated user/network namespace and nft")
	}
	for _, cfg := range []*Config{
		{Enabled: true, DefaultInbound: PolicyDeny, DefaultOutbound: PolicyAllow},
		{Enabled: true, DefaultInbound: PolicyAllow, DefaultOutbound: PolicyDeny},
		{Enabled: true, DefaultInbound: PolicyDeny, Rules: []Rule{{Direction: DirInbound, Action: PolicyAllow, Protocol: "tcp", Port: 80, CIDR: "2001:db8::/32"}}},
	} {
		file := filepath.Join(t.TempDir(), "policy.nft")
		if err := os.WriteFile(file, []byte(renderNftables(cfg, sshSession{})), 0600); err != nil {
			t.Fatal(err)
		}
		output, err := exec.Command("unshare", "-Urn", "/usr/sbin/nft", "--check", "--file", file).CombinedOutput()
		if err != nil {
			t.Fatalf("isolated syntax check: %v %s", err, output)
		}
	}
}
