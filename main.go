// tvcast: a low-latency Miracast (Wi-Fi Display) source for Linux/Wayland.
//
// It replaces GNOME Network Displays for one job: mirror this screen to a
// Miracast TV with the least lag. It never gives up: any failure tears the
// session down and starts again from discovery until you press Ctrl-C.
package main

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

type Config struct {
	Peer       string
	Bitrate    int
	MaxFPS     int
	MaxWidth   int
	VBVFrames  int
	GOPSeconds int
	Encoder    string
	Audio      bool
	Solo       bool
	LockWifi   bool
	Verbose    bool
}

var errStopped = errors.New("stopped")

func logf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().Format("15:04:05.000"), fmt.Sprintf(format, a...))
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "firewall" {
		if err := firewallCommand(); err != nil {
			logf("firewall: %v", err)
			os.Exit(1)
		}
		return
	}
	cfg := &Config{}
	flag.StringVar(&cfg.Peer, "tv", "", "TV to use: P2P MAC address or part of its Wi-Fi Direct name (default: first Miracast TV found)")
	flag.IntVar(&cfg.Bitrate, "bitrate", 12000, "video bitrate in kbit/s")
	flag.IntVar(&cfg.MaxFPS, "fps", 60, "highest frame rate to negotiate (60, 50 or 30)")
	flag.IntVar(&cfg.MaxWidth, "width", 1920, "highest width to negotiate (1920, 1280 or 640)")
	flag.IntVar(&cfg.VBVFrames, "vbv", 2, "encoder buffer in frames (lower = less lag, blurrier I-frames)")
	flag.IntVar(&cfg.GOPSeconds, "gop", 1, "seconds between keyframes (lower = faster recovery from Wi-Fi loss)")
	flag.StringVar(&cfg.Encoder, "encoder", "auto", "auto, nvh264enc or x264enc")
	flag.BoolVar(&cfg.Audio, "audio", true, "send desktop audio to the TV (it plays only there while casting); -audio=false for the lowest lag")
	flag.BoolVar(&cfg.LockWifi, "lock-wifi", true, "pin normal Wi-Fi to its current access point while casting, so roaming scans cannot freeze the video (Wi-Fi reconnects once at start)")
	flag.BoolVar(&cfg.Solo, "solo", false, "disconnect normal Wi-Fi while casting so the radio never leaves the TV channel")
	flag.BoolVar(&cfg.Verbose, "v", false, "log RTSP messages and the pipeline")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: tvcast [flags]\n       tvcast firewall   allow the TV in on TCP 7236 (live + %s; asks for the admin password)\n\nflags:\n", nftConfPath())
		flag.PrintDefaults()
	}
	flag.Parse()

	stop := make(chan struct{})
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		logf("stopping (Ctrl-C again to force)")
		close(stop)
		<-sig
		os.Exit(1)
	}()

	if err := run(cfg, stop); err != nil && !errors.Is(err, errStopped) {
		logf("fatal: %v", err)
		os.Exit(1)
	}
}

func run(cfg *Config, stop chan struct{}) error {
	// Listen before the link comes up: the TV connects as soon as it has an IP.
	ln, err := net.Listen("tcp4", ":7236")
	if err != nil {
		return fmt.Errorf("listen on TCP 7236: %w (is GNOME Network Displays still running?)", err)
	}
	defer ln.Close()

	nm, err := NewNM()
	if err != nil {
		return err
	}
	if cfg.Solo {
		defer nm.Solo()()
	} else if cfg.LockWifi {
		defer nm.lockRoaming()()
	} else {
		cleanupRoaming()
	}
	var capture *Capture
	defer func() { capture.Close() }()

	backoff := time.Second
	fwTried := false
	for {
		start := time.Now()
		err := castOnce(cfg, nm, ln, &capture, stop)
		select {
		case <-stop:
			return errStopped
		default:
		}
		logf("session ended: %v", err)
		// Open the firewall once per run, then retry at once.
		if errors.Is(err, errNoRTSP) && !fwTried {
			fwTried = true
			if ferr := firewallCommand(); ferr != nil {
				logf("firewall: %v", ferr)
			} else {
				backoff = 0
			}
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		logf("retrying in %s", backoff)
		select {
		case <-stop:
			return errStopped
		case <-time.After(backoff):
		}
		backoff = min(max(backoff*2, time.Second), 10*time.Second)
	}
}

func castOnce(cfg *Config, nm *NM, ln net.Listener, capture **Capture, stop chan struct{}) error {
	nm.DropStale()
	if cfg.Peer == "" {
		logf("searching for any Miracast TV (use -tv to pick one)")
	} else {
		logf("searching for TV %q", cfg.Peer)
	}
	peer, desc, err := nm.FindPeer(cfg.Peer, stop)
	if err != nil {
		return err
	}
	logf("found %s, connecting", desc)
	link, err := nm.Connect(peer, 45*time.Second)
	if err != nil {
		return err
	}
	defer nm.Disconnect(link)
	logf("P2P link up: %s %s", link.Iface, link.Local)
	warnChannels(link.Iface)

	conn, err := acceptFrom(ln, link.Local, 20*time.Second, stop)
	if err != nil {
		return err
	}
	defer conn.Close()
	logf("TV connected from %s", conn.RemoteAddr())
	if tc, ok := conn.(*net.TCPConn); ok {
		tc.SetNoDelay(true)
		tc.SetKeepAlive(true)
		tc.SetKeepAlivePeriod(5 * time.Second)
	}

	media := NewMedia(cfg, capture)
	defer media.Stop()
	sess := &Session{
		conn: conn, in: make(chan *rtspMsg, 8), errc: make(chan error, 1),
		sessID: fmt.Sprintf("%08X", time.Now().UnixNano()&0xffffffff), cfg: cfg,
		OnPlay: func(f *Format, host string, port int) error { return media.Start(f, host, port) },
		OnIDR:  media.IDR,
	}

	// Abort the session when the media fails for good or the P2P link drops.
	abort := make(chan struct{})
	why := make(chan error, 1)
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				close(abort)
				return
			case err := <-media.Fail:
				why <- err
				close(abort)
				return
			case <-t.C:
				if !nm.Up(link) {
					why <- fmt.Errorf("P2P link dropped")
					close(abort)
					return
				}
			}
		}
	}()
	err = sess.Run(abort)
	if errors.Is(err, errStopped) {
		select {
		case e := <-why:
			return e
		default:
		}
	}
	return err
}

// acceptFrom waits for the TV's RTSP connection on the P2P address. A
// timeout here almost always means the firewall drops TCP 7236.
func acceptFrom(ln net.Listener, local string, timeout time.Duration, stop chan struct{}) (net.Conn, error) {
	deadline := time.Now().Add(timeout)
	tl := ln.(*net.TCPListener)
	for time.Now().Before(deadline) {
		select {
		case <-stop:
			return nil, errStopped
		default:
		}
		tl.SetDeadline(time.Now().Add(500 * time.Millisecond))
		c, err := tl.Accept()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return nil, err
		}
		if h, _, _ := net.SplitHostPort(c.LocalAddr().String()); h == local {
			return c, nil
		}
		c.Close() // someone on another interface
	}
	return nil, fmt.Errorf("%w on %s within %s; the firewall probably drops it", errNoRTSP, local, timeout)
}

// warnChannels reports when the radio must split time between the normal
// Wi-Fi channel and the TV channel (multi-channel concurrency). That
// time-slicing adds tens of ms of jitter and halves airtime.
func warnChannels(p2pIface string) {
	out, err := exec.Command("iw", "dev").Output()
	if err != nil {
		return
	}
	freq := map[string]string{}
	cur := ""
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 && f[0] == "Interface" {
			cur = f[1]
		}
		if len(f) >= 2 && f[0] == "channel" && cur != "" {
			freq[cur] = f[1]
		}
	}
	p := freq[p2pIface]
	for ifc, ch := range freq {
		if ifc != p2pIface && !strings.HasPrefix(ifc, "p2p") && p != "" && ch != p {
			logf("NOTE: %s is on channel %s but the TV link is on channel %s. The radio time-slices "+
				"between them, which adds lag. Run with -solo for the lowest lag (drops normal Wi-Fi while casting).", ifc, ch, p)
		}
	}
}
