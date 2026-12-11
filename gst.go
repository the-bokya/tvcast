package main

/*
#cgo pkg-config: gstreamer-1.0 gstreamer-video-1.0
#include <stdlib.h>
#include <gst/gst.h>
#include <gst/video/video.h>

static void tc_init(void) { gst_init(NULL, NULL); }

static int tc_has(const char *name) {
	GstElementFactory *f = gst_element_factory_find(name);
	if (!f) return 0;
	gst_object_unref(f);
	return 1;
}

// tc_launch parses a pipeline. On failure it returns NULL and sets *err.
static GstElement *tc_launch(const char *desc, char **err) {
	GError *e = NULL;
	GstElement *p = gst_parse_launch_full(desc, NULL, GST_PARSE_FLAG_FATAL_ERRORS, &e);
	if (e) {
		*err = g_strdup(e->message);
		g_error_free(e);
		if (p) gst_object_unref(p);
		return NULL;
	}
	// The system monotonic clock. pipewiresrc and pulsesrc both offer
	// their own clocks; one fixed clock keeps A/V timestamps coherent.
	GstClock *clk = gst_system_clock_obtain();
	gst_pipeline_use_clock(GST_PIPELINE(p), clk);
	gst_object_unref(clk);
	return p;
}

static int tc_play(GstElement *p) {
	return gst_element_set_state(p, GST_STATE_PLAYING) != GST_STATE_CHANGE_FAILURE;
}

static void tc_free(GstElement *p) {
	gst_element_set_state(p, GST_STATE_NULL);
	gst_object_unref(p);
}

// tc_wait blocks up to timeout_ms for an ERROR or EOS on the bus.
// Returns NULL on timeout, otherwise a g_malloc'd message.
static char *tc_wait(GstElement *p, int timeout_ms) {
	GstBus *bus = gst_element_get_bus(p);
	GstMessage *m = gst_bus_timed_pop_filtered(bus, (GstClockTime)timeout_ms * GST_MSECOND,
		GST_MESSAGE_ERROR | GST_MESSAGE_EOS);
	gst_object_unref(bus);
	if (!m) return NULL;
	char *out;
	if (GST_MESSAGE_TYPE(m) == GST_MESSAGE_EOS) {
		out = g_strdup("end of stream");
	} else {
		GError *e = NULL; gchar *dbg = NULL;
		gst_message_parse_error(m, &e, &dbg);
		out = g_strdup_printf("%s: %s (%s)", GST_OBJECT_NAME(m->src), e->message, dbg ? dbg : "");
		g_error_free(e); g_free(dbg);
	}
	gst_message_unref(m);
	return out;
}

// ---- frame pacing + stats -------------------------------------------
// One tc_stats per pipeline, filled by pad probes on the streaming threads.
typedef struct {
	gint64 captured;   // buffers out of pipewiresrc (incl. keep-alive repeats)
	gint64 kept;       // buffers the pacer let through
	gint64 encoded;    // buffers out of the encoder
	gint64 enc_ns;     // summed encoder time (sink pad in -> src pad out)
	GstClockTime interval, min_gap, last_kept, last_slot;
	gint64 in_t[32]; guint in_head, in_tail; // FIFO of encoder entry times
} tc_stats;

// pace_probe keeps at most one frame per interval. It tolerates jitter
// (a frame counts if it is >= 3/4 interval after the last kept one), and
// snaps the kept frame's PTS onto a fixed interval grid so the TV sees an
// even 60 Hz cadence instead of compositor/arrival jitter.
static GstPadProbeReturn pace_probe(GstPad *pad, GstPadProbeInfo *info, gpointer ud) {
	tc_stats *st = ud;
	GstBuffer *b = GST_PAD_PROBE_INFO_BUFFER(info);
	st->captured++;
	GstClockTime pts = GST_BUFFER_PTS(b);
	if (st->interval == 0 || !GST_CLOCK_TIME_IS_VALID(pts)) { st->kept++; return GST_PAD_PROBE_OK; }
	if (GST_CLOCK_TIME_IS_VALID(st->last_kept) && pts < st->last_kept + st->min_gap)
		return GST_PAD_PROBE_DROP;
	GstClockTime slot = (pts + st->interval / 2) / st->interval;
	if (GST_CLOCK_TIME_IS_VALID(st->last_slot) && slot <= st->last_slot) slot = st->last_slot + 1;
	st->last_kept = pts;
	st->last_slot = slot;
	b = gst_buffer_make_writable(b);
	GST_BUFFER_PTS(b) = slot * st->interval;
	GST_BUFFER_DTS(b) = GST_CLOCK_TIME_NONE;
	GST_BUFFER_DURATION(b) = st->interval;
	GST_PAD_PROBE_INFO_DATA(info) = b;
	st->kept++;
	return GST_PAD_PROBE_OK;
}

static GstPadProbeReturn enc_in_probe(GstPad *pad, GstPadProbeInfo *info, gpointer ud) {
	tc_stats *st = ud;
	if (st->in_head - st->in_tail < 32) st->in_t[st->in_head++ & 31] = g_get_monotonic_time();
	return GST_PAD_PROBE_OK;
}

static GstPadProbeReturn enc_out_probe(GstPad *pad, GstPadProbeInfo *info, gpointer ud) {
	tc_stats *st = ud;
	// No B-frames, so output order = input order (NVENC rebases PTS by
	// 1000 h, so PTS cannot be used to pair them).
	if (st->in_tail != st->in_head) st->enc_ns += (g_get_monotonic_time() - st->in_t[st->in_tail++ & 31]) * 1000;
	st->encoded++;
	return GST_PAD_PROBE_OK;
}

static void probe_on(GstElement *p, const char *el, const char *pad, GstPadProbeCallback cb, tc_stats *st) {
	GstElement *e = gst_bin_get_by_name(GST_BIN(p), el);
	if (!e) return;
	GstPad *pd = gst_element_get_static_pad(e, pad);
	if (pd) { gst_pad_add_probe(pd, GST_PAD_PROBE_TYPE_BUFFER, cb, st, NULL); gst_object_unref(pd); }
	gst_object_unref(e);
}

// tc_probes attaches the pacer to "cap" and timing probes to "venc".
// fps <= 0 disables pacing (count only).
static tc_stats *tc_probes(GstElement *p, int fps) {
	tc_stats *st = g_new0(tc_stats, 1);
	st->interval = fps > 0 ? GST_SECOND / fps : 0;
	st->min_gap = st->interval * 3 / 4;
	st->last_kept = st->last_slot = GST_CLOCK_TIME_NONE;
	probe_on(p, "cap", "src", pace_probe, st);
	probe_on(p, "venc", "sink", enc_in_probe, st);
	probe_on(p, "venc", "src", enc_out_probe, st);
	return st;
}

static void tc_read_stats(tc_stats *st, gint64 *out) {
	out[0] = st->captured; out[1] = st->kept; out[2] = st->encoded; out[3] = st->enc_ns;
}

// tc_force_idr asks the element named "venc" for an IDR frame now.
static void tc_force_idr(GstElement *p) {
	GstElement *enc = gst_bin_get_by_name(GST_BIN(p), "venc");
	if (!enc) return;
	GstPad *src = gst_element_get_static_pad(enc, "src");
	if (src) {
		gst_pad_send_event(src, gst_video_event_new_upstream_force_key_unit(GST_CLOCK_TIME_NONE, TRUE, 0));
		gst_object_unref(src);
	}
	gst_object_unref(enc);
}
*/
import "C"

import (
	"errors"
	"sync"
	"time"
	"unsafe"
)

func init() { C.tc_init() }

func gstHas(name string) bool {
	cs := C.CString(name)
	defer C.free(unsafe.Pointer(cs))
	return C.tc_has(cs) == 1
}

// Pipeline wraps one running GStreamer pipeline.
type Pipeline struct {
	mu    sync.Mutex
	p     *C.GstElement
	stats *C.tc_stats
	done  chan error
}

// Stats are cumulative counters since the pipeline started.
type Stats struct {
	Captured, Kept, Encoded int64
	EncTime                 time.Duration
}

// StartPipeline parses and plays desc. Done() reports the first error or EOS.
// paceFPS > 0 limits the element named "cap" to that rate on an even grid.
func StartPipeline(desc string, paceFPS int) (*Pipeline, error) {
	cs := C.CString(desc)
	defer C.free(unsafe.Pointer(cs))
	var cerr *C.char
	p := C.tc_launch(cs, &cerr)
	if p == nil {
		defer C.g_free(C.gpointer(cerr))
		return nil, errors.New("gst parse: " + C.GoString(cerr))
	}
	pl := &Pipeline{p: p, done: make(chan error, 1)}
	pl.stats = C.tc_probes(p, C.int(paceFPS)) // freed with the process; ~600 B per run
	if C.tc_play(p) == 0 {
		C.tc_free(p)
		return nil, errors.New("gst: pipeline refused to start (see GST_DEBUG=3)")
	}
	go pl.watch()
	return pl, nil
}

func (pl *Pipeline) watch() {
	for {
		pl.mu.Lock()
		if pl.p == nil {
			pl.mu.Unlock()
			return
		}
		m := C.tc_wait(pl.p, 200)
		pl.mu.Unlock()
		if m != nil {
			pl.done <- errors.New(C.GoString(m))
			C.g_free(C.gpointer(m))
			return
		}
	}
}

func (pl *Pipeline) Done() <-chan error { return pl.done }

func (pl *Pipeline) Stats() Stats {
	var o [4]C.gint64
	C.tc_read_stats(pl.stats, &o[0])
	return Stats{int64(o[0]), int64(o[1]), int64(o[2]), time.Duration(o[3])}
}

func (pl *Pipeline) ForceIDR() {
	pl.mu.Lock()
	defer pl.mu.Unlock()
	if pl.p != nil {
		C.tc_force_idr(pl.p)
	}
}

func (pl *Pipeline) Stop() {
	pl.mu.Lock()
	defer pl.mu.Unlock()
	if pl.p != nil {
		C.tc_free(pl.p)
		pl.p = nil
	}
}
