package main

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestPortalCapture needs a desktop session: TVCAST_PORTAL=1 go test -run Portal -v
func TestPortalCapture(t *testing.T) {
	if os.Getenv("TVCAST_PORTAL") == "" {
		t.Skip("set TVCAST_PORTAL=1")
	}
	c, err := OpenCapture()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	t.Logf("node=%d size=%dx%d", c.Node, c.W, c.H)
	for run := 0; run < 2; run++ { // two runs prove the fresh-socket restart path
		fd, err := c.Remote()
		if err != nil {
			t.Fatal(err)
		}
		cfg := &Config{Bitrate: 12000, VBVFrames: 2, GOPSeconds: 1, Encoder: "auto"}
		f := &Format{Mode: ceaModes[0], High: true}
		desc, _ := buildPipeline(cfg, f, fd, c.Node, "127.0.0.1", 15004)
		ts := t.TempDir() + "/cap.ts"
		rx := exec.Command("gst-launch-1.0", "-q", "udpsrc", "port=15004",
			"caps=application/x-rtp,media=video,clock-rate=90000,encoding-name=MP2T,payload=33",
			"!", "rtpmp2tdepay", "!", "filesink", "location="+ts)
		rx.Start()
		time.Sleep(300 * time.Millisecond)
		pl, err := StartPipeline(desc, f.FPS)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-pl.Done():
			t.Fatalf("pipeline: %v", err)
		case <-time.After(5 * time.Second):
		}
		pl.Stop()
		syscall.Close(fd)
		rx.Process.Kill()
		rx.Wait()
		out, _ := exec.Command("ffprobe", "-v", "error", "-select_streams", "v", "-count_frames", "-show_entries",
			"stream=codec_name,width,height,nb_read_frames", "-of", "compact", ts).CombinedOutput()
		t.Logf("run %d: %s", run, strings.TrimSpace(string(out)))
		if !strings.Contains(string(out), "width=1920") {
			t.Errorf("no video captured")
		}
	}
}
