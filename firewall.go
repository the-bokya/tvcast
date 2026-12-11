package main

// The TV opens TCP 7236 to us over the P2P link. A host firewall with an
// input policy of "drop" blocks that, and the cast hangs. `tvcast firewall`
// opens it: it inserts fwRule into every nftables input base chain whose
// policy is drop (live, takes effect now), and writes the same rule into
// /etc/nftables.conf (survives reboot). Both steps are idempotent: they
// look for fwComment first. Root is needed; without it the command
// re-runs itself through pkexec, which shows the desktop password dialog.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	fwRule    = `iifname "p2p-*" tcp dport 7236 accept comment "miracast rtsp"`
	fwComment = "miracast rtsp"
)

// nftConfPath is the persistent ruleset. Tests point it elsewhere.
func nftConfPath() string {
	if p := os.Getenv("TVCAST_NFT_CONF"); p != "" {
		return p
	}
	return "/etc/nftables.conf"
}

var errNoRTSP = errors.New("TV never opened TCP 7236")

// firewallCommand implements `tvcast firewall`.
func firewallCommand() error {
	if os.Geteuid() != 0 {
		return elevateFirewall()
	}
	if _, err := exec.LookPath("nft"); err != nil {
		return fmt.Errorf("nft not found: no nftables firewall to open")
	}
	chains, err := dropInputChains()
	if err != nil {
		return err
	}
	if len(chains) == 0 {
		logf("firewall: no nftables input chain drops traffic; nothing to do")
	}
	for _, c := range chains {
		has, err := chainHasRule(c)
		if err != nil {
			return err
		}
		id := c.Family + " " + c.Table + " " + c.Name
		if has {
			logf("firewall: %s already allows TCP 7236 on p2p-*", id)
			continue
		}
		// nft joins argv and re-parses it, so the rule goes in as one
		// string that keeps its quotes ("p2p-*" must stay a quoted glob).
		if out, err := exec.Command("nft", "insert", "rule", c.Family, c.Table, c.Name, fwRule).CombinedOutput(); err != nil {
			return fmt.Errorf("nft insert into %s: %v: %s", id, err, out)
		}
		logf("firewall: added to %s (live): %s", id, fwRule)
	}
	return persistRule(nftConfPath())
}

// elevateFirewall re-runs `tvcast firewall` as root through polkit.
func elevateFirewall() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe = strings.TrimSuffix(exe, " (deleted)") // binary rebuilt while running
	logf("firewall: asking for the admin password (pkexec) to allow the TV in on TCP 7236")
	cmd := exec.Command("pkexec", exe, "firewall")
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pkexec %s firewall: %w (run `sudo tvcast firewall` instead)", exe, err)
	}
	return nil
}

type nftChain struct {
	Family, Table, Name, Hook, Policy, Type string
}

// dropInputChains lists base chains on the input hook with policy drop,
// for the families that see IPv4 traffic.
func dropInputChains() ([]nftChain, error) {
	out, err := exec.Command("nft", "-j", "list", "chains").Output()
	if err != nil {
		return nil, fmt.Errorf("nft list chains: %w", err)
	}
	return parseDropInputChains(out)
}

func parseDropInputChains(js []byte) ([]nftChain, error) {
	var doc struct {
		Nftables []struct {
			Chain *nftChain `json:"chain"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(js, &doc); err != nil {
		return nil, fmt.Errorf("nft json: %w", err)
	}
	var res []nftChain
	for _, o := range doc.Nftables {
		c := o.Chain
		if c == nil || c.Hook != "input" || c.Policy != "drop" {
			continue
		}
		if c.Family == "inet" || c.Family == "ip" {
			res = append(res, *c)
		}
	}
	return res, nil
}

func chainHasRule(c nftChain) (bool, error) {
	out, err := exec.Command("nft", "-j", "list", "chain", c.Family, c.Table, c.Name).Output()
	if err != nil {
		return false, fmt.Errorf("nft list chain %s %s %s: %w", c.Family, c.Table, c.Name, err)
	}
	return jsonHasComment(out), nil
}

func jsonHasComment(js []byte) bool {
	var doc struct {
		Nftables []struct {
			Rule *struct {
				Comment string `json:"comment"`
			} `json:"rule"`
		} `json:"nftables"`
	}
	if json.Unmarshal(js, &doc) != nil {
		return false
	}
	for _, o := range doc.Nftables {
		if o.Rule != nil && o.Rule.Comment == fwComment {
			return true
		}
	}
	return false
}

var chainInputRe = regexp.MustCompile(`^\s*chain\s+input\s*\{`)

// insertRuleInConf returns conf with fwRule added to its `chain input`
// block: before the first reject line, else before the closing brace.
// It reports changed=false when the rule is already there or the chain
// does not drop by policy (then the rule is not needed).
func insertRuleInConf(conf string) (string, bool, error) {
	if strings.Contains(conf, `comment "`+fwComment+`"`) {
		return conf, false, nil
	}
	lines := strings.Split(conf, "\n")
	start := -1
	for i, l := range lines {
		if chainInputRe.MatchString(l) {
			start = i
			break
		}
	}
	if start < 0 {
		return conf, false, fmt.Errorf("no `chain input {` block found")
	}
	depth, at, indent, drops := 0, -1, "", false
	for i := start; i < len(lines); i++ {
		l := lines[i]
		t := strings.TrimSpace(l)
		if i > start && indent == "" && t != "" && !strings.HasPrefix(t, "}") {
			indent = l[:len(l)-len(strings.TrimLeft(l, " \t"))]
		}
		if strings.Contains(t, "policy drop") {
			drops = true
		}
		if i > start && depth == 1 && at < 0 && strings.Contains(t, "reject") && !strings.HasPrefix(t, "#") {
			at = i
		}
		depth += strings.Count(l, "{") - strings.Count(l, "}")
		if depth == 0 {
			if at < 0 {
				at = i
			}
			break
		}
	}
	if depth != 0 {
		return conf, false, fmt.Errorf("unbalanced braces in chain input")
	}
	if !drops {
		return conf, false, nil
	}
	if indent == "" {
		indent = "    "
	}
	out := append([]string{}, lines[:at]...)
	out = append(out, indent+fwRule)
	out = append(out, lines[at:]...)
	return strings.Join(out, "\n"), true, nil
}

// persistRule writes fwRule into the nftables config file after nft
// accepts the new file in check mode. The original is kept as .tvcast.bak.
func persistRule(path string) error {
	old, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		logf("firewall: %s does not exist; rule is live only (lost on reboot)", path)
		return nil
	}
	if err != nil {
		return err
	}
	conf, changed, err := insertRuleInConf(string(old))
	if err != nil {
		logf("firewall: cannot edit %s (%v); rule is live only", path, err)
		return nil
	}
	if !changed {
		logf("firewall: %s needs no change", path)
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tvcast-nft-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(conf); err != nil {
		return err
	}
	tmp.Close()
	if out, err := exec.Command("nft", "-c", "-f", tmp.Name()).CombinedOutput(); err != nil {
		return fmt.Errorf("edited %s fails `nft -c`, left unchanged: %v: %s", path, err, bytes.TrimSpace(out))
	}
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if _, err := os.Stat(path + ".tvcast.bak"); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(path+".tvcast.bak", old, st.Mode().Perm()); err != nil {
			return err
		}
	}
	if err := os.Chmod(tmp.Name(), st.Mode().Perm()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	logf("firewall: added to %s (persistent; backup at %s.tvcast.bak)", path, path)
	return nil
}
