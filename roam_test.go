package main

import (
	"os"
	"testing"
)

// TestRoamLock pins the real Wi-Fi profile and undoes it. It reconnects
// Wi-Fi once. Run: TVCAST_WIFI=1 go test -v -run RoamLock
func TestRoamLock(t *testing.T) {
	if os.Getenv("TVCAST_WIFI") == "" {
		t.Skip("set TVCAST_WIFI=1 (reconnects Wi-Fi once)")
	}
	n, err := NewNM()
	if err != nil {
		t.Fatal(err)
	}
	iface, _, _ := n.WifiInfo()
	uuid, _ := nmcli("-g", "GENERAL.CON-UUID", "device", "show", iface)
	undo := n.lockRoaming()
	pinned, _ := nmcli("-g", "802-11-wireless.bssid", "connection", "show", uuid)
	active, _ := nmcli("-g", "GENERAL.STATE", "device", "show", iface)
	_, stateErr := os.Stat(roamStateFile())
	t.Logf("pinned=%q state=%q stateFile=%v", pinned, active, stateErr == nil)
	if pinned == "" || stateErr != nil || active != "100 (connected)" {
		t.Error("lock did not pin, save state, and stay connected")
	}
	undo()
	pinned, _ = nmcli("-g", "802-11-wireless.bssid", "connection", "show", uuid)
	_, stateErr = os.Stat(roamStateFile())
	if pinned != "" || stateErr == nil {
		t.Errorf("undo left pinned=%q stateFile=%v", pinned, stateErr == nil)
	}
	// Crash path: a stale state file must un-pin on the next start.
	nmcli("connection", "modify", "--temporary", uuid, "802-11-wireless.bssid", "02:00:00:00:00:01")
	os.WriteFile(roamStateFile(), []byte(uuid), 0o600)
	cleanupRoaming()
	if p, _ := nmcli("-g", "802-11-wireless.bssid", "connection", "show", uuid); p != "" {
		t.Errorf("crash cleanup left pinned=%q", p)
	}
}
