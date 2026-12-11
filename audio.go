package main

// Audio routing for a cast. Without it the pipeline captures the monitor of
// the normal output, so the laptop speakers play ~100-200 ms ahead of the TV
// (an echo). During an audio session we load a null sink "tvcast_tv", make it
// the default output (PipeWire moves every stream that follows the default),
// and the pipeline's pulsesrc @DEFAULT_MONITOR@ then reads tvcast.monitor.
// The volume keys keep working: they act on the default sink.
//
// Crash safety: the previous default sink and the module id are written to
// ~/.config/tvcast/audio_state before the switch. The next route() call
// finds a leftover tvcast sink, restores the saved default, and unloads it.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// tvSink must not equal any other PipeWire node name. tvcast's own capture
// streams are named after the binary ("tvcast"), and a sink with that same
// name let the session manager link the audio capture to a stream instead
// of the sink monitor: no audio, and a 28 s hang when the pipeline stopped.
// cleanup still matches the old name ("sink_name=tvcast" is a prefix).
const tvSink = "tvcast_tv"

func audioStateFile() string { return filepath.Join(filepath.Dir(tokenFile()), "audio_state") }

func pactl(args ...string) (string, error) {
	out, err := exec.Command("pactl", args...).Output()
	return strings.TrimSpace(string(out)), err
}

// tvcastModules returns the ids of loaded null-sink modules made by tvcast,
// including the old sink name "tvcast".
func tvcastModules() []string {
	out, err := pactl("list", "short", "modules")
	if err != nil {
		return nil
	}
	var ids []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) >= 3 && f[1] == "module-null-sink" && strings.Contains(l, "sink_name=tvcast") {
			ids = append(ids, f[0])
		}
	}
	return ids
}

// cleanupAudio undoes a route left behind by a crash.
func cleanupAudio() {
	mods := tvcastModules()
	if len(mods) == 0 {
		return
	}
	if b, err := os.ReadFile(audioStateFile()); err == nil {
		if prev := strings.TrimSpace(string(b)); prev != "" && !strings.HasPrefix(prev, "tvcast") {
			pactl("set-default-sink", prev)
		}
	}
	for _, id := range mods {
		pactl("unload-module", id)
	}
	os.Remove(audioStateFile())
	logf("audio: removed a leftover tvcast sink from an earlier run")
}

// routeAudioToTV sends desktop audio to the cast only. It returns a func
// that restores the previous output. On any pactl failure it leaves routing
// alone: the cast still carries audio, and the laptop also plays it.
func routeAudioToTV() (restore func()) {
	cleanupAudio()
	prev, err := pactl("get-default-sink")
	if err != nil || prev == "" {
		logf("audio: pactl unavailable (%v); laptop speakers will also play", err)
		return func() {}
	}
	_ = os.MkdirAll(filepath.Dir(audioStateFile()), 0o700)
	if err := os.WriteFile(audioStateFile(), []byte(prev), 0o600); err != nil {
		logf("audio: cannot save state (%v); not rerouting", err)
		return func() {}
	}
	id, err := pactl("load-module", "module-null-sink", "sink_name="+tvSink,
		"rate=48000", "channels=2", `sink_properties=device.description="TV (tvcast)"`)
	if err != nil {
		os.Remove(audioStateFile())
		logf("audio: cannot create tvcast sink (%v); laptop speakers will also play", err)
		return func() {}
	}
	if _, err := pactl("set-default-sink", tvSink); err != nil {
		pactl("unload-module", id)
		os.Remove(audioStateFile())
		logf("audio: cannot switch output (%v); laptop speakers will also play", err)
		return func() {}
	}
	logf("audio: desktop sound now goes to the TV only (was %s)", prev)
	return func() {
		pactl("set-default-sink", prev)
		pactl("unload-module", id)
		os.Remove(audioStateFile())
		logf("audio: sound back on %s", prev)
	}
}
