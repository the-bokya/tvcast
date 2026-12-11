# tvcast

Low-lag Miracast (Wi-Fi Display) source for Linux on Wayland. It mirrors
your screen and desktop audio to a Miracast TV. It is a focused replacement
for `flatpak run org.gnome.NetworkDisplays`, tuned for the lowest lag and the
highest frame rate the compositor can deliver.

```
tvcast                 # find the first Miracast TV in range, connect, mirror. Ctrl-C to stop.
tvcast -tv "Living"    # pick a TV by part of its Wi-Fi Direct name, or by its P2P MAC
tvcast -audio=false    # video only: the lowest lag (TVs buffer more when audio is on)
tvcast -solo           # drop normal Wi-Fi while casting, so the radio stays on the TV channel
tvcast -v              # log every RTSP message and the GStreamer pipeline
```

Before you start, open the TV's screen-mirroring app. While it runs, tvcast
prints the real frame rates every 5 seconds:

```
fps: screen 55.4  sent 53.0  (encode 6.8 ms/frame)
```

`screen` is what the compositor delivered. `sent` is what went to the TV.

## Why it is faster than GNOME Network Displays

| Cause of lag / low fps | GNOME Network Displays (flatpak) | tvcast |
|---|---|---|
| Encoder | openh264 / x264 on the CPU (the flatpak cannot use NVENC) | NVENC: preset p1, tune ultra-low-latency, CBR, no B-frames, no lookahead |
| Encoder buffer | default VBV (many frames) | 2-frame VBV (`-vbv`) |
| Colour conversion | CPU BGRx -> I420 | none: NVENC reads BGRx |
| Queues | default queues can build a backlog | 1-frame leaky queues: a slow stage drops a frame, never adds delay |
| Frame pacing | | a pad probe keeps at most one frame per 1/60 s, tolerates compositor jitter, and puts PTS on an even 60 Hz grid |
| Static screen | the TV sees gaps | PipeWire keep-alive resends the last frame every 100 ms |
| Wi-Fi queue | best effort | DSCP EF -> WMM video access category |
| Radio sharing | silent | warns when Wi-Fi and the TV link use different channels. `-solo` removes it |

Measured on a laptop (i5-10300H, UHD 630 + GTX 1650, 1080p, 120 Hz panel):

- capture -> UDP send: 5.9 ms mean, 8.5 ms p95 (GStreamer latency tracer).
- NVENC: 6.8 ms per 1080p frame, including the upload from system memory.
- Frame rate: the pipeline sends every frame KWin delivers, up to 60 fps.
  KWin 6.8 delivers 46-56 fps on this iGPU with one capture, because it
  renders each captured frame again. Two captures at once (for example a
  second screen-share app) halve that.

## How it works

1. **P2P**: NetworkManager D-Bus (`StartFind`, `AddAndActivateConnection2`)
   with a WFD source IE. With no `-tv`, it picks the first peer whose WFD IE
   says it is a sink. The link is volatile and bound to this process, so NM
   drops it even if tvcast crashes. No root needed.
2. **RTSP (WFD)**: the TV connects to TCP 7236. tvcast runs M1-M7, picks the
   best mode the TV offers (1080p60 Constrained High first), answers IDR
   requests with a forced keyframe, and sends keep-alives every 20 s.
3. **Capture**: xdg-desktop-portal ScreenCast, cursor embedded. The restore
   token is in `~/.config/tvcast/restore_token`, so the screen picker shows once.
4. **Audio**: when the TV accepts AAC 48 kHz stereo, tvcast loads a null sink
   named `tvcast` and makes it the default output while the session runs.
   Desktop sound then plays only on the TV, with no echo from the laptop
   speakers, and the volume keys still work. tvcast restores the previous
   default sink when the session ends. After a crash, the next run restores
   it from `~/.config/tvcast/audio_state`.
5. **Media**: see the pipeline comment in `media.go`. MPEG-TS uses the WFD
   PIDs (video 0x1011, audio 0x1100, PMT 0x100). RTP payload type 33.
6. **Self-healing**: a pipeline failure restarts the pipeline in place (new
   PipeWire socket). A link or RTSP failure restarts from discovery with
   backoff (1 s -> 10 s). It stops only on Ctrl-C.

## Firewall

The TV must reach TCP 7236 on the P2P interface. tvcast carries the rule it
needs:

```
iifname "p2p-*" tcp dport 7236 accept comment "miracast rtsp"
```

`tvcast firewall` inserts it into every nftables input chain whose policy is
`drop` (live, effective at once) and writes it into `/etc/nftables.conf`
before the chain's first `reject` line (survives reboot). The edited file
must pass `nft -c` before it replaces the old one, and the original is kept
as `/etc/nftables.conf.tvcast.bak`. Both steps check for the rule first, so
running the command again changes nothing. As a normal user, the command
re-runs itself through `pkexec`, which shows the desktop password dialog.

You do not have to run it by hand: when the TV does not connect within 20 s,
tvcast runs this step once, then retries at once.

## Build and test

```
go build -trimpath -ldflags='-s -w' -o tvcast . && install -m755 tvcast ~/.local/bin/
go test .                                      # offline: format choice, fake-TV handshake, IE parser,
                                               # loopback pipeline checked with ffprobe, audio, and
                                               # `tvcast firewall` as root of a rootless netns (unshare -rn)
TVCAST_PORTAL=1 go test -v -run Portal .       # real screen capture through the portal
TVCAST_PORTAL=1 go test -v -run 'FPS' .        # compositor delivery rate and pipeline fps
```

Needs: Go 1.27+, GStreamer 1.24+ with gst-plugins-{base,good,bad,ugly},
gst-plugin-pipewire, gst-libav or fdkaac, pactl (pipewire-pulse), and
nvidia-utils for NVENC. Without NVIDIA it falls back to x264
(`-encoder x264enc`), which costs more CPU and lag.
