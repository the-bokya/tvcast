package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestCaptureFPS compares pacing variants on the real screen with motion:
// TVCAST_PORTAL=1 go test -v -run CaptureFPS
func TestCaptureFPS(t *testing.T) { runFPS(t, nil) }

// TVCAST_PORTAL=1 go test -v -run SourceFPS : how fast the compositor
// delivers frames with no encoder at all (SHM vs DMA-BUF).
func TestSourceFPS(t *testing.T) {
	runFPS(t, []string{
		"pipewiresrc name=cap fd=%d path=%d do-timestamp=true ! video/x-raw,format=BGRx ! fakesink sync=false",
		"pipewiresrc name=cap fd=%d path=%d do-timestamp=true ! glupload ! fakesink sync=false", // DMA-BUF
	})
}

func runFPS(t *testing.T, raw []string) {
	if os.Getenv("TVCAST_PORTAL") == "" {
		t.Skip("set TVCAST_PORTAL=1")
	}
	anim := exec.Command("gst-launch-1.0", "-q", "videotestsrc", "pattern=ball", "is-live=true", "!",
		"video/x-raw,width=480,height=270,framerate=120/1", "!", "glimagesink")
	if err := anim.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { anim.Process.Kill(); anim.Wait() }()
	time.Sleep(time.Second)
	c, err := OpenCapture()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cfg := &Config{Bitrate: 12000, VBVFrames: 2, GOPSeconds: 1, Encoder: "auto"}
	f := &Format{Mode: ceaModes[0], High: true}
	type variant struct {
		name string
		pace int
		old  bool
	}
	vs := []variant{{"videorate (old)", 0, true}, {"pacer (new)", 60, false}, {"videorate (old)", 0, true}, {"pacer (new)", 60, false}}
	if raw != nil {
		vs = nil
		for _, r := range raw {
			vs = append(vs, variant{name: r})
		}
	}
	for _, v := range vs {
		fd, _ := c.Remote()
		desc, _ := buildPipeline(cfg, f, fd, c.Node, "127.0.0.1", 15004)
		if raw != nil {
			desc = fmt.Sprintf(v.name, fd, c.Node)
		}
		if v.old {
			desc = strings.Replace(desc, "client-name=tvcast-video ! ", "client-name=tvcast-video ! videorate drop-only=true max-rate=60 ! ", 1)
		}
		pl, err := StartPipeline(desc, v.pace)
		if err != nil {
			t.Logf("%-30.30s %v", v.name, err)
			syscall.Close(fd)
			continue
		}
		time.Sleep(time.Second)
		a := pl.Stats()
		time.Sleep(5 * time.Second)
		b := pl.Stats()
		pl.Stop()
		syscall.Close(fd)
		n := float64(b.Encoded - a.Encoded)
		t.Logf("%-30.30s screen %.1f fps  kept %.1f fps  encoded %.1f fps  encode %.2f ms/frame", v.name,
			float64(b.Captured-a.Captured)/5, float64(b.Kept-a.Kept)/5, n/5, float64((b.EncTime-a.EncTime).Microseconds())/1000/max(n, 1))
	}
}
