package main

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// audioPipeline returns the real pipeline with a test pattern for video and
// the real PulseAudio monitor capture for audio, sent to 127.0.0.1:port.
func audioPipeline(t *testing.T, audio bool, port int) string {
	cfg := &Config{Bitrate: 12000, VBVFrames: 2, GOPSeconds: 1, Encoder: "auto"}
	f := &Format{Mode: ceaModes[0], High: true, Audio: audio}
	desc, err := buildPipeline(cfg, f, 99, 42, "127.0.0.1", port)
	if err != nil {
		t.Fatal(err)
	}
	i := strings.Index(desc, "pipewiresrc ")
	j := strings.Index(desc[i:], " ! ")
	return desc[:i] + "videotestsrc name=cap is-live=true pattern=ball ! video/x-raw,format=BGRx,width=1920,height=1080,framerate=60/1" + desc[i+j:]
}

// TestAudioCapture streams 6 s with real monitor capture and checks the TS:
// AAC-LC 48 kHz stereo on PID 0x1100, audio covers the whole run (no gaps),
// and the decoder reports no audio errors.
func TestAudioCapture(t *testing.T) {
	ts := t.TempDir() + "/a.ts"
	rx := exec.Command("gst-launch-1.0", "-q", "udpsrc", "port=15006", "buffer-size=4194304",
		"caps=application/x-rtp,media=video,clock-rate=90000,encoding-name=MP2T,payload=33",
		"!", "rtpmp2tdepay", "!", "filesink", "location="+ts)
	if err := rx.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	pl, err := StartPipeline(audioPipeline(t, true, 15006), 60)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-pl.Done():
		t.Fatalf("pipeline: %v", err)
	case <-time.After(6 * time.Second):
	}
	pl.Stop()
	time.Sleep(200 * time.Millisecond)
	rx.Process.Kill()
	rx.Wait()

	out, _ := exec.Command("ffprobe", "-v", "error", "-select_streams", "a", "-show_entries",
		"stream=id,codec_name,profile,sample_rate,channels:program=pcr_pid", "-of", "compact", ts).CombinedOutput()
	t.Logf("%s", out)
	for _, w := range []string{"id=0x1100", "codec_name=aac", "profile=LC", "sample_rate=48000", "channels=2"} {
		if !strings.Contains(string(out), w) {
			t.Errorf("audio stream: missing %s", w)
		}
	}
	dur := func(sel string) float64 {
		o, _ := exec.Command("ffprobe", "-v", "error", "-select_streams", sel, "-show_entries", "packet=pts_time,duration_time",
			"-of", "csv=p=0", ts).Output()
		lines := strings.Fields(string(o))
		if len(lines) < 2 {
			return 0
		}
		first, _ := strconv.ParseFloat(strings.Split(lines[0], ",")[0], 64)
		last, _ := strconv.ParseFloat(strings.Split(lines[len(lines)-1], ",")[0], 64)
		return last - first
	}
	a, v := dur("a"), dur("v")
	t.Logf("audio span %.2f s, video span %.2f s", a, v)
	if a < v-0.3 {
		t.Errorf("audio span %.2f s is shorter than video %.2f s: capture gaps", a, v)
	}
	dec, _ := exec.Command("ffmpeg", "-v", "error", "-i", ts, "-map", "0:a", "-f", "null", "-").CombinedOutput()
	if n := strings.Count(string(dec), "\n"); n > 2 {
		t.Errorf("audio decode errors (%d):\n%s", n, dec)
	}
}

// TestAudioLatency: TVCAST_LAT=1 GST_TRACERS='latency(flags=pipeline)' GST_DEBUG=GST_TRACER:7 go test -v -run AudioLatency 2>trace
// Runs video-only, then video+audio, 5 s each, so the tracer log shows
// what the audio pad adds to video src->udpsink time inside mpegtsmux.
func TestAudioLatency(t *testing.T) {
	if os.Getenv("TVCAST_LAT") == "" {
		t.Skip("set TVCAST_LAT=1 with the latency tracer")
	}
	for _, audio := range []bool{false, true} {
		os.Stderr.WriteString("=== AUDIO " + strconv.FormatBool(audio) + "\n")
		pl, err := StartPipeline(audioPipeline(t, audio, 15008), 0) // pacer off: its buffer copy hides frames from the tracer
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Second)
		pl.Stop()
	}
}

// TestAudioRoute (TVCAST_PACTL=1) checks the real route/restore cycle and
// crash recovery. It switches your default output for about a second.
func TestAudioRoute(t *testing.T) {
	if os.Getenv("TVCAST_PACTL") == "" {
		t.Skip("set TVCAST_PACTL=1 (briefly changes the default output)")
	}
	before, _ := pactl("get-default-sink")
	restore := routeAudioToTV()
	if d, _ := pactl("get-default-sink"); d != tvSink {
		t.Fatalf("default sink %q, want %q", d, tvSink)
	}
	if src, _ := pactl("get-default-source"); src == "" {
		t.Log("no default source (fine)")
	}
	// The pipeline reads @DEFAULT_MONITOR@: it must now be the tvcast_tv monitor.
	out, err := exec.Command("gst-launch-1.0", "-q", "pulsesrc", "device=@DEFAULT_MONITOR@", "num-buffers=5",
		"!", "fakesink").CombinedOutput()
	if err != nil {
		t.Errorf("capture from tvcast monitor: %v %s", err, out)
	}
	restore()
	if d, _ := pactl("get-default-sink"); d != before || len(tvcastModules()) != 0 {
		t.Fatalf("after restore: default %q (want %q), modules %v", d, before, tvcastModules())
	}
	// Crash: route, drop the restore func, then a new route must clean up.
	_ = routeAudioToTV()
	cleanupAudio()
	if d, _ := pactl("get-default-sink"); d != before || len(tvcastModules()) != 0 {
		t.Fatalf("after crash cleanup: default %q (want %q), modules %v", d, before, tvcastModules())
	}
}
