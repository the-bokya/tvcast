package main

// Roaming lock. With a weak infrastructure signal (below -70 dBm),
// NetworkManager's wpa_supplicant bgscan ("simple:30:-70:86400") scans all
// channels every ~30 s. A full scan takes the shared radio off the TV
// channel for up to several seconds, so video arrives late, the TV's small
// video buffer runs dry and the picture freezes (audio, buffered deeper,
// keeps playing). NetworkManager does not enable bgscan for a profile that
// is pinned to one BSSID, so for the cast we pin the current profile to the
// current access point, in memory only (`nmcli connection modify
// --temporary`; the file on disk is never written), and reconnect once.
//
// On exit we un-pin the profile but do not reconnect: the running link
// simply keeps its AP until its next natural reconnect, which avoids a
// second Wi-Fi drop. A crash leaves the uuid in ~/.config/tvcast/roam_state
// and the next run un-pins it first.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

func roamStateFile() string { return filepath.Join(filepath.Dir(tokenFile()), "roam_state") }

func nmcli(args ...string) (string, error) {
	out, err := exec.Command("nmcli", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func unpinProfile(uuid string) {
	if out, err := nmcli("connection", "modify", "--temporary", uuid, "802-11-wireless.bssid", ""); err != nil {
		logf("wifi: cannot un-pin profile %s: %v %s", uuid, err, out)
		return
	}
	os.Remove(roamStateFile())
	logf("wifi: roaming enabled again in the profile (takes effect at the next Wi-Fi reconnect)")
}

// cleanupRoaming un-pins a profile left pinned by a crashed run.
func cleanupRoaming() {
	b, err := os.ReadFile(roamStateFile())
	if err != nil {
		return
	}
	if uuid := strings.TrimSpace(string(b)); uuid != "" {
		logf("wifi: un-pinning profile left by an earlier run")
		unpinProfile(uuid)
	}
}

// lockRoaming pins the active Wi-Fi profile to its current AP and
// reconnects once. It returns the undo. It does nothing when Wi-Fi is not
// connected or the profile is already pinned by the user.
func (n *NM) lockRoaming() (undo func()) {
	cleanupRoaming()
	iface, _, dev := n.WifiInfo()
	if dev == "" || iface == "" {
		return func() {}
	}
	v, _ := n.prop(dev, "org.freedesktop.NetworkManager.Device.Wireless", "ActiveAccessPoint")
	ap, ok := v.(dbus.ObjectPath)
	if !ok || ap == "/" {
		return func() {}
	}
	bssid := n.str(ap, "org.freedesktop.NetworkManager.AccessPoint", "HwAddress")
	uuid, err := nmcli("-g", "GENERAL.CON-UUID", "device", "show", iface)
	if err != nil || uuid == "" || bssid == "" {
		logf("wifi: cannot read the active profile (%v); roaming scans stay on", err)
		return func() {}
	}
	if cur, _ := nmcli("-g", "802-11-wireless.bssid", "connection", "show", uuid); cur != "" {
		return func() {} // the user pinned it already: no bgscan, nothing to do
	}
	_ = os.MkdirAll(filepath.Dir(roamStateFile()), 0o700)
	if err := os.WriteFile(roamStateFile(), []byte(uuid), 0o600); err != nil {
		logf("wifi: cannot save state (%v); roaming scans stay on", err)
		return func() {}
	}
	if out, err := nmcli("connection", "modify", "--temporary", uuid, "802-11-wireless.bssid", bssid); err != nil {
		os.Remove(roamStateFile())
		logf("wifi: cannot pin profile: %v %s; roaming scans stay on", err, out)
		return func() {}
	}
	logf("wifi: pinning %s to access point %s to stop roaming scans (Wi-Fi reconnects once)", iface, bssid)
	t0 := time.Now()
	if out, err := nmcli("--wait", "30", "connection", "up", uuid, "ifname", iface); err != nil {
		logf("wifi: reconnect failed: %v %s; un-pinning", err, out)
		unpinProfile(uuid)
		nmcli("--wait", "30", "connection", "up", uuid, "ifname", iface)
		return func() {}
	}
	logf("wifi: reconnected in %.1f s; no roaming scans while casting", time.Since(t0).Seconds())
	return func() { unpinProfile(uuid) }
}
