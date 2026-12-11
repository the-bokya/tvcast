package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestPipelineLoopback runs the real pipeline with a test pattern in place
// of pipewiresrc, receives the RTP on loopback, and checks the TS with ffprobe.
func TestPipelineLoopback(t *testing.T) {
	for _, audio := range []bool{false, true} {
		cfg := &Config{Bitrate: 12000, VBVFrames: 2, GOPSeconds: 1, Encoder: "auto"}
		f := &Format{Mode: ceaModes[0], High: true, Audio: audio}
		desc, err := buildPipeline(cfg, f, 99, 42, "127.0.0.1", 15004)
		if err != nil {
			t.Fatal(err)
		}
		src := "pipewiresrc name=cap fd=99 path=42 do-timestamp=true keepalive-time=100 client-name=tvcast-video"
		if !strings.Contains(desc, src) {
			t.Fatal("pipeline layout changed")
		}
		// 1280x800 BGRx at 120 fps: exercises scaling+letterbox and the fps cap.
		desc = strings.Replace(desc, src, "videotestsrc name=cap is-live=true pattern=ball ! video/x-raw,format=BGRx,width=1280,height=800,framerate=120/1", 1)
		desc = strings.Replace(desc, "pulsesrc device=@DEFAULT_MONITOR@ client-name=tvcast-audio", "audiotestsrc is-live=true", 1)
		desc = strings.Replace(desc, " provide-clock=false buffer-time=40000 latency-time=10000", "", 1)
		ts := t.TempDir() + "/out.ts"
		rx := exec.Command("gst-launch-1.0", "-q", "udpsrc", "port=15004",
			"caps=application/x-rtp,media=video,clock-rate=90000,encoding-name=MP2T,payload=33",
			"!", "rtpmp2tdepay", "!", "filesink", "location="+ts)
		if err := rx.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(500 * time.Millisecond)
		pl, err := StartPipeline(desc, f.FPS)
		if err != nil {
			rx.Process.Kill()
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second)
		pl.ForceIDR()
		time.Sleep(time.Second)
		st := pl.Stats()
		t.Logf("stats %+v", st)
		if st.Captured < 400 || st.Kept < 200 || st.Kept > st.Captured*6/10 {
			t.Errorf("pacer: 120 fps in for ~4 s should keep ~half: %+v", st)
		}
		pl.Stop()
		rx.Process.Kill()
		rx.Wait()
		out, err := exec.Command("ffprobe", "-v", "error", "-show_entries",
			"stream=index,id,codec_name,profile,width,height,r_frame_rate,sample_rate,channels:program=program_id,pmt_pid,pcr_pid",
			"-of", "compact", ts).CombinedOutput()
		if err != nil {
			t.Fatalf("ffprobe: %v %s", err, out)
		}
		fr, _ := exec.Command("ffprobe", "-v", "error", "-select_streams", "v", "-count_frames",
			"-show_entries", "stream=nb_read_frames", "-of", "csv=p=0", ts).Output()
		fi, _ := os.Stat(ts)
		t.Logf("audio=%v size=%d frames=%s\n%s", audio, fi.Size(), strings.TrimSpace(string(fr)), out)
		s := string(out)
		for _, want := range []string{"id=0x1011", "codec_name=h264", "width=1920", "height=1080", "pmt_pid=256"} {
			if !strings.Contains(s, want) {
				t.Errorf("missing %s", want)
			}
		}
		if audio && !strings.Contains(s, "id=0x1100") {
			t.Errorf("missing audio PID 0x1100")
		}
	}
}
