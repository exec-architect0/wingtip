//go:build desktop

// Command kwinmock-src is a PipeWire video source that replicates KDE
// kwin 6.3.6's screencast negotiation exactly — built from kwin's own
// source (src/plugins/screencast/screencaststream.cpp, 6.3.6), because
// that negotiation broke wingtip on every real-GPU desktop:
//
//   - the EnumFormat offering puts a DMA-BUF pod FIRST: the format with
//     a modifier CHOICE flagged MANDATORY|DONT_FIXATE, so the modifier
//     survives the consumer's format fixation;
//   - a plain shm format WITHOUT modifiers is offered only as the last
//     alternative;
//   - when the negotiated Format carries a modifier property, kwin
//     advertises Buffers params whose dataType is DmaBuf ONLY (the memfd
//     branch is unreachable on any machine that can allocate a dmabuf);
//   - the buffers it allocates carry an fd with the data pointer NULL
//     and only SPA_DATA_FLAG_READWRITE (pipewire maps nothing: the
//     consumer must mmap the fd itself).
//
// A consumer that answers with dataType MemPtr|MemFd only — as wingtip
// did before v0.2.12 — has no intersection with the DmaBuf-only Buffers
// params: the link dies and the stream errors with a generic message.
// This source reproduces that failure deterministically, on machines
// without a GPU, and pins the fixed behavior forever.
//
// The frame content is the SMPTE color bars with known channel values,
// so a capture test can verify byte order, not just "some pixels".
//
//	WINGTIP_KWINMOCK_MODE=dmabuf|memfd  which negotiation branch to run
//	                                    (dmabuf: kwin on a GPU desktop)
//	WINGTIP_KWINMOCK_SIZE=WxH          stream size (default 640x480)
//
// Prints KWINMOCK_NODE=<id> once the node is bound.
package main

// #cgo pkg-config: libpipewire-0.3
// #cgo LDFLAGS: -pthread
//
// #define _GNU_SOURCE
// #include <stdlib.h>
// #include <string.h>
// #include <unistd.h>
// #include <errno.h>
// #include <fcntl.h>
// #include <pthread.h>
// #include <time.h>
// #include <sys/mman.h>
// #include <pipewire/pipewire.h>
// #include <spa/param/video/format-utils.h>
// #include <spa/param/video/raw.h>
//
// typedef struct mock {
//	struct pw_thread_loop *loop;
//	struct pw_context *context;
//	struct pw_core *core;
//	struct pw_stream *stream;
//	struct spa_hook listener;
//	int dmabuf;         // 1 = run kwin's GPU branch
//	int use_dmabuf;     // what the negotiated buffers carry
//	uint32_t fmt, w, h, stride;
//	uint64_t modifier;
//	char error[256];
// } mock;
//
// static void on_state(void *data, enum pw_stream_state old,
//		enum pw_stream_state st, const char *err) {
//	mock *m = data;
//	(void)old;
//	if (st == PW_STREAM_STATE_ERROR)
//		snprintf(m->error, sizeof(m->error), "state: %s",
//			err ? err : "?");
// }
//
// // kwin's buildFormat: the format pod with size, framerate and, for
// // the dmabuf pods, the modifier CHOICE (first value preferred).
// static struct spa_pod *build_format(struct spa_pod_builder *b,
//		uint32_t fmt, uint32_t w, uint32_t h,
//		const uint64_t *mods, int nmods, int modflags) {
//	struct spa_pod_frame f[2];
//	spa_pod_builder_push_object(b, &f[0], SPA_TYPE_OBJECT_Format,
//			SPA_PARAM_EnumFormat);
//	spa_pod_builder_prop(b, SPA_FORMAT_mediaType, 0);
//	spa_pod_builder_id(b, SPA_MEDIA_TYPE_video);
//	spa_pod_builder_prop(b, SPA_FORMAT_mediaSubtype, 0);
//	spa_pod_builder_id(b, SPA_MEDIA_SUBTYPE_raw);
//	struct spa_rectangle sz = SPA_RECTANGLE(w, h);
//	spa_pod_builder_add(b, SPA_FORMAT_VIDEO_size,
//			SPA_POD_Rectangle(&sz), 0);
//	struct spa_fraction fr = SPA_FRACTION(0, 1);
//	spa_pod_builder_add(b, SPA_FORMAT_VIDEO_framerate,
//			SPA_POD_Fraction(&fr), 0);
//	spa_pod_builder_prop(b, SPA_FORMAT_VIDEO_format, 0);
//	if (fmt == SPA_VIDEO_FORMAT_BGRA) {
//		// kwin announces the format without alpha as an alternative
//		spa_pod_builder_push_choice(b, &f[1], SPA_CHOICE_Enum, 0);
//		spa_pod_builder_id(b, fmt);
//		spa_pod_builder_id(b, fmt);
//		spa_pod_builder_id(b, SPA_VIDEO_FORMAT_BGRx);
//		spa_pod_builder_pop(b, &f[1]);
//	} else {
//		spa_pod_builder_id(b, fmt);
//	}
//	if (nmods > 0) {
//		spa_pod_builder_prop(b, SPA_FORMAT_VIDEO_modifier, modflags);
//		spa_pod_builder_push_choice(b, &f[1], SPA_CHOICE_Enum, 0);
//		for (int i = 0; i < nmods; i++) {
//			spa_pod_builder_long(b, mods[i]);
//			if (i == 0)
//				spa_pod_builder_long(b, mods[i]);
//		}
//		spa_pod_builder_pop(b, &f[1]);
//	}
//	return spa_pod_builder_pop(b, &f[0]);
// }
//
// // kwin's newStreamParams: the producer advertises its Buffers params.
// // On the dmabuf branch the dataType is DmaBuf ONLY.
// static void update_buffers(mock *m, int datatype) {
//	uint8_t buf[1024];
//	struct spa_pod_builder b = SPA_POD_BUILDER_INIT(buf, sizeof(buf));
//	const struct spa_pod *params[1] = {
//		spa_pod_builder_add_object(&b,
//			SPA_TYPE_OBJECT_ParamBuffers, SPA_PARAM_Buffers,
//			SPA_PARAM_BUFFERS_buffers, SPA_POD_Int(3),
//			SPA_PARAM_BUFFERS_dataType, SPA_POD_Int(datatype),
//			SPA_PARAM_BUFFERS_blocks, SPA_POD_Int(1),
//			SPA_PARAM_BUFFERS_size,
//				SPA_POD_Int(m->stride * (int)m->h),
//			SPA_PARAM_BUFFERS_stride, SPA_POD_Int(m->stride),
//			SPA_PARAM_BUFFERS_align, SPA_POD_Int(16), 0),
//	};
//	pw_stream_update_params(m->stream, params, 1);
// }
//
// static void on_param(void *data, uint32_t id, const struct spa_pod *param) {
//	mock *m = data;
//	if (param == NULL || id != SPA_PARAM_Format)
//		return;
//	struct spa_video_info info = {0};
//	if (spa_format_video_parse(param, &info) < 0)
//		return;
//	if (info.media_type != SPA_MEDIA_TYPE_video ||
//	    info.media_subtype != SPA_MEDIA_SUBTYPE_raw)
//		return;
//	m->fmt = info.info.raw.format;
//	m->w = info.info.raw.size.width;
//	m->h = info.info.raw.size.height;
//	m->stride = m->w * 4;
//
//	const struct spa_pod_prop *mod = spa_pod_find_prop(param, NULL,
//			SPA_FORMAT_VIDEO_modifier);
//	if (mod != NULL && m->dmabuf) {
//		// kwin: modifiers arrived — pick the preferred (first)
//		// one, re-offer the format fixated MANDATORY, then
//		// advertise DmaBuf-ONLY buffers: exactly what a GPU
//		// desktop gets.
//		uint32_t nv = 0, choice = 0;
//		const void *vals = spa_pod_get_values(
//				(const struct spa_pod *)&mod->value,
//				&nv, &choice);
//		const uint64_t *lvals = (const uint64_t *)vals;
//		uint64_t chosen = (lvals && nv > 0) ? lvals[0] : 0;
//		m->modifier = chosen;
//		uint8_t buf[2048];
//		struct spa_pod_builder b =
//			SPA_POD_BUILDER_INIT(buf, sizeof(buf));
//		const struct spa_pod *params[1] = {
//			build_format(&b, m->fmt, m->w, m->h,
//				(const uint64_t *)&chosen, 1,
//				SPA_POD_PROP_FLAG_MANDATORY),
//		};
//		pw_stream_update_params(m->stream, params, 1);
//		update_buffers(m, 1 << SPA_DATA_DmaBuf);
//		m->use_dmabuf = 1;
//	} else {
//		update_buffers(m, 1 << SPA_DATA_MemFd);
//		m->use_dmabuf = 0;
//	}
// }
//
// // fill_bars writes the SMPTE top-strip colors in the format's exact
// // MEMORY byte order (the names are memory order — proven against the
// // real videotestsrc with the SMPTE probe in internal/e2ewayland).
// static void fill_bars(uint8_t *px, uint32_t w, uint32_t h,
//		uint32_t stride, uint32_t fmt) {
//	static const uint8_t bars[7][3] = {
//		{191,191,191}, {191,191,0}, {0,191,191}, {0,191,0},
//		{191,0,191}, {191,0,0}, {0,0,191},
//	};
//	for (uint32_t y = 0; y < h; y++) {
//		for (uint32_t x = 0; x < w; x++) {
//			int bar = (int)(x * 7 / w);
//			uint8_t r = bars[bar][0], g = bars[bar][1], b = bars[bar][2];
//			uint8_t *p = px + (size_t)y * stride + (size_t)x * 4;
//			switch (fmt) {
//			case SPA_VIDEO_FORMAT_BGRx: // memory B G R X
//				p[0]=b; p[1]=g; p[2]=r; p[3]=0xff; break;
//			case SPA_VIDEO_FORMAT_BGRA: // memory B G R A
//				p[0]=b; p[1]=g; p[2]=r; p[3]=0xff; break;
//			case SPA_VIDEO_FORMAT_RGBx: // memory R G B X
//				p[0]=r; p[1]=g; p[2]=b; p[3]=0xff; break;
//			case SPA_VIDEO_FORMAT_RGBA:
//				p[0]=r; p[1]=g; p[2]=b; p[3]=0xff; break;
//			default:
//				p[0]=b; p[1]=g; p[2]=r; p[3]=0xff; break;
//			}
//		}
//	}
// }
//
// static void render(mock *m, struct spa_data *d) {
//	// kwin never maps its buffers into data; the producer (and the
//	// consumer) mmap the fd. A temp mapping fills the frame.
//	size_t len = d->mapoffset + d->maxsize;
//	void *mm = mmap(NULL, len, PROT_READ|PROT_WRITE,
//			MAP_SHARED, d->fd, 0);
//	if (mm == MAP_FAILED)
//		return;
//	fill_bars((uint8_t *)mm + d->mapoffset, m->w, m->h,
//			d->chunk->stride ? d->chunk->stride : m->stride, m->fmt);
//	munmap(mm, len);
// }
//
// static void push_frame(mock *m) {
//	// kwin renders from its own QTimer (record -> queue): the queue
//	// drives the cycle (pw_stream_trigger_process is the modern form)
//	struct pw_buffer *b = pw_stream_dequeue_buffer(m->stream);
//	if (b == NULL || b->buffer->n_datas < 1)
//		return;
//	struct spa_data *d = &b->buffer->datas[0];
//	if (d->fd >= 0)
//		render(m, d);
//	d->chunk->offset = 0;
//	d->chunk->size = m->stride * m->h;
//	d->chunk->stride = m->stride;
//	pw_stream_queue_buffer(m->stream, b);
//	pw_stream_trigger_process(m->stream);
// }
//
// static void *tick(void *arg) {
//	mock *m = arg;
//	// the harness kills the process long before this ends
//	for (;;) {
//		usleep(100000); // 10 fps, kwin-ish
//		pw_thread_loop_lock(m->loop);
//		push_frame(m);
//		pw_thread_loop_unlock(m->loop);
//	}
//	return NULL;
// }
//
// static void on_add_buffer(void *data, struct pw_buffer *b) {
//	mock *m = data;
//	// kwin's add_buffer: allocate the backing; the dataType follows
//	// the negotiated Buffers params. flags = READWRITE (kwin's exact
//	// choice) — NOT MAPPABLE, so the consumer's MAP_BUFFERS maps
//	// nothing and the consumer must handle the fd itself.
//	struct spa_data *d = &b->buffer->datas[0];
//	size_t size = (size_t)m->stride * m->h;
//	if (size == 0)
//		size = 1 << 20;
//	int fd = memfd_create("kwinmock", 0);
//	if (fd < 0)
//		return;
//	if (ftruncate(fd, (off_t)size) < 0) {
//		close(fd);
//		return;
//	}
//	d->type = m->use_dmabuf ? (1 << SPA_DATA_DmaBuf) :
//				  (1 << SPA_DATA_MemFd);
//	d->flags = SPA_DATA_FLAG_READWRITE;
//	d->fd = fd;
//	d->mapoffset = 0;
//	d->maxsize = size;
//	d->data = NULL;
//	d->chunk->offset = 0;
//	d->chunk->size = size;
//	d->chunk->stride = m->stride;
// }
//
// static void on_remove_buffer(void *data, struct pw_buffer *b) {
//	(void)data;
//	struct spa_data *d = &b->buffer->datas[0];
//	if (d->fd >= 0)
//		close(d->fd);
//	d->fd = -1;
// }
//
// static const struct pw_stream_events ev = {
//	PW_VERSION_STREAM_EVENTS,
//	.state_changed = on_state,
//	.param_changed = on_param,
//	.add_buffer = on_add_buffer,
//	.remove_buffer = on_remove_buffer,
// };
//
// static int mock_run(mock *m, const char *mode, uint32_t w, uint32_t h,
//		char *err, size_t errlen) {
//	pw_init(NULL, NULL);
//	m->dmabuf = strcmp(mode, "dmabuf") == 0;
//	m->w = w;
//	m->h = h;
//	m->stride = w * 4;
//	m->loop = pw_thread_loop_new("kwinmock", NULL);
//	if (pw_thread_loop_start(m->loop) < 0) {
//		snprintf(err, errlen, "cannot start loop");
//		return -1;
//	}
//	pw_thread_loop_lock(m->loop);
//	m->context = pw_context_new(pw_thread_loop_get_loop(m->loop), NULL, 0);
//	m->core = pw_context_connect(m->context, NULL, 0);
//	if (m->core == NULL) {
//		pw_thread_loop_unlock(m->loop);
//		snprintf(err, errlen, "no pipewire core (daemon running?)");
//		return -1;
//	}
//	struct pw_properties *props = pw_properties_new(
//			PW_KEY_MEDIA_TYPE, "Video",
//			PW_KEY_MEDIA_CATEGORY, "Capture",
//			PW_KEY_MEDIA_ROLE, "Screen",
//			PW_KEY_NODE_NAME, "mock-kwin-src",
//			PW_KEY_NODE_DESCRIPTION, "kwin 6.3.6 screencast mock",
//			PW_KEY_MEDIA_CLASS, "Video/Source",
//			NULL);
//	m->stream = pw_stream_new(m->core, "kwin-screencast-mock", props);
//	pw_stream_add_listener(m->stream, &m->listener, &ev, m);
//	uint8_t buf[2048];
//	struct spa_pod_builder b = SPA_POD_BUILDER_INIT(buf, sizeof(buf));
//	const struct spa_pod *params[2];
//	int n = 0;
//	// kwin's buildFormats, GPU branch: the DMA-BUF pod FIRST — the
//	// modifier CHOICE flagged MANDATORY|DONT_FIXATE — and the shm
//	// format only as the last alternative.
//	if (m->dmabuf) {
//		uint64_t mods[1] = {0x00ffffffffffffffULL}; // DRM_FORMAT_MOD_INVALID
//		params[n++] = build_format(&b, SPA_VIDEO_FORMAT_BGRA, w, h,
//				mods, 1, SPA_POD_PROP_FLAG_MANDATORY |
//					SPA_POD_PROP_FLAG_DONT_FIXATE);
//	}
//	params[n++] = build_format(&b, SPA_VIDEO_FORMAT_BGRA, w, h,
//			NULL, 0, 0);
//	uint32_t flags = PW_STREAM_FLAG_DRIVER | PW_STREAM_FLAG_ALLOC_BUFFERS |
//		PW_STREAM_FLAG_TRIGGER | PW_STREAM_FLAG_RT_PROCESS;
//	if (pw_stream_connect(m->stream, PW_DIRECTION_OUTPUT, SPA_ID_INVALID,
//			flags, params, n) < 0) {
//		pw_thread_loop_unlock(m->loop);
//		snprintf(err, errlen, "connect failed");
//		return -1;
//	}
//	pw_thread_loop_unlock(m->loop);
//	pthread_t t;
//	pthread_create(&t, NULL, tick, m);
//	// the client-node proxy binds asynchronously: the id is invalid
//	// immediately after connect (SPA_ID_INVALID) and appears once the
//	// registry roundtrip completes
//	uint32_t node = SPA_ID_INVALID;
//	for (int i = 0; i < 250; i++) {
//		node = pw_stream_get_node_id(m->stream);
//		if (node != SPA_ID_INVALID)
//			break;
//		usleep(20000);
//	}
//	fprintf(stderr, "mock: connected node=%u\n", node);
//	if (node == SPA_ID_INVALID) {
//		snprintf(err, errlen, "node never bound");
//		return -1;
//	}
//	return (int)node;
// }
import "C"

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

func main() {
	mode := os.Getenv("WINGTIP_KWINMOCK_MODE")
	if mode == "" {
		mode = "dmabuf" // kwin on a real-GPU desktop — the branch that bit
	}
	w, h := 640, 480
	if s := os.Getenv("WINGTIP_KWINMOCK_SIZE"); s != "" {
		if a, b, ok := strings.Cut(s, "x"); ok {
			if v, err := strconv.Atoi(a); err == nil {
				w = v
			}
			if v, err := strconv.Atoi(b); err == nil {
				h = v
			}
		}
	}
	var m C.mock
	var errbuf [256]C.char
	node := C.mock_run(&m, C.CString(mode), C.uint32_t(w), C.uint32_t(h),
		&errbuf[0], C.size_t(len(errbuf)))
	if node < 0 {
		fmt.Fprintln(os.Stderr, "kwinmock-src:", C.GoString(&errbuf[0]))
		os.Exit(1)
	}
	fmt.Printf("KWINMOCK_NODE=%d mode=%s size=%dx%d\n", uint32(node), mode, w, h)
	select {} // serve until the harness kills it
}
