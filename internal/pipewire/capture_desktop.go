//go:build desktop

package pipewire

// #cgo pkg-config: libpipewire-0.3
// #cgo LDFLAGS: -pthread
//
// #include <stdlib.h>
// #include <string.h>
// #include <errno.h>
// #include <unistd.h>
// #include <pthread.h>
// #include <time.h>
// #include <sys/mman.h>
// #include <pipewire/pipewire.h>
// #include <spa/param/video/format-utils.h>
// #include <spa/buffer/meta.h>
//
// // pw_capture owns the whole PipeWire client: a thread loop, the core
// // connected to the portal's private remote (via the fd D-Bus handed
// // us), and one video capture stream. The pw data thread copies each
// // new frame under a mutex; the Go side waits on the same mutex.
// typedef struct pw_capture {
//	struct pw_thread_loop *loop;
//	struct pw_context *context;
//	struct pw_core *core;
//	struct pw_stream *stream;
//	struct spa_hook core_listener;
//	struct spa_hook stream_listener;
//	int state;             // 0 negotiating, 1 ready, -1 failed
//	char error[256];
//	uint64_t serial;       // pipewire-serial target (portal v6+)
//	uint32_t node;         // node id target (older portals)
//	uint32_t width, height;
//	uint32_t format;       // enum spa_video_format
//	int bpp;
//	int started;           // the thread loop is running
//	pthread_mutex_t lock;
//	pthread_cond_t cond;
//	uint8_t *frame;        // latest copied frame, out_stride*out_height bytes
//	size_t frame_cap;
//	uint32_t out_width, out_height, out_stride;
//	int has_frame, has_new;
//	int64_t seq;
// } pw_capture;
//
// static void on_core_done(void *data, uint32_t id, int seq) {
//	pw_capture *c = data;
//	c->state = c->state == 0 ? 1 : c->state; // a sync round-tripped
//	(void)id; (void)seq;
//	pthread_cond_broadcast(&c->cond);
// }
//
// static const struct pw_core_events core_events = {
//	PW_VERSION_CORE_EVENTS,
//	.done = on_core_done,
// };
//
// static void on_state_changed(void *data, enum pw_stream_state old,
//		enum pw_stream_state state, const char *error) {
//	pw_capture *c = data;
//	(void)old;
//	if (state == PW_STREAM_STATE_ERROR) {
//		pthread_mutex_lock(&c->lock);
//		if (c->state >= 0)
//			c->state = -1;
//		snprintf(c->error, sizeof(c->error), "stream: %s",
//				error ? error : "unknown error");
//		pthread_cond_broadcast(&c->cond);
//		pthread_mutex_unlock(&c->lock);
//		return;
//	}
//	pthread_cond_broadcast(&c->cond);
// }
//
// // The negotiated format arrives before the first buffer; answer with
// // the buffers we can accept: raw memory (mmap'd by the stream),
// // a handful of them, nothing exotic.
// static void on_param_changed(void *data, uint32_t id, const struct spa_pod *param) {
//	pw_capture *c = data;
//	if (param == NULL || id != SPA_PARAM_Format)
//		return;
//	struct spa_video_info info = {0};
//	if (spa_format_video_parse(param, &info) < 0)
//		return;
//	if (info.media_type != SPA_MEDIA_TYPE_video ||
//	    info.media_subtype != SPA_MEDIA_SUBTYPE_raw)
//		return;
//	struct spa_video_info_raw *raw = &info.info.raw;
//	switch (raw->format) {
//	case SPA_VIDEO_FORMAT_BGRx:
//	case SPA_VIDEO_FORMAT_RGBx:
//	case SPA_VIDEO_FORMAT_BGRA:
//	case SPA_VIDEO_FORMAT_RGBA:
//	case SPA_VIDEO_FORMAT_xRGB:
//	case SPA_VIDEO_FORMAT_xBGR:
//	case SPA_VIDEO_FORMAT_ARGB:
//	case SPA_VIDEO_FORMAT_ABGR:
//		c->format = raw->format;
//		c->bpp = 4;
//		break;
//	case SPA_VIDEO_FORMAT_RGB:
//	case SPA_VIDEO_FORMAT_BGR:
//		// 24-bit packed RGB: what X11-backed portals (and SPA test
//		// sources) offer — refusing it once meant "no intersection
//		// with the source's formats" and a silent zero-frame stream
//		c->format = raw->format;
//		c->bpp = 3;
//		break;
//	default:
//		if (c->state >= 0)
//			c->state = -1;
//		snprintf(c->error, sizeof(c->error),
//				"unsupported pixel format %u", raw->format);
//		pthread_cond_broadcast(&c->cond);
//		return;
//	}
//	c->width = raw->size.width;
//	c->height = raw->size.height;
//
//	uint8_t pod_buf[1024];
//	struct spa_pod_builder b = SPA_POD_BUILDER_INIT(pod_buf, sizeof(pod_buf));
//	// Buffers count and dataType are CHOICE pods built with the push
//	// API: the CHOICE_RANGE_Int/CHOICE_FLAGS vararg macros segfault
//	// inside this SPA build's pod builder (reproduced in pure C), and
//	// a plain Int pod is NOT equivalent — the pod filter intersects
//	// two plain Ints only on EXACT equality, so a fixed count of 8
//	// can never match kwin's 2..4 range, and a fixed MemPtr|MemFd
//	// mask ANDs to zero against kwin's DmaBuf-only mask on every GPU
//	// desktop: the v0.2.11 "stream failed" class, root-caused from
//	// kwin 6.3.6's own negotiation code. CHOICE_RANGE(4,2,4) matches
//	// kwin's own offer; the flags mask ANDs to whatever both sides
//	// can do, DmaBuf included.
//	struct spa_pod_frame fb, fc;
//	spa_pod_builder_push_object(&b, &fb, SPA_TYPE_OBJECT_ParamBuffers,
//			SPA_PARAM_Buffers);
//	spa_pod_builder_prop(&b, SPA_PARAM_BUFFERS_buffers, 0);
//	spa_pod_builder_push_choice(&b, &fc, SPA_CHOICE_Range, 0);
//	spa_pod_builder_int(&b, 4); // default
//	spa_pod_builder_int(&b, 2); // min
//	spa_pod_builder_int(&b, 4); // max
//	spa_pod_builder_pop(&b, &fc);
//	spa_pod_builder_prop(&b, SPA_PARAM_BUFFERS_dataType, 0);
//	spa_pod_builder_push_choice(&b, &fc, SPA_CHOICE_Flags, 0);
//	spa_pod_builder_int(&b, (1 << SPA_DATA_MemPtr) |
//			      (1 << SPA_DATA_MemFd) |
//			      (1 << SPA_DATA_DmaBuf));
//	spa_pod_builder_pop(&b, &fc);
//	const struct spa_pod *params[1] = {
//		spa_pod_builder_pop(&b, &fb) };
//	pw_stream_update_params(c->stream, params, 1);
// }
//
// static void on_process(void *data) {
//	pw_capture *c = data;
//	struct pw_buffer *b = pw_stream_dequeue_buffer(c->stream);
//	if (b == NULL)
//		return;
//	struct spa_buffer *buf = b->buffer;
//	if (buf->n_datas >= 1 && c->bpp > 0) {
//		struct spa_data *d = &buf->datas[0];
//		// kwin's screencast buffers arrive as an fd with data NULL
//		// (kwin sets only SPA_DATA_FLAG_READWRITE, not MAPPABLE, so
//		// pipewire's MAP_BUFFERS maps nothing): dmabuf on GPU
//		// desktops, memfd otherwise. Map it ourselves — PROT_READ,
//		// page-aligned like pipewire's own map_data — and unmap
//		// after the copy.
//		uint8_t *mm = NULL;
//		size_t mm_len = 0;
//		const uint8_t *src = d->data;
//		if (src == NULL && d->fd >= 0) {
//			long pg = sysconf(_SC_PAGESIZE);
//			size_t mapoff = d->mapoffset & ~((size_t)pg - 1);
//			size_t mlen = (d->mapoffset - mapoff) + d->maxsize;
//			mm_len = (mlen + (size_t)pg - 1) & ~((size_t)pg - 1);
//			mm = mmap(NULL, mm_len, PROT_READ, MAP_SHARED,
//					d->fd, (off_t)mapoff);
//			if (mm == MAP_FAILED) {
//				pthread_mutex_lock(&c->lock);
//				if (c->state >= 0)
//					c->state = -1;
//				snprintf(c->error, sizeof(c->error),
//					"buffer fd not mappable: %s",
//					strerror(errno));
//				pthread_mutex_unlock(&c->lock);
//				pthread_cond_broadcast(&c->cond);
//				pw_stream_queue_buffer(c->stream, b);
//				return;
//			}
//			src = mm + (d->mapoffset - mapoff);
//		}
//		if (src != NULL) {
//			uint32_t src_stride = d->chunk->stride;
//			uint32_t w = c->width, h = c->height, x0 = 0, y0 = 0;
//			// mutter pads its buffers; the VideoCrop meta carries
//			// the region that actually holds the picture
//			struct spa_meta_region *crop =
//				spa_buffer_find_meta_data(buf,
//					SPA_META_VideoCrop, sizeof(*crop));
//			if (crop != NULL && crop->region.size.width > 0 &&
//			    crop->region.size.width <= c->width &&
//			    crop->region.size.height <= c->height) {
//				x0 = crop->region.position.x;
//				y0 = crop->region.position.y;
//				w = crop->region.size.width;
//				h = crop->region.size.height;
//			}
//			if (src_stride == 0)
//				src_stride = w * c->bpp;
//			size_t dst_stride = (size_t)w * c->bpp;
//			size_t need = dst_stride * h;
//			pthread_mutex_lock(&c->lock);
//			if (c->frame_cap < need) {
//				free(c->frame);
//				c->frame = malloc(need);
//				c->frame_cap = c->frame ? need : 0;
//			}
//			if (c->frame != NULL) {
//				const uint8_t *s = src +
//					(size_t)y0 * src_stride +
//					(size_t)x0 * c->bpp;
//				for (uint32_t row = 0; row < h; row++)
//					memcpy(c->frame + row * dst_stride,
//					       s + (size_t)row * src_stride,
//					       dst_stride);
//				c->out_width = w; c->out_height = h;
//				c->out_stride = dst_stride;
//				c->has_frame = 1; c->has_new = 1; c->seq++;
//				if (c->state == 0)
//					c->state = 1;
//			}
//			pthread_mutex_unlock(&c->lock);
//			pthread_cond_broadcast(&c->cond);
//		}
//		if (mm != NULL)
//			munmap(mm, mm_len);
//	}
//	pw_stream_queue_buffer(c->stream, b);
// }
//
// static const struct pw_stream_events stream_events = {
//	PW_VERSION_STREAM_EVENTS,
//	.state_changed = on_state_changed,
//	.param_changed = on_param_changed,
//	.process = on_process,
// };
//
// // pw_capture_new takes ownership of fd (pw_context_connect_fd
// // closes it on disconnect or error).
// static pw_capture *pw_capture_new(int fd, uint64_t serial, uint32_t node,
//		int use_serial, char *err, size_t errlen) {
//	pw_capture *c = calloc(1, sizeof(*c));
//	if (c == NULL)
//		return NULL;
//	c->serial = serial;
//	c->node = node;
//	pthread_mutex_init(&c->lock, NULL);
//	pthread_cond_init(&c->cond, NULL);
//	c->loop = pw_thread_loop_new("wingtip-pw", NULL);
//	c->context = pw_context_new(pw_thread_loop_get_loop(c->loop), NULL, 0);
//	if (c->loop == NULL || c->context == NULL) {
//		snprintf(err, errlen, "pipewire: cannot create context");
//		goto fail;
//	}
//	if (pw_thread_loop_start(c->loop) < 0) {
//		snprintf(err, errlen, "pipewire: cannot start loop");
//		goto fail;
//	}
//	c->started = 1;
//	pw_thread_loop_lock(c->loop);
//	c->core = pw_context_connect_fd(c->context, fd, NULL, 0);
//	if (c->core == NULL) {
//		int e = errno;
//		pw_thread_loop_unlock(c->loop);
//		snprintf(err, errlen, "pipewire: connect fd: %s", strerror(e));
//		goto fail;
//	}
//	pw_core_add_listener(c->core, &c->core_listener, &core_events, c);
//
//	struct pw_properties *props = pw_properties_new(
//			PW_KEY_MEDIA_TYPE, "Video",
//			PW_KEY_MEDIA_CATEGORY, "Capture",
//			PW_KEY_MEDIA_ROLE, "Screen",
//			NULL);
//	if (props == NULL) {
//		pw_thread_loop_unlock(c->loop);
//		snprintf(err, errlen, "pipewire: out of memory");
//		goto fail;
//	}
//	// Target the portal's stream. The SERIAL path uses TARGET_OBJECT
//	// (matches by object.serial — portal v6+). The NODE-ID path passes
//	// the id as pw_stream_connect's target argument: the deprecated
//	// node.target property is ignored by modern servers, and
//	// TARGET_OBJECT matches by NAME or serial, never a numeric id — a
//	// pre-v6 portal (only node ids) once produced an autoconnect with
//	// no target: the link was never created and the stream sat
//	// suspended with zero frames forever.
//	if (use_serial && serial > 0)
//		pw_properties_setf(props, PW_KEY_TARGET_OBJECT, "%llu",
//				(unsigned long long)serial);
//
//	c->stream = pw_stream_new(c->core, "wingtip", props);
//	if (c->stream == NULL) {
//		pw_thread_loop_unlock(c->loop);
//		snprintf(err, errlen, "pipewire: cannot create stream");
//		goto fail;
//	}
//	// pw_stream_new_simple would bind to the context's default core;
//	// the portal remote lives on the fd-connected one
//	pw_stream_add_listener(c->stream, &c->stream_listener, &stream_events, c);
//	// Send OUR format filter on connect. Real portal backends fix a
//	// format themselves, but the protocol equally allows sources that
//	// only ENUMERATE formats — with no filter from either side the
//	// negotiation never completes and the stream sits suspended with
//	// zero frames forever. A raw-video EnumFormat (the four packings
//	// the converter handles, any size) completes the handshake either
//	// way.
//	uint8_t pod_buf[1024];
//	struct spa_pod_builder pb = SPA_POD_BUILDER_INIT(pod_buf, sizeof(pod_buf));
//	struct spa_pod *fmt_pod = spa_pod_builder_add_object(&pb,
//			SPA_TYPE_OBJECT_Format, SPA_PARAM_EnumFormat,
//			SPA_FORMAT_mediaType,    SPA_POD_Id(SPA_MEDIA_TYPE_video),
//			SPA_FORMAT_mediaSubtype, SPA_POD_Id(SPA_MEDIA_SUBTYPE_raw),
//			SPA_FORMAT_VIDEO_format, SPA_POD_CHOICE_ENUM_Id(11,
//					SPA_VIDEO_FORMAT_BGRx, SPA_VIDEO_FORMAT_BGRx,
//					SPA_VIDEO_FORMAT_RGBx, SPA_VIDEO_FORMAT_BGRA,
//					SPA_VIDEO_FORMAT_RGBA, SPA_VIDEO_FORMAT_RGB,
//					SPA_VIDEO_FORMAT_BGR, SPA_VIDEO_FORMAT_xRGB,
//					SPA_VIDEO_FORMAT_xBGR, SPA_VIDEO_FORMAT_ARGB,
//					SPA_VIDEO_FORMAT_ABGR),
//			0);
//	const struct spa_pod *connect_params[1] = { fmt_pod };
//	if (pw_stream_connect(c->stream, PW_DIRECTION_INPUT,
//			use_serial ? PW_ID_ANY : node,
//			PW_STREAM_FLAG_AUTOCONNECT |
//			PW_STREAM_FLAG_MAP_BUFFERS, connect_params, 1) < 0) {
//		pw_thread_loop_unlock(c->loop);
//		snprintf(err, errlen, "pipewire: cannot connect stream");
//		goto fail;
//	}
//	pw_core_sync(c->core, 0, 0);
//	pw_thread_loop_unlock(c->loop);
//	return c;
//
// fail:
//	if (c->started)
//		pw_thread_loop_lock(c->loop);
//	if (c->stream != NULL)
//		pw_stream_destroy(c->stream);
//	if (c->core != NULL)
//		pw_core_disconnect(c->core);
//	if (c->started) {
//		pw_thread_loop_unlock(c->loop);
//		pw_thread_loop_stop(c->loop);
//	}
//	if (c->context != NULL)
//		pw_context_destroy(c->context);
//	if (c->loop != NULL)
//		pw_thread_loop_destroy(c->loop);
//	free(c->frame);
//	pthread_mutex_destroy(&c->lock);
//	pthread_cond_destroy(&c->cond);
//	free(c);
//	return NULL;
// }
//
// // pw_capture_grab waits up to timeout_ms for a fresh frame and
// // copies it out. 0 = copied (fresh or stale on timeout), 1 = no frame
// // at all yet, 2 = outlen too small (w/h/stride still filled so the
// // caller can size up), -1 = the stream failed.
// static int pw_capture_grab(pw_capture *c, uint8_t *out, size_t outlen,
//		uint32_t *w, uint32_t *h, uint32_t *stride, uint32_t *format,
//		int timeout_ms) {
//	struct timespec deadline;
//	clock_gettime(CLOCK_REALTIME, &deadline);
//	deadline.tv_sec += timeout_ms / 1000;
//	deadline.tv_nsec += (long)(timeout_ms % 1000) * 1000000L;
//	if (deadline.tv_nsec >= 1000000000L) {
//		deadline.tv_sec++;
//		deadline.tv_nsec -= 1000000000L;
//	}
//	pthread_mutex_lock(&c->lock);
//	while (!c->has_new) {
//		if (c->state < 0) {
//			// c->error already holds the REAL reason from
//			// on_state_changed ("stream: <server message>") or
//			// on_param_changed ("unsupported pixel format N") —
//			// overwriting it here once turned every negotiation
//			// failure into an undiagnosable "stream failed" and
//			// cost a whole debugging round on a real desktop
//			pthread_mutex_unlock(&c->lock);
//			return -1;
//		}
//		if (pthread_cond_timedwait(&c->cond, &c->lock, &deadline) == ETIMEDOUT)
//			break;
//	}
//	if (c->state < 0) {
//		pthread_mutex_unlock(&c->lock);
//		return -1;
//	}
//	*w = c->out_width; *h = c->out_height;
//	*stride = c->out_stride; *format = c->format;
//	if (!c->has_frame || c->frame == NULL) {
//		pthread_mutex_unlock(&c->lock);
//		return 1;
//	}
//	size_t need = (size_t)c->out_stride * c->out_height;
//	if (outlen < need) {
//		pthread_mutex_unlock(&c->lock);
//		return 2;
//	}
//	memcpy(out, c->frame, need);
//	c->has_new = 0;
//	pthread_mutex_unlock(&c->lock);
//	return 0;
// }
//
// static const char *pw_capture_error(pw_capture *c) {
//	return c->error;
// }
//
// // pw_capture_wait_ready waits (bounded) for the negotiation to leave
// // the CONNECTING state: PAUSED/STREAMING means format and buffers are
// // agreed, ERROR carries the server's real reason. Returns 0 ready,
// // 1 still negotiating at the deadline, -1 failed (c->error says why).
// // A consumer that skips this reports "connected" at startup and then
// // dies at the first grab with a useless "stream failed" — the exact
// // v0.2.11 field report.
// static int pw_capture_wait_ready(pw_capture *c, int timeout_ms) {
//	struct timespec deadline;
//	clock_gettime(CLOCK_REALTIME, &deadline);
//	deadline.tv_sec += timeout_ms / 1000;
//	deadline.tv_nsec += (long)(timeout_ms % 1000) * 1000000L;
//	if (deadline.tv_nsec >= 1000000000) {
//		deadline.tv_sec++;
//		deadline.tv_nsec -= 1000000000;
//	}
//	for (;;) {
//		const char *err = NULL;
//		enum pw_stream_state st =
//			pw_stream_get_state(c->stream, &err);
//		if (st == PW_STREAM_STATE_ERROR) {
//			pthread_mutex_lock(&c->lock);
//			if (c->state >= 0)
//				c->state = -1;
//			snprintf(c->error, sizeof(c->error), "stream: %s",
//					err ? err : "unknown error");
//			pthread_mutex_unlock(&c->lock);
//			return -1;
//		}
//		if (st == PW_STREAM_STATE_PAUSED ||
//		    st == PW_STREAM_STATE_STREAMING)
//			return 0;
//		struct timespec now;
//		clock_gettime(CLOCK_REALTIME, &now);
//		if (now.tv_sec > deadline.tv_sec ||
//		    (now.tv_sec == deadline.tv_sec &&
//		     now.tv_nsec > deadline.tv_nsec))
//			return 1;
//		usleep(20000);
//	}
// }
//
// static void pw_capture_free(pw_capture *c) {
//	if (c == NULL)
//		return;
//	if (c->loop != NULL)
//		pw_thread_loop_lock(c->loop);
//	if (c->stream != NULL)
//		pw_stream_destroy(c->stream);
//	if (c->core != NULL)
//		pw_core_disconnect(c->core);
//	if (c->loop != NULL) {
//		pw_thread_loop_unlock(c->loop);
//		pw_thread_loop_stop(c->loop);
//	}
//	if (c->context != NULL)
//		pw_context_destroy(c->context);
//	if (c->loop != NULL)
//		pw_thread_loop_destroy(c->loop);
//	free(c->frame);
//	pthread_mutex_destroy(&c->lock);
//	pthread_cond_destroy(&c->cond);
//	free(c);
// }
import "C"

import (
	"context"
	"errors"
	"fmt"
	"image"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/exec-architect0/wingtip/internal/agent"
)

var pwInitOnce sync.Once

// Capture is a portal ScreenCast stream captured over PipeWire; it
// implements agent.Capturer. Only in the desktop build.
type Capture struct {
	c *C.pw_capture

	buf      []byte
	w, h     int
	stride   int
	format   uint32
	gotFrame atomic.Bool
	closeOne sync.Once

	// opMu serializes the grab loop against Close: an in-flight
	// pw_capture_grab must never race pw_capture_free (a NULL/in-use pointer in the cgo call once segfaulted the exit path)
	opMu   sync.Mutex
	closed atomic.Bool

	// dead is set when a grab missed its HARD deadline: the grab's own
	// timeout runs on the stream's data loop, and a source whose data
	// loop died (an SPA teardown assertion, a compositor restart, a
	// monitor replug) never fires it — the cgo call then parks FOREVER
	// and the agent reads it as thinking forever. A poisoned capture
	// fails every later grab fast so the task fails honestly.
	dead atomic.Pointer[error]

	// grabHook replaces the cgo grab under test (nil in production).
	grabHook func() (*agent.Frame, error)
}

// the hard bounds around one grab. Package vars so the deadline test
// can shorten them; a healthy grab is far under either bound.
var (
	hardGrabBound  = 5 * time.Second  // after the first frame
	firstGrabBound = 15 * time.Second // first frame: slow negotiation is legal
)

// New connects to the portal's private PipeWire remote on fd (from
// portal.Actor.OpenPipeWireRemote) and captures the stream targeted by
// serial when nonzero, else by node id. The fd is duped first: PipeWire
// owns and closes the duplicate, the caller keeps theirs.
func New(fd uintptr, serial uint64, node uint32) (*Capture, error) {
	if serial == 0 && node == 0 {
		return nil, errors.New("pipewire: no stream target")
	}
	pwInitOnce.Do(func() { C.pw_init(nil, nil) })

	dup := C.dup((C.int)(fd))
	if dup < 0 {
		return nil, errors.New("pipewire: fd not usable")
	}

	useSerial := 0
	if serial != 0 {
		useSerial = 1
	}
	var errbuf [256]C.char
	c := C.pw_capture_new(dup, C.uint64_t(serial), C.uint32_t(node),
		C.int(useSerial), &errbuf[0], C.size_t(len(errbuf)))
	if c == nil {
		return nil, errors.New(C.GoString(&errbuf[0]))
	}
	// fail LOUD and EARLY when negotiation breaks: without this the
	// startup log claims "portal stream connected" the instant the
	// connect request is sent and the real failure surfaces minutes
	// later as "capture failed 3 times". 3s is generous for a healthy
	// link (format+buffers complete in well under a second) and short
	// enough to feel instant at startup; still-negotiating at the
	// deadline is not an error (a slow session manager can finish
	// later — the grab handles the wait).
	switch C.pw_capture_wait_ready(c, 3000) {
	case -1:
		msg := C.GoString(C.pw_capture_error(c))
		C.pw_capture_free(c)
		return nil, fmt.Errorf("pipewire: %s", msg)
	}
	return &Capture{c: c}, nil
}

// Capture returns the latest frame from the stream, waiting briefly
// for a fresh one; a static screen keeps the last frame.
func (cap *Capture) Capture(ctx context.Context) (*agent.Frame, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p := cap.dead.Load(); p != nil {
		return nil, *p
	}
	// hard deadline around the cgo grab. The grab's own timeout (10 s
	// for the first frame, 400 ms after) is armed on the stream's data
	// loop — which is exactly what dies when a source goes dead — so a
	// dead source never times out and the call parks forever. Bound it
	// here: a healthy grab is far under the bound, a dead one gets
	// poisoned and every later capture fails fast.
	hard := hardGrabBound
	if !cap.gotFrame.Load() {
		hard = firstGrabBound // first frame: slow negotiation is legal
	}
	if !cap.opMu.TryLock() {
		// the previous grab is still parked in cgo (or a concurrent
		// caller): never queue behind a possibly-dead grab
		return nil, errors.New("pipewire: the previous grab never returned (the source appears dead)")
	}
	type grabResult struct {
		f   *agent.Frame
		err error
	}
	ch := make(chan grabResult, 1)
	go func() {
		defer cap.opMu.Unlock()
		f, err := cap.grabOnce()
		select {
		case ch <- grabResult{f, err}:
		default:
		}
	}()
	select {
	case r := <-ch:
		if r.err == nil {
			cap.gotFrame.Store(true)
		}
		return r.f, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(hard):
		reason := errors.New("pipewire: the screen source stopped delivering frames (the grab deadline was missed — the source died mid-stream); restart the screen session or relaunch wingtip")
		cap.dead.Store(&reason)
		return nil, reason
	}
}

// grabOnce is one bounded grab attempt series — the pre-deadline body
// of Capture. Runs on a helper goroutine; it may park forever on a
// dead source, which is why Capture wraps it in a hard deadline.
func (cap *Capture) grabOnce() (*agent.Frame, error) {
	if cap.grabHook != nil {
		return cap.grabHook() // test injection: no cgo involved
	}
	// first frame: negotiation can take seconds; after that, a static
	// screen produces no buffers at all, so fall back to the last frame
	timeout := 10000
	if cap.gotFrame.Load() {
		timeout = 400
	}
	if cap.buf == nil {
		cap.buf = make([]byte, 1<<20)
	}
	for attempt := 0; attempt < 3; attempt++ {
		if cap.closed.Load() {
			return nil, errors.New("pipewire: stream closed")
		}
		var w, h, stride, format C.uint32_t
		rc := C.pw_capture_grab(cap.c, (*C.uint8_t)(unsafe.Pointer(&cap.buf[0])),
			C.size_t(len(cap.buf)), &w, &h, &stride, &format, C.int(timeout))
		switch rc {
		case 0:
			cap.w, cap.h, cap.stride, cap.format = int(w), int(h), int(stride), uint32(format)
			return cap.frame()
		case 2: // renegotiated larger: grow and retry
			need := int(stride) * int(h)
			if need <= 0 {
				return nil, errors.New("pipewire: zero-sized frame")
			}
			cap.buf = make([]byte, need)
			timeout = 400 // the frame is already there; just resize
			continue
		case 1:
			return nil, errors.New("pipewire: stream produced no frame")
		default:
			return nil, fmt.Errorf("pipewire: %s", C.GoString(C.pw_capture_error(cap.c)))
		}
	}
	return nil, errors.New("pipewire: frame size kept changing")
}

// frame converts the grabbed raw buffer into an agent.Frame.
func (cap *Capture) frame() (*agent.Frame, error) {
	if !supportedFormat(cap.format) {
		return nil, fmt.Errorf("pipewire: cannot convert format %d", cap.format)
	}
	var img *image.RGBA
	switch cap.format {
	case spaVideoRGB, spaVideoBGR:
		img = pack24ToRGBA(cap.buf, cap.w, cap.h, cap.stride, cap.format == spaVideoBGR)
	default:
		img = pack32ToRGBA(cap.buf, cap.w, cap.h, cap.stride, cap.format)
	}
	return &agent.Frame{Image: img, W: cap.w, H: cap.h, When: time.Now()}, nil
}

// Size returns the negotiated frame geometry (0,0 before the first
// frame).
func (cap *Capture) Size() (int, int) {
	return cap.w, cap.h
}

// Close tears the stream and connection down.
func (cap *Capture) Close() {
	cap.closeOne.Do(func() {
		// mark closed FIRST so a grab that starts later never touches
		// the freed pointer, and never block on a parked grab: a dead
		// source's grab never returns, and an exit that waits for it
		// would hang the process. When the lock is held the free is
		// skipped entirely — the stream leaks (the capture is poisoned
		// anyway) but nothing races pw_capture_free.
		cap.closed.Store(true)
		if !cap.opMu.TryLock() {
			return
		}
		defer cap.opMu.Unlock()
		C.pw_capture_free(cap.c)
		cap.c = nil
	})
}

// pack24ToRGBA converts a packed 24-bit RGB/BGR frame (3 bytes per
// pixel, stride-padded rows) into an RGBA image — the format X11-backed
// portals and SPA video sources negotiate.
func pack24ToRGBA(pix []byte, w, h, stride int, bgr bool) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for row := 0; row < h; row++ {
		src := row * stride
		dst := row * img.Stride
		if src+3*w > len(pix) {
			break
		}
		for col := 0; col < w; col++ {
			s := src + col*3
			r, g, b := pix[s], pix[s+1], pix[s+2]
			if bgr {
				r, g, b = pix[s+2], pix[s+1], pix[s]
			}
			img.Pix[dst], img.Pix[dst+1], img.Pix[dst+2], img.Pix[dst+3] = r, g, b, 0xff
			dst += 4
		}
	}
	return img
}
