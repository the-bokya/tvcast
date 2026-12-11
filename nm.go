package main

// Wi-Fi Direct (P2P) through NetworkManager over D-Bus. NM owns
// wpa_supplicant, and polkit lets the active desktop user drive it, so no
// root is needed. Flow: StartFind -> wait for the TV peer -> AddAndActivate
// a volatile wifi-p2p connection with our WFD IEs -> wait for an IPv4 lease.

import (
	"fmt"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	nmDest      = "org.freedesktop.NetworkManager"
	nmPath      = "/org/freedesktop/NetworkManager"
	nmDev       = "org.freedesktop.NetworkManager.Device"
	nmP2P       = "org.freedesktop.NetworkManager.Device.WifiP2P"
	nmPeer      = "org.freedesktop.NetworkManager.WifiP2PPeer"
	nmActive    = "org.freedesktop.NetworkManager.Connection.Active"
	devTypeP2P  = 30
	devTypeWifi = 2
)

// wfdSourceIEs is the WFD Device Information subelement we advertise:
// id 0, len 6, dev-info 0x0010 (type=source, session available),
// RTSP control port 7236, max throughput 50 Mbit/s.
var wfdSourceIEs = []byte{0x00, 0x00, 0x06, 0x00, 0x10, 0x1c, 0x44, 0x00, 0x32}

type NM struct {
	conn *dbus.Conn
	p2p  dbus.ObjectPath
}

type Link struct {
	Active dbus.ObjectPath
	Iface  string
	Local  string // our IPv4 on the P2P group
}

func NewNM() (*NM, error) {
	// A private connection: bind-activation=dbus-client ties the P2P link
	// to this connection, so NM drops the link even if we crash.
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return nil, err
	}
	n := &NM{conn: conn}
	var devs []dbus.ObjectPath
	if err := conn.Object(nmDest, nmPath).Call(nmDest+".GetDevices", 0).Store(&devs); err != nil {
		return nil, fmt.Errorf("NetworkManager: %w", err)
	}
	for _, d := range devs {
		if t, _ := n.prop(d, nmDev, "DeviceType"); t != nil && t.(uint32) == devTypeP2P {
			n.p2p = d
		}
	}
	if n.p2p == "" {
		return nil, fmt.Errorf("NetworkManager has no Wi-Fi P2P device (is wpa_supplicant running?)")
	}
	return n, nil
}

func (n *NM) prop(path dbus.ObjectPath, iface, name string) (any, error) {
	v, err := n.conn.Object(nmDest, path).GetProperty(iface + "." + name)
	if err != nil {
		return nil, err
	}
	return v.Value(), nil
}

func (n *NM) str(path dbus.ObjectPath, iface, name string) string {
	v, _ := n.prop(path, iface, name)
	s, _ := v.(string)
	return s
}

// DropStale deactivates any P2P link that is up now (for example one left
// by GNOME Network Displays), because the radio supports only one group.
func (n *NM) DropStale() {
	v, _ := n.prop(n.p2p, nmDev, "ActiveConnection")
	if ac, ok := v.(dbus.ObjectPath); ok && ac != "/" {
		logf("dropping existing P2P connection %s", ac)
		n.conn.Object(nmDest, nmPath).Call(nmDest+".DeactivateConnection", 0, ac)
		time.Sleep(2 * time.Second)
	}
}

// isWFDSink reports whether WFD subelements (id u8, len u16, body) carry a
// Device Information subelement (id 0) whose device type is a sink:
// bits 1:0 = 01 primary sink, 10 secondary sink, 11 dual-role.
func isWFDSink(ies []byte) bool {
	for len(ies) >= 3 {
		id, n := ies[0], int(ies[1])<<8|int(ies[2])
		if len(ies) < 3+n {
			return false
		}
		if id == 0 && n >= 2 {
			return ies[4]&0x03 != 0
		}
		ies = ies[3+n:]
	}
	return false
}

// FindPeer scans until a peer matches want (P2P MAC or name substring).
// An empty want picks the first Miracast sink in range.
func (n *NM) FindPeer(want string, stop <-chan struct{}) (dbus.ObjectPath, string, error) {
	want = strings.ToLower(want)
	hinted := false
	for {
		n.conn.Object(nmDest, n.p2p).Call(nmP2P+".StartFind", 0, map[string]dbus.Variant{
			"timeout": dbus.MakeVariant(int32(30))})
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			v, _ := n.prop(n.p2p, nmP2P, "Peers")
			peers, _ := v.([]dbus.ObjectPath)
			for _, p := range peers {
				mac := strings.ToLower(n.str(p, nmPeer, "HwAddress"))
				name := n.str(p, nmPeer, "Name")
				match := mac == want || (want != "" && strings.Contains(strings.ToLower(name), want))
				if want == "" { // auto: first peer that says it is a WFD sink
					ies, _ := n.prop(p, nmPeer, "WfdIEs")
					b, _ := ies.([]byte)
					match = isWFDSink(b)
				}
				if match {
					n.conn.Object(nmDest, n.p2p).Call(nmP2P+".StopFind", 0)
					return p, fmt.Sprintf("%s (%s)", name, mac), nil
				}
			}
			select {
			case <-stop:
				n.conn.Object(nmDest, n.p2p).Call(nmP2P+".StopFind", 0)
				return "", "", errStopped
			case <-time.After(500 * time.Millisecond):
			}
			if !hinted && time.Until(deadline) < 22*time.Second {
				logf("TV not visible yet. Open the Screen Share app on the TV.")
				hinted = true
			}
		}
	}
}

// Connect activates a volatile wifi-p2p connection to the peer and waits
// for IPv4. The TV is usually the group owner and runs DHCP.
func (n *NM) Connect(peer dbus.ObjectPath, timeout time.Duration) (*Link, error) {
	mac := n.str(peer, nmPeer, "HwAddress")
	settings := map[string]map[string]dbus.Variant{
		"connection": {
			"id":          dbus.MakeVariant("tvcast " + mac),
			"type":        dbus.MakeVariant("wifi-p2p"),
			"autoconnect": dbus.MakeVariant(false),
		},
		"wifi-p2p": {
			"peer":    dbus.MakeVariant(mac),
			"wfd-ies": dbus.MakeVariant(wfdSourceIEs),
		},
		"ipv4": {"method": dbus.MakeVariant("auto")},
		"ipv6": {"method": dbus.MakeVariant("disabled")},
	}
	opts := map[string]dbus.Variant{
		"persist":         dbus.MakeVariant("volatile"),
		"bind-activation": dbus.MakeVariant("dbus-client"),
	}
	var conPath, active dbus.ObjectPath
	var result map[string]dbus.Variant
	err := n.conn.Object(nmDest, nmPath).Call(nmDest+".AddAndActivateConnection2", 0,
		settings, n.p2p, peer, opts).Store(&conPath, &active, &result)
	if err != nil {
		return nil, fmt.Errorf("activate P2P: %w", err)
	}
	link := &Link{Active: active}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		v, err := n.prop(active, nmActive, "State")
		if err != nil { // object gone = activation failed
			return nil, fmt.Errorf("P2P activation failed (TV rejected or timed out)")
		}
		switch v.(uint32) {
		case 2: // ACTIVATED
			if ip4, _ := n.prop(active, nmActive, "Ip4Config"); ip4 != nil && ip4.(dbus.ObjectPath) != "/" {
				ad, _ := n.prop(ip4.(dbus.ObjectPath), "org.freedesktop.NetworkManager.IP4Config", "AddressData")
				if list, ok := ad.([]map[string]dbus.Variant); ok && len(list) > 0 {
					link.Local = list[0]["address"].Value().(string)
				}
			}
			if dv, _ := n.prop(active, nmActive, "Devices"); dv != nil {
				if ds := dv.([]dbus.ObjectPath); len(ds) > 0 {
					link.Iface = n.str(ds[0], nmDev, "IpInterface")
				}
			}
			if link.Local != "" {
				return link, nil
			}
		case 3, 4: // DEACTIVATING, DEACTIVATED
			return nil, fmt.Errorf("P2P link went down during setup")
		}
		time.Sleep(300 * time.Millisecond)
	}
	n.Disconnect(link)
	return nil, fmt.Errorf("P2P activation timed out after %s", timeout)
}

func (n *NM) Up(l *Link) bool {
	v, err := n.prop(l.Active, nmActive, "State")
	return err == nil && v.(uint32) == 2
}

func (n *NM) Disconnect(l *Link) {
	if l != nil && l.Active != "" {
		n.conn.Object(nmDest, nmPath).Call(nmDest+".DeactivateConnection", 0, l.Active)
	}
}

// WifiChannel returns "<iface> <MHz>" for the infrastructure link and the
// P2P group so we can warn about multi-channel time sharing.
func (n *NM) WifiInfo() (infraIface string, infraConn dbus.ObjectPath, infraDev dbus.ObjectPath) {
	var devs []dbus.ObjectPath
	n.conn.Object(nmDest, nmPath).Call(nmDest+".GetDevices", 0).Store(&devs)
	for _, d := range devs {
		if t, _ := n.prop(d, nmDev, "DeviceType"); t != nil && t.(uint32) == devTypeWifi {
			ac, _ := n.prop(d, nmDev, "ActiveConnection")
			if p, ok := ac.(dbus.ObjectPath); ok && p != "/" {
				c, _ := n.prop(p, nmActive, "Connection")
				return n.str(d, nmDev, "Interface"), c.(dbus.ObjectPath), d
			}
			return n.str(d, nmDev, "Interface"), "", d
		}
	}
	return "", "", ""
}

// Solo disconnects the infrastructure Wi-Fi so the radio stays on the P2P
// channel full time. The returned func reconnects it.
func (n *NM) Solo() func() {
	iface, con, dev := n.WifiInfo()
	if con == "" {
		return func() {}
	}
	logf("solo: disconnecting %s for the cast (no internet on Wi-Fi until exit)", iface)
	n.conn.Object(nmDest, dev).Call(nmDev+".Disconnect", 0)
	return func() {
		logf("solo: reconnecting %s", iface)
		n.conn.Object(nmDest, nmPath).Call(nmDest+".ActivateConnection", 0, con, dev, dbus.ObjectPath("/"))
	}
}
