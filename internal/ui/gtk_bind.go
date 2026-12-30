//go:build gtk

package ui

import (
	"fmt"
	"runtime"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// The GTK4 chat is bound with purego dlopen so the desktop flavor still
// builds with CGO_ENABLED=0; the shared libraries are resolved at run
// time and a missing desktop stack only disables the chat window.
//
// Everything GTK is touched from one OS thread (the one that called
// gtk_init_check and runs gtk_main); the front end marshals agent
// activity through queues drained by a g_timeout_add poller.

const (
	gtkAlignStart     = 1 // GtkAlign: left-justify inside the allocation
	gtkOrientVertical = 1
	gtkWrapWord       = 2 // GtkWrapMode
)

// gtkFn is the resolved function table; gtkOnce guards the lazy load.
var (
	gtkOnce sync.Once
	gtkErr  error
	gtkFn   funcTable
)

type funcTable struct {
	gtkInitCheck, gtkWindowNew, gtkWindowSetTitle,
	gtkWindowSetDefaultSize, gtkWindowSetChild, gtkWindowPresent,
	gtkWindowSetDecorated, gtkWindowSetResizable, gtkWindowDestroy,
	gtkWindowSetTransientFor, gtkWindowSetFocusable, gtkWidgetSetVisible,
	gtkWidgetGetVisible, gtkBoxNew, gtkBoxAppend, gtkBoxRemove,
	gtkButtonNewWithLabel, gtkLabelNew,
	gtkLabelSetText, gtkEntryNew, gtkEntrySetPlaceholder,
	gtkWidgetSetHalign, gtkTextViewNew, gtkTextViewGetBuffer, gtkTextViewSetEditable,
	gtkTextViewSetWrapMode, gtkTextViewSetCursorVisible,
	gtkTextViewScrollMarkOnscreen, gtkTextBufferGetEndIter,
	gtkTextBufferInsert, gtkTextBufferGetInsert, gtkScrolledWindowNew,
	gtkScrolledWindowSetChild, gtkScrolledWindowSetMaxContentHeight,
	gtkScrolledWindowSetPropagateNaturalHeight, gtkListBoxNew,
	gtkListBoxAppend, gtkListBoxRemove, gtkWidgetSetSizeRequest,
	gtkWidgetSetMarginStart, gtkWidgetSetMarginEnd, gtkWidgetSetMarginTop,
	gtkWidgetSetMarginBottom, gtkWidgetAddCssClass, gtkWidgetSetHexpand,
	gtkWidgetSetVexpand, gtkEditableGetText, gtkEditableSetText,
	gtkTextBufferInsertMarkup, gtkCssProviderNew,
	gtkCssProviderLoadFromString, gtkStyleContextAddProviderForDisplay,
	gdkDisplayGetDefault, gtkLabelSetWrap, gtkWindowSetTitlebar,
	gtkButtonSetLabel, gtkButtonGetLabel,
	gtkLabelSetMarkup, gtkLabelGetText,
	gtkGestureClickNew, gtkEventControllerKeyNew, gtkWidgetAddController,
	gtkSetPropPhase uintptr
}

// loadGTK resolves libgtk-4 and its GObject/GLib companions once. A nil
// error means the whole table is present and callable.
func loadGTK() error {
	gtkOnce.Do(func() { gtkErr = doLoadGTK() })
	return gtkErr
}

func doLoadGTK() error {
	libc, err := purego.Dlopen("libc.so.6", purego.RTLD_NOW)
	if err != nil {
		return fmt.Errorf("gtk unavailable: %w", err)
	}
	if f, err := purego.Dlsym(libc, "strlen"); err != nil {
		return err
	} else {
		fnStrlen = f
	}
	if f, err := purego.Dlsym(libc, "memcpy"); err != nil {
		return err
	} else {
		fnMemcpy = f
	}
	const rtldGlobal = purego.RTLD_GLOBAL
	gobj, err := purego.Dlopen("libgobject-2.0.so.0", purego.RTLD_NOW|rtldGlobal)
	if err != nil {
		return fmt.Errorf("gtk unavailable: %w", err)
	}
	glib, err := purego.Dlopen("libglib-2.0.so.0", purego.RTLD_NOW|rtldGlobal)
	if err != nil {
		return fmt.Errorf("gtk unavailable: %w", err)
	}
	gtk, err := purego.Dlopen("libgtk-4.so.1", purego.RTLD_NOW|rtldGlobal)
	if err != nil {
		return fmt.Errorf("gtk unavailable: %w", err)
	}

	// signal wiring, the timeout poller and manual iteration (tests)
	if f, err := purego.Dlsym(gobj, "g_signal_connect_data"); err != nil {
		return err
	} else {
		fnGSignalConnect = f
	}
	if f, err := purego.Dlsym(glib, "g_timeout_add"); err != nil {
		return err
	} else {
		fnGTimeoutAdd = f
	}
	if f, err := purego.Dlsym(glib, "g_main_context_iteration"); err != nil {
		return err
	} else {
		fnGMainIteration = f
	}
	if f, err := purego.Dlsym(glib, "g_main_loop_new"); err != nil {
		return err
	} else {
		fnGMainLoopNew = f
	}
	if f, err := purego.Dlsym(glib, "g_main_loop_run"); err != nil {
		return err
	} else {
		fnGMainLoopRun = f
	}
	if f, err := purego.Dlsym(glib, "g_main_loop_quit"); err != nil {
		return err
	} else {
		fnGMainLoopQuit = f
	}
	syms := map[string]*uintptr{
		"gtk_init_check":                                   &gtkFn.gtkInitCheck,
		"gtk_window_new":                                   &gtkFn.gtkWindowNew,
		"gtk_window_set_title":                             &gtkFn.gtkWindowSetTitle,
		"gtk_window_set_default_size":                      &gtkFn.gtkWindowSetDefaultSize,
		"gtk_window_set_child":                             &gtkFn.gtkWindowSetChild,
		"gtk_window_present":                               &gtkFn.gtkWindowPresent,
		"gtk_window_set_decorated":                         &gtkFn.gtkWindowSetDecorated,
		"gtk_window_set_resizable":                         &gtkFn.gtkWindowSetResizable,
		"gtk_window_set_transient_for":                     &gtkFn.gtkWindowSetTransientFor,
		"gtk_window_destroy":                               &gtkFn.gtkWindowDestroy,
		"gtk_widget_set_visible":                           &gtkFn.gtkWidgetSetVisible,
		"gtk_widget_get_visible":                           &gtkFn.gtkWidgetGetVisible,
		"gtk_box_remove":                                   &gtkFn.gtkBoxRemove,
		"gtk_box_new":                                      &gtkFn.gtkBoxNew,
		"gtk_box_append":                                   &gtkFn.gtkBoxAppend,
		"gtk_button_new_with_label":                        &gtkFn.gtkButtonNewWithLabel,
		"gtk_label_new":                                    &gtkFn.gtkLabelNew,
		"gtk_label_set_text":                               &gtkFn.gtkLabelSetText,
		"gtk_widget_set_halign":                            &gtkFn.gtkWidgetSetHalign,
		"gtk_entry_new":                                    &gtkFn.gtkEntryNew,
		"gtk_entry_set_placeholder_text":                   &gtkFn.gtkEntrySetPlaceholder,
		"gtk_text_view_new":                                &gtkFn.gtkTextViewNew,
		"gtk_text_view_get_buffer":                         &gtkFn.gtkTextViewGetBuffer,
		"gtk_text_view_set_editable":                       &gtkFn.gtkTextViewSetEditable,
		"gtk_text_view_set_wrap_mode":                      &gtkFn.gtkTextViewSetWrapMode,
		"gtk_text_view_set_cursor_visible":                 &gtkFn.gtkTextViewSetCursorVisible,
		"gtk_text_view_scroll_mark_onscreen":               &gtkFn.gtkTextViewScrollMarkOnscreen,
		"gtk_text_buffer_get_end_iter":                     &gtkFn.gtkTextBufferGetEndIter,
		"gtk_text_buffer_insert":                           &gtkFn.gtkTextBufferInsert,
		"gtk_text_buffer_get_insert":                       &gtkFn.gtkTextBufferGetInsert,
		"gtk_scrolled_window_new":                          &gtkFn.gtkScrolledWindowNew,
		"gtk_scrolled_window_set_child":                    &gtkFn.gtkScrolledWindowSetChild,
		"gtk_scrolled_window_set_max_content_height":       &gtkFn.gtkScrolledWindowSetMaxContentHeight,
		"gtk_scrolled_window_set_propagate_natural_height": &gtkFn.gtkScrolledWindowSetPropagateNaturalHeight,
		"gtk_list_box_new":                                 &gtkFn.gtkListBoxNew,
		"gtk_list_box_append":                              &gtkFn.gtkListBoxAppend,
		"gtk_list_box_remove":                              &gtkFn.gtkListBoxRemove,
		"gtk_widget_set_size_request":                      &gtkFn.gtkWidgetSetSizeRequest,
		"gtk_widget_set_margin_start":                      &gtkFn.gtkWidgetSetMarginStart,
		"gtk_widget_set_margin_end":                        &gtkFn.gtkWidgetSetMarginEnd,
		"gtk_widget_set_margin_top":                        &gtkFn.gtkWidgetSetMarginTop,
		"gtk_widget_set_margin_bottom":                     &gtkFn.gtkWidgetSetMarginBottom,
		"gtk_widget_add_css_class":                         &gtkFn.gtkWidgetAddCssClass,
		"gtk_widget_set_hexpand":                           &gtkFn.gtkWidgetSetHexpand,
		"gtk_widget_set_vexpand":                           &gtkFn.gtkWidgetSetVexpand,
		"gtk_editable_get_text":                            &gtkFn.gtkEditableGetText,
		"gtk_editable_set_text":                            &gtkFn.gtkEditableSetText,
		// the pause/resume toggle relabels in place (one button, not
		// two states shown at once — a redesign-audit finding), and the
		// status header renders Pango markup for its state dot
		"gtk_button_set_label": &gtkFn.gtkButtonSetLabel,
		"gtk_button_get_label": &gtkFn.gtkButtonGetLabel,
		"gtk_label_set_markup": &gtkFn.gtkLabelSetMarkup,
		"gtk_label_get_text":   &gtkFn.gtkLabelGetText,
		// the self-input controllers: clicks and key presses on wingtip's
		// own window are UI interaction, NOT desktop grabs — the takeover
		// guard correlates its raw evdev events against these timestamps
		// (the "clicking the window pauses the agent. why?" report)
		"gtk_gesture_click_new":        &gtkFn.gtkGestureClickNew,
		"gtk_event_controller_key_new": &gtkFn.gtkEventControllerKeyNew,
		"gtk_widget_add_controller":    &gtkFn.gtkWidgetAddController,
	}
	for name, slot := range syms {
		f, err := purego.Dlsym(gtk, name)
		if err != nil {
			return fmt.Errorf("gtk symbol %s: %w", name, err)
		}
		*slot = f
	}
	// gtk_window_set_focusable landed in GTK 4.14. Older stacks keep
	// the default; the pill then only maps (never presents) and stays
	// transient to the chat window, which already keeps it from
	// stealing focus on the compositors that matter.
	if f, err := purego.Dlsym(gtk, "gtk_window_set_focusable"); err == nil {
		gtkFn.gtkWindowSetFocusable = f
	}
	// optional symbols: markup replies and CSS styling need GTK ≥ 4.12;
	// on older stacks the chat falls back to plain text and the default
	// theme (every symbol individually, so partial support still works)
	opt := map[string]*uintptr{
		"gtk_text_buffer_insert_markup":              &gtkFn.gtkTextBufferInsertMarkup,
		"gtk_css_provider_new":                       &gtkFn.gtkCssProviderNew,
		"gtk_css_provider_load_from_string":          &gtkFn.gtkCssProviderLoadFromString,
		"gtk_style_context_add_provider_for_display": &gtkFn.gtkStyleContextAddProviderForDisplay,
		"gdk_display_get_default":                    &gtkFn.gdkDisplayGetDefault,
		"gtk_label_set_wrap":                         &gtkFn.gtkLabelSetWrap,
		"gtk_window_set_titlebar":                    &gtkFn.gtkWindowSetTitlebar,
		// gtk_event_controller_set_phase (≤4.17) / set_propagation_phase
		// (4.18+): needed for the takeover correlation to ever fire (see
		// build()); optional only because the table must keep loading on
		// stacks that have neither
		"gtk_event_controller_set_phase":             &gtkFn.gtkSetPropPhase,
		"gtk_event_controller_set_propagation_phase": &gtkFn.gtkSetPropPhase,
	}
	for name, slot := range opt {
		if f, err := purego.Dlsym(gtk, name); err == nil {
			*slot = f
		}
	}
	return nil
}

// fnGSignalConnect, the poller and the C string helpers.
var (
	fnGSignalConnect uintptr
	fnGTimeoutAdd    uintptr
	fnGMainIteration uintptr
	fnStrlen         uintptr
	fnMemcpy         uintptr
	fnGMainLoopNew   uintptr
	fnGMainLoopRun   uintptr
	fnGMainLoopQuit  uintptr
)

// call is the uintptr-only calling convention helper for bound GTK C
// functions (SysV ABI, integer/pointer arguments only).
func call(fn uintptr, args ...uintptr) uintptr {
	r, _, _ := purego.SyscallN(fn, args...)
	return r
}

// withCStr pins a NUL-terminated copy of s for the duration of fn and
// hands fn the C pointer. Every GTK call we make copies strings before
// returning, so the pin only has to cover the call itself.
func withCStr(s string, fn func(uintptr)) {
	b := append([]byte(s), 0)
	var p runtime.Pinner
	p.Pin(&b[0])
	defer p.Unpin()
	fn(uintptr(unsafe.Pointer(&b[0])))
}

// goString copies a C string out immediately; the pointer stays owned
// by GTK and may be invalidated by the next call on the same object.
// The copy runs through libc so no uintptr ever becomes a Go pointer.
func goString(c uintptr) string {
	if c == 0 {
		return ""
	}
	n := call(fnStrlen, c)
	buf := make([]byte, n)
	if n > 0 {
		var p runtime.Pinner
		p.Pin(&buf[0])
		defer p.Unpin()
		call(fnMemcpy, uintptr(unsafe.Pointer(&buf[0])), c, n)
	}
	return string(buf)
}

// signalConnect wires a "signal" (e.g. "clicked", "activate") on a GTK
// object to an already registered purego callback.
func signalConnect(instance uintptr, signal string, cb uintptr, data uintptr) {
	withCStr(signal, func(sig uintptr) {
		call(fnGSignalConnect, instance, sig, cb, data, 0, 0)
	})
}

// gTimeoutAdd schedules poll on the GTK main loop, every ms.
func gTimeoutAdd(ms uintptr, cb uintptr, data uintptr) {
	call(fnGTimeoutAdd, ms, cb, data)
}

// gMainIteration pumps one round of the GTK main loop without blocking;
// the smoke tests use it instead of gtk_main.
func gMainIteration() { call(fnGMainIteration, 0, 0) }

// gtkInitCheck returns false when GTK cannot open the display (headless
// machine, no WAYLAND_DISPLAY/XAUTHORITY).
func gtkInitCheck() bool {
	return call(gtkFn.gtkInitCheck, 0, 0) != 0
}

// The one-time C callbacks are registered by gtk_frontend.go once an
// active front end exists; NewCallback memory is never freed, so each
// signal gets exactly one callback for the whole process.
