package main

// Wi-Fi Display (Miracast) RTSP control, source side. The TV (sink) opens
// TCP to our port 7236. Then, per WFD spec 6.4:
//   M1  src->sink OPTIONS          M2  sink->src OPTIONS
//   M3  src->sink GET_PARAMETER    (ask for video/audio caps, RTP port)
//   M4  src->sink SET_PARAMETER    (pick one format + presentation URL)
//   M5  src->sink SET_PARAMETER    wfd_trigger_method: SETUP
//   M6  sink->src SETUP            M7  sink->src PLAY  -> stream starts
//   M16 src->sink GET_PARAMETER    keep-alive, every < timeout seconds
//   sink may send wfd_idr_request (M13) and TEARDOWN (M8) at any time.

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

type rtspMsg struct {
	start   string // request line or status line
	headers map[string]string
	body    string
}

func (m *rtspMsg) isResp() bool { return strings.HasPrefix(m.start, "RTSP/") }
func (m *rtspMsg) method() string {
	return strings.SplitN(m.start, " ", 2)[0]
}
func (m *rtspMsg) status() int {
	f := strings.Fields(m.start)
	if len(f) < 2 {
		return 0
	}
	n, _ := strconv.Atoi(f[1])
	return n
}

// params parses a text/parameters body into key -> value.
func (m *rtspMsg) params() map[string]string {
	out := map[string]string{}
	for _, l := range strings.Split(m.body, "\n") {
		l = strings.TrimSpace(l)
		if k, v, ok := strings.Cut(l, ":"); ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		} else if l != "" {
			out[l] = ""
		}
	}
	return out
}

func readMsg(r *bufio.Reader) (*rtspMsg, error) {
	m := &rtspMsg{headers: map[string]string{}}
	for m.start == "" { // skip stray blank lines
		l, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		m.start = strings.TrimSpace(l)
	}
	for {
		l, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		l = strings.TrimRight(l, "\r\n")
		if l == "" {
			break
		}
		if k, v, ok := strings.Cut(l, ":"); ok {
			m.headers[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	if n, _ := strconv.Atoi(m.headers["content-length"]); n > 0 {
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, err
		}
		m.body = string(b)
	}
	return m, nil
}

// ---- format negotiation -------------------------------------------------

type Mode struct {
	Bit       uint // CEA table bit index
	W, H, FPS int
	Level     uint32 // WFD H.264 level bit needed for this mode
}

// CEA modes we can serve, best first (progressive only). Level bits:
// 0x01=3.1 0x02=3.2 0x04=4 0x08=4.1 0x10=4.2.
var ceaModes = []Mode{
	{8, 1920, 1080, 60, 0x10},
	{13, 1920, 1080, 50, 0x10},
	{7, 1920, 1080, 30, 0x04},
	{6, 1280, 720, 60, 0x02},
	{11, 1280, 720, 50, 0x02},
	{5, 1280, 720, 30, 0x01},
	{0, 640, 480, 60, 0x01},
}

type Format struct {
	Mode
	High    bool // Constrained High profile, else Constrained Baseline
	Latency string
	Audio   bool
	M4Video string
	M4Audio string
}

// chooseFormat picks the best mode with W<=maxW and FPS<=maxFPS from the
// sink's wfd_video_formats, e.g.
// "00 00 03 10 0001ffff 1fffffff 00001fff 00 0000 0000 00 none none".
func chooseFormat(video, audio string, maxW, maxFPS int, wantAudio bool) (*Format, error) {
	f := strings.Fields(strings.ReplaceAll(video, ",", " , "))
	if len(f) < 3 {
		return nil, fmt.Errorf("sink sent no usable wfd_video_formats: %q", video)
	}
	// After "native preferred" come H.264 codec entries separated by ",".
	var entries [][]string
	cur := []string{}
	for _, t := range f[2:] {
		if t == "," {
			entries = append(entries, cur)
			cur = []string{}
			continue
		}
		cur = append(cur, t)
	}
	entries = append(entries, cur)

	var best *Format
	for _, e := range entries {
		if len(e) < 9 {
			continue
		}
		prof, _ := strconv.ParseUint(e[0], 16, 32)
		lvl, _ := strconv.ParseUint(e[1], 16, 32)
		cea, _ := strconv.ParseUint(e[2], 16, 32)
		for _, m := range ceaModes {
			if cea&(1<<m.Bit) == 0 || m.W > maxW || m.FPS > maxFPS || uint32(lvl) < m.Level {
				continue
			}
			cand := &Format{Mode: m, High: prof&0x02 != 0, Latency: e[5]}
			if best == nil || rank(cand) > rank(best) {
				best = cand
			}
			break
		}
	}
	if best == nil {
		// 640x480p60 CBP is mandatory for every WFD sink.
		best = &Format{Mode: ceaModes[len(ceaModes)-1], Latency: "00"}
	}
	prof := 0x01
	if best.High {
		prof = 0x02
	}
	best.M4Video = fmt.Sprintf("00 00 %02x %02x %08x 00000000 00000000 %s 0000 0000 00 none none",
		prof, best.Level, uint32(1)<<best.Bit, best.Latency)
	// AAC 48 kHz stereo (mode bit 0) when both sides want audio. tvcast
	// does not send LPCM: mpegtsmux has no WFD LPCM framing.
	if wantAudio && aacStereo(audio) {
		best.Audio = true
		best.M4Audio = "AAC 00000001 00"
	}
	return best, nil
}

// aacStereo reports whether wfd_audio_codecs (e.g. "LPCM 00000003 00,
// AAC 00000001 00") offers AAC with mode bit 0 (48 kHz, 2 channels).
func aacStereo(audio string) bool {
	for _, c := range strings.Split(audio, ",") {
		f := strings.Fields(c)
		if len(f) >= 2 && strings.EqualFold(f[0], "AAC") {
			m, err := strconv.ParseUint(f[1], 16, 32)
			return err == nil && m&1 != 0
		}
	}
	return false
}

func rank(f *Format) int {
	r := f.W * f.H / 1000 * f.FPS
	if f.High {
		r++
	}
	return r
}

// ---- session ------------------------------------------------------------

type Session struct {
	conn   net.Conn
	in     chan *rtspMsg
	errc   chan error
	cseq   int
	sessID string
	cfg    *Config

	format  *Format
	rtpPort int
	playing bool

	OnPlay  func(f *Format, sinkIP string, rtpPort int) error
	OnIDR   func()
	OnPause func()
	// RouteAudio moves desktop audio to the cast and returns its undo.
	// nil means routeAudioToTV (tests pass a no-op).
	RouteAudio func() func()
}

const sessTimeout = 30 // seconds, announced in the Session header

func (s *Session) send(start string, hdr []string, body string) error {
	var b strings.Builder
	b.WriteString(start + "\r\n")
	for _, h := range hdr {
		b.WriteString(h + "\r\n")
	}
	if body != "" {
		b.WriteString("Content-Type: text/parameters\r\n")
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	}
	b.WriteString("\r\n" + body)
	if s.cfg.Verbose {
		logf(">>> %s", strings.ReplaceAll(b.String(), "\r\n", " | "))
	}
	s.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := io.WriteString(s.conn, b.String())
	return err
}

func (s *Session) reply(req *rtspMsg, code int, extra ...string) error {
	text := map[int]string{200: "OK", 400: "Bad Request", 454: "Session Not Found", 551: "Option not supported"}[code]
	hdr := append([]string{"CSeq: " + req.headers["cseq"], "Date: " + time.Now().UTC().Format(time.RFC1123), "Server: tvcast/1.0"}, extra...)
	return s.send(fmt.Sprintf("RTSP/1.0 %d %s", code, text), hdr, "")
}

// request sends one request and waits for its response, serving any
// requests the sink interleaves meanwhile.
func (s *Session) request(method, url string, hdr []string, body string) (*rtspMsg, error) {
	s.cseq++
	seq := strconv.Itoa(s.cseq)
	if err := s.send(method+" "+url+" RTSP/1.0", append([]string{"CSeq: " + seq}, hdr...), body); err != nil {
		return nil, err
	}
	tmo := time.After(10 * time.Second)
	for {
		select {
		case m := <-s.in:
			if m.isResp() {
				if m.headers["cseq"] == seq {
					return m, nil
				}
				continue
			}
			if err := s.serve(m); err != nil {
				return nil, err
			}
		case err := <-s.errc:
			return nil, err
		case <-tmo:
			return nil, fmt.Errorf("%s: no response from TV", method)
		}
	}
}

var errTeardown = fmt.Errorf("TV ended the session")

func (s *Session) serve(m *rtspMsg) error {
	if s.cfg.Verbose {
		logf("<<< %s %v %q", m.start, m.headers, m.body)
	}
	switch m.method() {
	case "OPTIONS": // M2
		return s.reply(m, 200, "Public: org.wfa.wfd1.0, SETUP, TEARDOWN, PLAY, PAUSE, GET_PARAMETER, SET_PARAMETER")
	case "SETUP": // M6
		tr := m.headers["transport"]
		port := 0
		if _, v, ok := strings.Cut(tr, "client_port="); ok {
			port, _ = strconv.Atoi(strings.FieldsFunc(v, func(r rune) bool { return r == '-' || r == ';' })[0])
		}
		if port != 0 {
			s.rtpPort = port
		}
		return s.reply(m, 200, "Session: "+s.sessID+";timeout="+strconv.Itoa(sessTimeout),
			fmt.Sprintf("Transport: RTP/AVP/UDP;unicast;client_port=%d;server_port=%d-%d", s.rtpPort, srcRTPPort, srcRTPPort+1))
	case "PLAY": // M7
		if err := s.reply(m, 200, "Session: "+s.sessID+";timeout="+strconv.Itoa(sessTimeout), "Range: npt=now-"); err != nil {
			return err
		}
		host, _, _ := net.SplitHostPort(s.conn.RemoteAddr().String())
		if s.playing {
			s.OnIDR()
			return nil
		}
		s.playing = true
		return s.OnPlay(s.format, host, s.rtpPort)
	case "PAUSE":
		if s.OnPause != nil {
			s.OnPause()
		}
		s.playing = false
		return s.reply(m, 200, "Session: "+s.sessID)
	case "TEARDOWN": // M8
		s.reply(m, 200, "Session: "+s.sessID)
		return errTeardown
	case "SET_PARAMETER":
		if strings.Contains(m.body, "wfd_idr_request") { // M13
			s.OnIDR()
		}
		return s.reply(m, 200)
	case "GET_PARAMETER": // keep-alive from sink
		return s.reply(m, 200)
	}
	return s.reply(m, 551)
}

const srcRTPPort = 19000

// Run drives one WFD session to completion. It returns when the TV tears
// down, the link breaks, or stop closes.
func (s *Session) Run(stop <-chan struct{}) error {
	r := bufio.NewReader(s.conn)
	go func() {
		for {
			m, err := readMsg(r)
			if err != nil {
				s.errc <- fmt.Errorf("RTSP link: %w", err)
				return
			}
			s.in <- m
		}
	}()
	local, _, _ := net.SplitHostPort(s.conn.LocalAddr().String())

	// M1
	if _, err := s.request("OPTIONS", "*", []string{"Require: org.wfa.wfd1.0"}, ""); err != nil {
		return err
	}
	// M3
	resp, err := s.request("GET_PARAMETER", "rtsp://localhost/wfd1.0", nil,
		"wfd_video_formats\r\nwfd_audio_codecs\r\nwfd_client_rtp_ports\r\n")
	if err != nil {
		return err
	}
	p := resp.params()
	logf("TV caps: video=%q audio=%q ports=%q", p["wfd_video_formats"], p["wfd_audio_codecs"], p["wfd_client_rtp_ports"])
	s.rtpPort = 1028
	if f := strings.Fields(p["wfd_client_rtp_ports"]); len(f) >= 2 {
		if n, err := strconv.Atoi(f[1]); err == nil && n > 0 {
			s.rtpPort = n
		}
	}
	wantAudio := s.cfg.Audio
	for attempt := 0; ; attempt++ {
		s.format, err = chooseFormat(p["wfd_video_formats"], p["wfd_audio_codecs"], s.cfg.MaxWidth, s.cfg.MaxFPS, wantAudio)
		if err != nil {
			return err
		}
		body := "wfd_video_formats: " + s.format.M4Video + "\r\n"
		if s.format.Audio {
			body += "wfd_audio_codecs: " + s.format.M4Audio + "\r\n"
		}
		body += fmt.Sprintf("wfd_presentation_URL: rtsp://%s/wfd1.0/streamid=0 none\r\n", local)
		body += fmt.Sprintf("wfd_client_rtp_ports: RTP/AVP/UDP;unicast %d 0 mode=play\r\n", s.rtpPort)
		resp, err = s.request("SET_PARAMETER", "rtsp://localhost/wfd1.0", nil, body) // M4
		if err != nil {
			return err
		}
		if resp.status() == 200 {
			break
		}
		// Some sinks insist on an audio track. Retry once with audio.
		if attempt == 0 && !s.format.Audio && aacStereo(p["wfd_audio_codecs"]) {
			logf("TV refused video-only (status %d); retrying with audio", resp.status())
			wantAudio = true
			continue
		}
		return fmt.Errorf("TV refused format (M4 status %d)", resp.status())
	}
	logf("format: %dx%dp%d %s level=0x%02x audio=%v", s.format.W, s.format.H, s.format.FPS,
		map[bool]string{true: "CHP", false: "CBP"}[s.format.High], s.format.Level, s.format.Audio)
	if s.cfg.Audio && !s.format.Audio {
		logf("audio: TV offers no AAC 48 kHz stereo (%q); sending video only", p["wfd_audio_codecs"])
	}
	if s.format.Audio {
		// Route before PLAY so the pipeline's @DEFAULT_MONITOR@ resolves to
		// the tvcast sink. Restore when this session ends, so sound returns
		// to the laptop while tvcast reconnects or after it exits.
		route := s.RouteAudio
		if route == nil {
			route = routeAudioToTV
		}
		defer route()()
	}
	// M5: tell the sink to send SETUP.
	if _, err := s.request("SET_PARAMETER", "rtsp://localhost/wfd1.0", nil, "wfd_trigger_method: SETUP\r\n"); err != nil {
		return err
	}

	keep := time.NewTicker(time.Duration(sessTimeout-10) * time.Second)
	defer keep.Stop()
	for {
		select {
		case m := <-s.in:
			if !m.isResp() {
				if err := s.serve(m); err != nil {
					return err
				}
			}
		case err := <-s.errc:
			return err
		case <-keep.C: // M16
			if _, err := s.request("GET_PARAMETER", "rtsp://localhost/wfd1.0", []string{"Session: " + s.sessID}, ""); err != nil {
				return fmt.Errorf("keep-alive: %w", err)
			}
		case <-stop:
			// Ask the sink to tear down cleanly. Ignore errors: we exit anyway.
			s.request("SET_PARAMETER", "rtsp://localhost/wfd1.0", nil, "wfd_trigger_method: TEARDOWN\r\n")
			return errStopped
		}
	}
}
