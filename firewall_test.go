package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

const sampleConf = `#!/usr/bin/nft -f
destroy table inet filter
table inet filter {
  chain input {
    type filter hook input priority filter
    policy drop

    ct state {established, related} accept comment "allow tracked connections"
    iif lo accept comment "allow from loopback"
    pkttype host limit rate 5/second counter reject with icmpx type admin-prohibited
    counter
  }
  chain forward {
    type filter hook forward priority filter
    policy drop
  }
}
`

func TestInsertRuleInConf(t *testing.T) {
	out, changed, err := insertRuleInConf(sampleConf)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	want := "    iif lo accept comment \"allow from loopback\"\n    " + fwRule + "\n    pkttype host"
	if !strings.Contains(out, want) {
		t.Fatalf("rule not placed before reject with chain indent:\n%s", out)
	}
	if strings.Count(out, fwRule) != 1 || strings.Index(out, fwRule) > strings.Index(out, "chain forward") {
		t.Fatal("rule must appear once, inside chain input")
	}
	again, changed, _ := insertRuleInConf(out)
	if changed || again != out {
		t.Fatal("second insert must be a no-op")
	}
	// No reject line: insert before the closing brace of chain input.
	noRej := strings.Replace(sampleConf, "    pkttype host limit rate 5/second counter reject with icmpx type admin-prohibited\n", "", 1)
	out, _, _ = insertRuleInConf(noRej)
	if !strings.Contains(out, "    counter\n    "+fwRule+"\n  }\n  chain forward") {
		t.Fatalf("no-reject placement wrong:\n%s", out)
	}
	// Accepting input policy: nothing to do.
	if _, changed, _ := insertRuleInConf(strings.Replace(sampleConf, "    policy drop\n\n", "    policy accept\n\n", 1)); changed {
		t.Fatal("policy accept must not be edited")
	}
}

func TestParseNftJSON(t *testing.T) {
	js := `{"nftables":[{"metainfo":{"version":"1.1"}},
	{"chain":{"family":"inet","table":"filter","name":"input","handle":1,"type":"filter","hook":"input","prio":0,"policy":"drop"}},
	{"chain":{"family":"inet","table":"filter","name":"forward","handle":2,"type":"filter","hook":"forward","prio":0,"policy":"drop"}},
	{"chain":{"family":"ip","table":"nat","name":"PREROUTING","handle":3,"type":"nat","hook":"prerouting","prio":-100,"policy":"accept"}},
	{"chain":{"family":"ip6","table":"f6","name":"in","handle":4,"type":"filter","hook":"input","prio":0,"policy":"drop"}},
	{"chain":{"family":"inet","table":"filter","name":"user_chain","handle":5}}]}`
	cs, err := parseDropInputChains([]byte(js))
	if err != nil || len(cs) != 1 || cs[0].Family != "inet" || cs[0].Name != "input" {
		t.Fatalf("got %+v %v", cs, err)
	}
	if !jsonHasComment([]byte(`{"nftables":[{"rule":{"family":"inet","comment":"miracast rtsp"}}]}`)) ||
		jsonHasComment([]byte(`{"nftables":[{"rule":{"comment":"other"}}]}`)) {
		t.Fatal("comment detection wrong")
	}
}

// TestFirewallNetns runs `tvcast firewall` for real, as root of a rootless
// user+net namespace, against this host's nftables.conf copied to a temp dir.
func TestFirewallNetns(t *testing.T) {
	if _, err := exec.LookPath("nft"); err != nil {
		t.Skip("no nft")
	}
	src := "/etc/nftables.conf"
	b, err := os.ReadFile(src)
	if err != nil {
		t.Skip("no " + src)
	}
	// Strip any existing copy of the rule so the insert path really runs.
	var keep []string
	for _, l := range strings.Split(string(b), "\n") {
		if !strings.Contains(l, `comment "`+fwComment+`"`) {
			keep = append(keep, l)
		}
	}
	conf := t.TempDir() + "/nftables.conf"
	os.WriteFile(conf, []byte(strings.Join(keep, "\n")), 0o644)
	bin := t.TempDir() + "/tvcast"
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	script := `set -e
nft -f "$CONF"
"$BIN" firewall
"$BIN" firewall
echo "== live"; nft list chain inet filter input | grep -c 'miracast rtsp'
nft list chain inet filter input | grep -m1 -A1 'policy drop'
nft list chain inet filter input | grep 'miracast rtsp'
echo "== conf"; grep -c 'miracast rtsp' "$CONF"
nft -c -f "$CONF" && echo conf-ok
ls "$CONF.tvcast.bak"`
	cmd := exec.Command("unshare", "-rn", "sh", "-c", script)
	cmd.Env = append(os.Environ(), "CONF="+conf, "BIN="+bin, "TVCAST_NFT_CONF="+conf)
	out, err := cmd.CombinedOutput()
	t.Logf("\n%s", out)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, "== live\n1\n") || !strings.Contains(s, "== conf\n1\n") || !strings.Contains(s, "conf-ok") {
		t.Fatal("rule must be present exactly once live and once in the conf, and the conf must stay valid")
	}
	if !strings.Contains(s, `iifname "p2p-*" tcp dport 7236 accept comment "miracast rtsp"`) {
		t.Fatal("live rule text differs from fwRule")
	}
}
