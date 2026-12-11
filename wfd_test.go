package main

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

func TestChooseFormat(t *testing.T) {
	cases := []struct {
		video        string
		maxW, maxFPS int
		want         string
	}{
		{"00 00 03 10 0001ffff 1fffffff 00001fff 00 0000 0000 00 none none", 1920, 60, "00 00 02 10 00000100"},
		{"00 00 01 08 0001ffff 00000000 00000000 00 0000 0000 00 none none", 1920, 60, "00 00 01 04 00000080"}, // L4.1: no 1080p60
		{"00 00 03 10 0001ffff 1fffffff 00001fff 00 0000 0000 00 none none", 1280, 60, "00 00 02 02 00000040"},
		{"00 00 01 01 00000001 00000000 00000000 00 0000 0000 00 none none, 02 10 0001ffff 0 0 00 0000 0000 00 none none", 1920, 30, "00 00 02 04 00000080"},
	}
	for _, c := range cases {
		f, err := chooseFormat(c.video, "AAC 00000001 00", c.maxW, c.maxFPS, false)
		if err != nil || !strings.HasPrefix(f.M4Video, c.want) {
			t.Errorf("%q w<=%d fps<=%d: got %q, want prefix %q (%v)", c.video, c.maxW, c.maxFPS, f.M4Video, c.want, err)
		}
	}
}

func TestAudioSelection(t *testing.T) {
	v := "00 00 03 10 0001ffff 1fffffff 00001fff 00 0000 0000 00 none none"
	cases := []struct {
		audio string
		want  bool
	}{
		{"AAC 00000001 00", true},
		{"LPCM 00000003 00, AAC 00000007 00", true},
		{"LPCM 00000003 00", false}, // no LPCM framing in tvcast
		{"AAC 00000006 00", false},  // no 2-channel mode
		{"none", false},
		{"", false},
	}
	for _, c := range cases {
		f, err := chooseFormat(v, c.audio, 1920, 60, true)
		if err != nil || f.Audio != c.want {
			t.Errorf("%q: audio=%v want %v (%v)", c.audio, f.Audio, c.want, err)
		}
		if f.Audio && f.M4Audio != "AAC 00000001 00" {
			t.Errorf("%q: M4 audio %q", c.audio, f.M4Audio)
		}
	}
	if f, _ := chooseFormat(v, "AAC 00000001 00", 1920, 60, false); f.Audio {
		t.Error("audio chosen although -audio is off")
	}
}

// fakeTV plays the sink side of the WFD handshake.
func fakeTV(t *testing.T, addr string, refuseVideoOnly bool, done chan<- []string) {
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Error(err)
		return
	}
	defer c.Close()
	r := bufio.NewReader(c)
	var log []string
	seq := 0
	send := func(s string) { fmt.Fprint(c, strings.ReplaceAll(s, "\n", "\r\n")) }
	resp := func(m *rtspMsg, extra, body string) {
		h := "RTSP/1.0 200 OK\nCSeq: " + m.headers["cseq"] + "\n" + extra
		if body != "" {
			h += fmt.Sprintf("Content-Type: text/parameters\nContent-Length: %d\n", len(strings.ReplaceAll(body, "\n", "\r\n")))
		}
		send(h + "\n" + body)
	}
	var handle func(m *rtspMsg)
	req := func(line, hdr string) *rtspMsg {
		seq++
		send(fmt.Sprintf("%s\nCSeq: %d\n%s\n", line, seq, hdr))
		for {
			m, err := readMsg(r)
			if err != nil {
				t.Error(err)
				return nil
			}
			if m.isResp() {
				log = append(log, "resp "+m.start)
				return m
			}
			handle(m)
		}
	}
	handle = func(m *rtspMsg) {
		body := m.body
		switch {
		case m.method() == "OPTIONS":
			log = append(log, "M1")
			resp(m, "Public: org.wfa.wfd1.0, GET_PARAMETER, SET_PARAMETER\n", "")
			req("OPTIONS * RTSP/1.0", "Require: org.wfa.wfd1.0\n") // M2
		case strings.Contains(body, "wfd_video_formats\r\n"):
			log = append(log, "M3")
			resp(m, "", "wfd_video_formats: 00 00 03 10 0001ffff 1fffffff 00001fff 00 0000 0000 00 none none\n"+
				"wfd_audio_codecs: LPCM 00000002 00, AAC 00000001 00\n"+
				"wfd_client_rtp_ports: RTP/AVP/UDP;unicast 15550 0 mode=play\n")
		case strings.Contains(body, "wfd_video_formats: "):
			log = append(log, "M4 audio="+fmt.Sprint(strings.Contains(body, "wfd_audio_codecs")))
			if refuseVideoOnly && !strings.Contains(body, "wfd_audio_codecs") {
				send("RTSP/1.0 303 See Other\r\nCSeq: " + m.headers["cseq"] + "\r\n\r\n")
				return
			}
			resp(m, "", "")
		case strings.Contains(body, "wfd_trigger_method: SETUP"):
			log = append(log, "M5")
			resp(m, "", "")
			s := req("SETUP rtsp://x/wfd1.0/streamid=0 RTSP/1.0", "Transport: RTP/AVP/UDP;unicast;client_port=15550\n")
			sess := strings.Split(s.headers["session"], ";")[0]
			log = append(log, "transport "+s.headers["transport"])
			req("PLAY rtsp://x/wfd1.0/streamid=0 RTSP/1.0", "Session: "+sess+"\n")
			req("SET_PARAMETER rtsp://x/wfd1.0 RTSP/1.0", "Content-Type: text/parameters\nContent-Length: 17\n\nwfd_idr_request\r\n")
			req("TEARDOWN rtsp://x/wfd1.0/streamid=0 RTSP/1.0", "Session: "+sess+"\n")
		default:
			log = append(log, "req "+m.method())
			resp(m, "", "")
		}
	}
	for {
		m, err := readMsg(r)
		if err != nil {
			done <- append(log, "eof")
			return
		}
		if !m.isResp() {
			handle(m)
		}
	}
}

func TestSessionHandshake(t *testing.T) {
	for _, refuse := range []bool{false, true} {
		ln, _ := net.Listen("tcp4", "127.0.0.1:0")
		done := make(chan []string, 1)
		go fakeTV(t, ln.Addr().String(), refuse, done)
		c, _ := ln.Accept()
		var played *Format
		port, idr, routed := 0, 0, 0
		s := &Session{conn: c, in: make(chan *rtspMsg, 8), errc: make(chan error, 1), sessID: "ABCD",
			cfg:        &Config{MaxWidth: 1920, MaxFPS: 60},
			OnPlay:     func(f *Format, h string, p int) error { played, port = f, p; return nil },
			OnIDR:      func() { idr++ },
			RouteAudio: func() func() { routed++; return func() { routed-- } }}
		errc := make(chan error, 1)
		go func() { errc <- s.Run(make(chan struct{})) }()
		select {
		case err := <-errc:
			if err != errTeardown {
				t.Fatalf("Run: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("handshake hung")
		}
		c.Close()
		log := <-done
		t.Logf("refuseVideoOnly=%v: %v", refuse, log)
		if played == nil || played.W != 1920 || played.FPS != 60 || port != 15550 || idr != 1 || played.Audio != refuse {
			t.Errorf("played=%+v port=%d idr=%d", played, port, idr)
		}
		if routed != 0 {
			t.Errorf("audio route not undone after session end (routed=%d)", routed)
		}
		ln.Close()
	}
}

func TestIsWFDSink(t *testing.T) {
	for _, c := range []struct {
		ies  []byte
		want bool
	}{
		{[]byte{0, 0, 6, 0x00, 0x11, 0x1c, 0x44, 0, 0x32}, true}, // primary sink
		{[]byte{0, 0, 6, 0x00, 0x13, 0x1c, 0x44, 0, 0x32}, true}, // dual-role
		{wfdSourceIEs, false}, // source (us)
		{[]byte{6, 0, 1, 0xff, 0, 0, 6, 0x00, 0x11, 0x1c, 0x44, 0, 0}, true}, // after another subelement
		{[]byte{0, 0, 6, 0x00}, false},                                       // truncated
		{nil, false},
	} {
		if got := isWFDSink(c.ies); got != c.want {
			t.Errorf("%x: got %v want %v", c.ies, got, c.want)
		}
	}
}
