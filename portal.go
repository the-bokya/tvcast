package main

// Screen capture through xdg-desktop-portal ScreenCast (works on KDE and
// GNOME Wayland). The portal returns a PipeWire remote fd and a node id,
// which pipewiresrc consumes. With persist_mode=2 the portal hands back a
// restore token; we store it so the "choose a screen" dialog shows once.

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	portalDest = "org.freedesktop.portal.Desktop"
	portalPath = "/org/freedesktop/portal/desktop"
	portalSC   = "org.freedesktop.portal.ScreenCast"
)

type Capture struct {
	conn    *dbus.Conn
	session dbus.ObjectPath
	Node    uint32 // PipeWire node id of the monitor stream
	W, H    int32  // stream size as reported by the portal (may be 0)
}

func tokenFile() string {
	d, err := os.UserConfigDir()
	if err != nil {
		d = filepath.Join(os.Getenv("HOME"), ".config")
	}
	return filepath.Join(d, "tvcast", "restore_token")
}

// portalCall runs one portal method that answers through a Request object
// and returns the Response results.
func portalCall(conn *dbus.Conn, method string, args ...any) (map[string]dbus.Variant, error) {
	tok := fmt.Sprintf("tvcast%d", rand.Uint32())
	sender := strings.ReplaceAll(strings.TrimPrefix(conn.Names()[0], ":"), ".", "_")
	reqPath := dbus.ObjectPath(fmt.Sprintf("%s/request/%s/%s", portalPath, sender, tok))

	// Subscribe before the call, or a fast portal can answer before we listen.
	if err := conn.AddMatchSignal(dbus.WithMatchObjectPath(reqPath),
		dbus.WithMatchInterface("org.freedesktop.portal.Request"), dbus.WithMatchMember("Response")); err != nil {
		return nil, err
	}
	defer conn.RemoveMatchSignal(dbus.WithMatchObjectPath(reqPath),
		dbus.WithMatchInterface("org.freedesktop.portal.Request"), dbus.WithMatchMember("Response"))
	ch := make(chan *dbus.Signal, 4)
	conn.Signal(ch)
	defer conn.RemoveSignal(ch)

	// The options dict is always the last argument: add handle_token to it.
	opts := args[len(args)-1].(map[string]dbus.Variant)
	opts["handle_token"] = dbus.MakeVariant(tok)
	if err := conn.Object(portalDest, portalPath).Call(portalSC+"."+method, 0, args...).Err; err != nil {
		return nil, fmt.Errorf("portal %s: %w", method, err)
	}
	timeout := time.After(5 * time.Minute) // Start waits for the user
	for {
		select {
		case s := <-ch:
			if s.Path != reqPath || s.Name != "org.freedesktop.portal.Request.Response" {
				continue
			}
			code := s.Body[0].(uint32)
			res := s.Body[1].(map[string]dbus.Variant)
			if code != 0 {
				return nil, fmt.Errorf("portal %s: denied or cancelled (code %d)", method, code)
			}
			return res, nil
		case <-timeout:
			return nil, fmt.Errorf("portal %s: no answer", method)
		}
	}
}

// OpenCapture asks the portal for one monitor stream with the cursor drawn in.
func OpenCapture() (*Capture, error) {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil, err
	}
	c := &Capture{conn: conn}
	fail := func(e error) (*Capture, error) { conn.Close(); return nil, e }

	res, err := portalCall(conn, "CreateSession", map[string]dbus.Variant{
		"session_handle_token": dbus.MakeVariant(fmt.Sprintf("tvcast%d", rand.Uint32())),
	})
	if err != nil {
		return fail(err)
	}
	c.session = dbus.ObjectPath(res["session_handle"].Value().(string))

	sel := map[string]dbus.Variant{
		"types":        dbus.MakeVariant(uint32(1)), // MONITOR
		"multiple":     dbus.MakeVariant(false),
		"cursor_mode":  dbus.MakeVariant(uint32(2)), // EMBEDDED: cursor baked into frames
		"persist_mode": dbus.MakeVariant(uint32(2)), // persist until revoked
	}
	if b, err := os.ReadFile(tokenFile()); err == nil && len(strings.TrimSpace(string(b))) > 0 {
		sel["restore_token"] = dbus.MakeVariant(strings.TrimSpace(string(b)))
	}
	if _, err := portalCall(conn, "SelectSources", c.session, sel); err != nil {
		return fail(err)
	}
	res, err = portalCall(conn, "Start", c.session, "", map[string]dbus.Variant{})
	if err != nil {
		return fail(err)
	}
	if t, ok := res["restore_token"]; ok {
		_ = os.MkdirAll(filepath.Dir(tokenFile()), 0o700)
		_ = os.WriteFile(tokenFile(), []byte(t.Value().(string)), 0o600)
	}
	var streams []struct {
		Node  uint32
		Props map[string]dbus.Variant
	}
	if err := dbus.Store([]any{res["streams"].Value()}, &streams); err != nil || len(streams) == 0 {
		return fail(fmt.Errorf("portal Start: no streams (%v)", err))
	}
	c.Node = streams[0].Node
	if sz, ok := streams[0].Props["size"]; ok {
		var wh struct{ W, H int32 }
		if dbus.Store([]any{sz.Value()}, &wh) == nil {
			c.W, c.H = wh.W, wh.H
		}
	}
	return c, nil
}

// Remote returns a fresh PipeWire socket for one pipeline run. Each run
// needs its own socket: PipeWire's protocol state lives on the socket.
// pipewiresrc dups the fd, so the caller closes it after the run.
func (c *Capture) Remote() (int, error) {
	var fd dbus.UnixFD
	if err := c.conn.Object(portalDest, portalPath).Call(portalSC+".OpenPipeWireRemote", 0,
		c.session, map[string]dbus.Variant{}).Store(&fd); err != nil {
		return -1, fmt.Errorf("portal OpenPipeWireRemote: %w", err)
	}
	return int(fd), nil
}

func (c *Capture) Close() {
	if c == nil {
		return
	}
	if c.session != "" {
		c.conn.Object(portalDest, c.session).Call("org.freedesktop.portal.Session.Close", 0)
	}
	c.conn.Close()
}
