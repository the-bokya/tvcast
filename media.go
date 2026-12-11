package main

// The media path, tuned for latency first:
//
//  pipewiresrc (portal monitor stream, cursor embedded, 100 ms keep-alive)
//   -> videorate drop-only (cap at the negotiated fps, never duplicate)
//   -> videoconvertscale (passthrough when the screen already matches)
//   -> leaky 1-frame queue (a slow stage drops frames, never queues them)
//   -> nvh264enc p1 / ultra-low-latency / CBR / 1-2 frame VBV / no B-frames
//   -> h264parse (SPS/PPS before every IDR so the TV can join any time)
//   -> mpegtsmux (WFD PIDs: video 0x1011, audio 0x1100, PMT 0x100)
//   -> rtpmp2tpay (7 TS packets per RTP packet = 1328 bytes)
//   -> udpsink sync=false, DSCP EF (Wi-Fi WMM video queue), 2 MB send
//      buffer: a radio stall delays packets instead of dropping them

import (
	"fmt"
	"strings"
	"sync"
	"syscall"
	"time"
)

func videoEncoder(cfg *Config, f *Format) (enc, input string, err error) {
	kbps := cfg.Bitrate
	vbv := kbps * cfg.VBVFrames / f.FPS // kbit: N frames worth of bits
	gop := f.FPS * cfg.GOPSeconds
	prof := "constrained-baseline"
	if f.High {
		prof = "high"
	}
	name := cfg.Encoder
	if name == "auto" {
		name = "x264enc"
		if gstHas("nvh264enc") {
			name = "nvh264enc"
		}
	}
	switch name {
	case "nvh264enc":
		// NVENC reads BGRx/BGRA directly: no CPU colour conversion.
		enc = fmt.Sprintf("nvh264enc name=venc preset=p1 tune=ultra-low-latency rc-mode=cbr "+
			"bitrate=%d vbv-buffer-size=%d gop-size=%d bframes=0 rc-lookahead=0 zerolatency=true "+
			"aud=true repeat-sequence-header=true", kbps, vbv, gop)
		input = "video/x-raw,format={BGRx,BGRA,RGBx,RGBA,NV12}"
	case "x264enc":
		enc = fmt.Sprintf("x264enc name=venc tune=zerolatency speed-preset=ultrafast "+
			"bitrate=%d vbv-buf-capacity=%d key-int-max=%d bframes=0 b-adapt=false "+
			"sliced-threads=true threads=%d aud=true byte-stream=true", kbps, vbv*1000/max(kbps, 1), gop, 4)
		input = "video/x-raw,format=I420"
	default:
		return "", "", fmt.Errorf("unknown encoder %q (use auto, nvh264enc or x264enc)", name)
	}
	if !gstHas(name) {
		return "", "", fmt.Errorf("GStreamer element %s is not installed", name)
	}
	enc += fmt.Sprintf(" ! video/x-h264,profile=%s,stream-format=byte-stream", prof)
	return enc, input, nil
}

func buildPipeline(cfg *Config, f *Format, pwFD int, node uint32, host string, port int) (string, error) {
	enc, input, err := videoEncoder(cfg, f)
	if err != nil {
		return "", err
	}
	q1 := "queue leaky=downstream max-size-buffers=1 max-size-bytes=0 max-size-time=0"
	var b strings.Builder
	// Frame pacing is a pad probe on "cap" (see gst.go), not videorate:
	// videorate drops frames on compositor jitter and can hold one back.
	fmt.Fprintf(&b, "pipewiresrc name=cap fd=%d path=%d do-timestamp=true keepalive-time=100 client-name=tvcast-video ! ", pwFD, node)
	fmt.Fprintf(&b, "videoconvertscale n-threads=4 add-borders=true ! %s,width=%d,height=%d,pixel-aspect-ratio=1/1 ! ", input, f.W, f.H)
	fmt.Fprintf(&b, "%s ! %s ! h264parse config-interval=-1 ! %s ! mux.sink_4113 ", q1, enc, q1)
	if f.Audio {
		aac := "avenc_aac bitrate=128000"
		if gstHas("fdkaacenc") {
			aac = "fdkaacenc bitrate=128000"
		}
		// The tvcast null sink's monitor yields no data while no app plays
		// sound. TV players often clock video from audio, so a silent gap
		// can stall the picture. A live silence source mixed in keeps the
		// AAC stream continuous; audiomixer emits on its 10 ms deadline
		// even when the desktop capture has nothing.
		araw := "audio/x-raw,format=S16LE,rate=48000,channels=2,layout=interleaved"
		fmt.Fprintf(&b, "audiomixer name=amix output-buffer-duration=10000000 ignore-inactive-pads=true ! %s ! "+
			"%s ! aacparse ! audio/mpeg,mpegversion=4,stream-format=adts ! "+
			"queue leaky=downstream max-size-time=100000000 max-size-buffers=0 max-size-bytes=0 ! mux.sink_4352 ", araw, aac)
		fmt.Fprintf(&b, "audiotestsrc is-live=true wave=silence samplesperbuffer=480 ! %s ! amix. ", araw)
		fmt.Fprintf(&b, "pulsesrc device=@DEFAULT_MONITOR@ client-name=tvcast-audio do-timestamp=true provide-clock=false "+
			"buffer-time=40000 latency-time=10000 ! audioconvert ! audioresample ! %s ! amix. ", araw)
	}
	// PAT/PMT every 100 ms (9000 ticks of 90 kHz) so a TV that joins late locks on fast.
	fmt.Fprintf(&b, "mpegtsmux name=mux alignment=7 pat-interval=9000 pmt-interval=9000 pcr-interval=1800 "+
		"prog-map=\"program_map,sink_4113=(int)1,sink_4352=(int)1,PMT_1=(uint)256\" ! "+
		"rtpmp2tpay pt=33 mtu=1400 ! "+
		"udpsink host=%s port=%d bind-port=%d qos-dscp=46 sync=false async=false buffer-size=2097152", host, port, srcRTPPort)
	return b.String(), nil
}

// Media owns the running pipeline for one WFD session and restarts it
// in place (fresh PipeWire socket, same portal session) when it fails.
type Media struct {
	cfg  *Config
	capp **Capture
	mu   sync.Mutex
	pl   *Pipeline
	fd   int
	quit chan struct{}
	Fail chan error // fatal: restarts kept failing
}

func NewMedia(cfg *Config, capp **Capture) *Media {
	return &Media{cfg: cfg, capp: capp, fd: -1, quit: make(chan struct{}), Fail: make(chan error, 1)}
}

func (m *Media) startOnce(f *Format, host string, port int) error {
	if *m.capp == nil {
		logf("opening screen capture (a screen picker may appear the first time)")
		c, err := OpenCapture()
		if err != nil {
			return err
		}
		*m.capp = c
		logf("capture: PipeWire node %d, %dx%d", c.Node, c.W, c.H)
	}
	fd, err := (*m.capp).Remote()
	if err != nil {
		(*m.capp).Close()
		*m.capp = nil
		return err
	}
	desc, err := buildPipeline(m.cfg, f, fd, (*m.capp).Node, host, port)
	if err != nil {
		syscall.Close(fd)
		return err
	}
	if m.cfg.Verbose {
		logf("pipeline: %s", desc)
	}
	pl, err := StartPipeline(desc, f.FPS)
	if err != nil {
		syscall.Close(fd)
		return err
	}
	m.mu.Lock()
	m.pl, m.fd = pl, fd
	m.mu.Unlock()
	return nil
}

func (m *Media) stopPipeline() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pl != nil {
		m.pl.Stop()
		m.pl = nil
	}
	if m.fd >= 0 {
		syscall.Close(m.fd)
		m.fd = -1
	}
}

// Start begins streaming and supervises the pipeline until Stop.
func (m *Media) Start(f *Format, host string, port int) error {
	if err := m.startOnce(f, host, port); err != nil {
		return err
	}
	logf("streaming %dx%d@%d to %s:%d", f.W, f.H, f.FPS, host, port)
	go m.report()
	go func() {
		var fails []time.Time
		for {
			m.mu.Lock()
			pl := m.pl
			m.mu.Unlock()
			var done <-chan error
			if pl != nil {
				done = pl.Done()
			}
			select {
			case <-m.quit:
				return
			case err := <-done:
				logf("pipeline stopped: %v", err)
			}
			m.stopPipeline()
			// The portal session may be gone (user pressed "stop sharing").
			// Reopen it: the restore token skips the picker.
			if *m.capp != nil {
				(*m.capp).Close()
				*m.capp = nil
			}
			now := time.Now()
			fails = append(fails, now)
			for len(fails) > 0 && now.Sub(fails[0]) > 30*time.Second {
				fails = fails[1:]
			}
			if len(fails) >= 3 {
				m.Fail <- fmt.Errorf("pipeline failed 3 times in 30 s")
				return
			}
			select {
			case <-m.quit:
				return
			case <-time.After(time.Second):
			}
			if err := m.startOnce(f, host, port); err != nil {
				m.Fail <- err
				return
			}
			logf("pipeline restarted")
		}
	}()
	return nil
}

// report logs the real frame rates every 5 s: frames KWin delivered,
// frames the pacer kept, frames encoded and sent, and encoder time.
func (m *Media) report() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	var last Stats
	var lastPL *Pipeline
	for {
		select {
		case <-m.quit:
			return
		case <-t.C:
		}
		m.mu.Lock()
		pl := m.pl
		m.mu.Unlock()
		if pl == nil {
			continue
		}
		if pl != lastPL { // restarted: counters began again at zero
			last, lastPL = Stats{}, pl
		}
		s := pl.Stats()
		n := s.Encoded - last.Encoded
		enc := 0.0
		if n > 0 {
			enc = float64((s.EncTime - last.EncTime).Microseconds()) / 1000 / float64(n)
		}
		logf("fps: screen %.1f  sent %.1f  (encode %.1f ms/frame)",
			float64(s.Captured-last.Captured)/5, float64(n)/5, enc)
		last = s
	}
}

func (m *Media) IDR() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pl != nil {
		m.pl.ForceIDR()
	}
}

func (m *Media) Stop() {
	select {
	case <-m.quit:
	default:
		close(m.quit)
	}
	m.stopPipeline()
}
