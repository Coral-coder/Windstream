//go:build darwin

package macapp

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/coral-coder/windstream/internal/window"
)

// The Windstream window on a Mac is built from ordinary AppKit controls,
// reached through the Objective-C runtime: no cgo, no web view and no
// browser. This file is the small toolkit; screens_darwin.go lays the
// screens out with it. It has the same shape as the Windows one
// (winapp/ui_windows.go): positions are in the same layout units with the
// origin at the top left, and every control is a *widget.
//
// AppKit only works on the process's first thread, so everything here runs
// there: the screens are built there, clicks arrive there, and other
// goroutines hand their work over with onMain.

func init() {
	// Go runs init functions on the first thread. Holding it keeps main
	// (and TestMain) there for AppKit; what is not the window lets go of it
	// again (ReleaseMainThread).
	runtime.LockOSThread()
}

// ReleaseMainThread is for every way of running that shows no window (the
// streaming server above all): the main goroutine may move between threads
// again, as in any Go program.
func ReleaseMainThread() { runtime.UnlockOSThread() }

// layoutScale turns layout units into points: the layout was drawn for
// Windows' 9-point font, and the Mac's system font is a little larger.
const layoutScale = 1.15

func px(v int) float64 { return math.Round(float64(v) * layoutScale) }

// CGPoint, CGSize and CGRect.
type (
	nsPoint struct{ X, Y float64 }
	nsSize  struct{ W, H float64 }
	nsRect  struct{ X, Y, W, H float64 }
)

type fontKind int

const (
	fontBody fontKind = iota
	fontBold
	fontTitle
	fontBig
	fontMono
	fontCount
)

type colorKind int

const (
	colText colorKind = iota
	colMuted
	colError
	colGood
	colWarn
	colLink
)

// Text box styles (the names the Windows toolkit uses).
const (
	esPassword uint32 = 1 << iota
	esNumber
)

type alignKind int

const (
	alignLeft alignKind = iota
	alignCenter
	alignRight
)

type widgetKind int

const (
	kindLabel widgetKind = iota
	kindEdit
	kindButton
	kindCheck
	kindCombo
	kindList
	kindPicture
	kindBox
	kindTabs
	kindSlider
	kindLog
)

// widget is one control (or a box holding controls).
type widget struct {
	ui         *ui
	id         int
	kind       widgetKind
	parent     *widget // the box it sits in (nil: the window)
	view       objc.ID // what sits in the parent
	ctl        objc.ID // what holds the value: the view, or the table or text inside a scroll view
	x, y, w, h int     // in layout units, inside its parent
	natural    float64 // points: the control's own height, centred in h (0: fill h)
	wraps      bool    // kindLabel: breaks into lines
	text       string
	shown      bool
	onClick    func()
	onChange   func()
	qr         [][]bool // kindPicture
	values     []string // kindCombo: what each entry saves
	lines      string   // kindCombo, kindList: what is shown, to skip needless refills
	rows       []string // kindList
	col        objc.ID  // kindList: its one column
	max        int      // kindEdit: most characters (0: no limit)
	digits     bool     // kindEdit: digits only
}

// ui is the window.
type ui struct {
	win     objc.ID
	content objc.ID
	clientW int // layout units
	clientH int
	fonts   [fontCount]objc.ID
	byID    map[int]*widget
	all     []*widget
	nextID  int
	// def is the button Return presses on the screen showing.
	def     *widget
	filling bool // the window itself is changing fields: not the user's edit
	done    chan struct{}
	closed  sync.Once
	// answer stands in for the Yes/No question (tests).
	answer func(text string) bool
	alert  objc.ID // the question showing, if any
}

var (
	appOnce sync.Once
	appErr  error
	app     objc.ID // NSApp
	helper  objc.ID // target of every click, delegate of every field and list
	// byView finds the widget a click or an edit came from. First thread only.
	byView = map[objc.ID]*widget{}
	// theUI is the window that comes forward when the app is opened again.
	theUI *ui

	dispatchAsyncF func(queue, ctx, work uintptr)
	mainQueue      uintptr
	drainCallback  uintptr
	queueMu        sync.Mutex
	queue          []func()

	selectors sync.Map
)

func sel(name string) objc.SEL {
	if s, ok := selectors.Load(name); ok {
		return s.(objc.SEL)
	}
	s := objc.RegisterName(name)
	selectors.Store(name, s)
	return s
}

// cls is an AppKit or Foundation class; a missing one stops the window
// with its name rather than leaving a blank where its control would be.
func cls(name string) objc.ID {
	c := objc.ID(objc.GetClass(name))
	if c == 0 {
		panic("this macOS has no " + name)
	}
	return c
}

func nsString(s string) objc.ID {
	s = strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "�")
	if ns := cls("NSString").Send(sel("stringWithUTF8String:"), s); ns != 0 {
		return ns
	}
	return cls("NSString").Send(sel("string"))
}

func goString(ns objc.ID) string {
	if ns == 0 {
		return ""
	}
	return objc.Send[string](ns, sel("UTF8String"))
}

// withPool gives the temporary objects fn makes back when it is done.
func withPool(fn func()) {
	pool := cls("NSAutoreleasePool").Send(sel("new"))
	defer pool.Send(sel("drain"))
	fn()
}

// safely keeps a slip in one click handler from taking the window down.
func safely(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "windstream window: %v\n%s\n", r, debug.Stack())
		}
	}()
	fn()
}

// appInit loads AppKit and makes this process an app with a Dock icon and
// a menu bar. First thread only.
func appInit() error {
	appOnce.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				appErr = fmt.Errorf("%v", r)
			}
		}()
		if _, err := purego.Dlopen("/System/Library/Frameworks/AppKit.framework/AppKit", purego.RTLD_GLOBAL|purego.RTLD_LAZY); err != nil {
			appErr = err
			return
		}
		// The system library every program already has loaded: its queue
		// for the first thread is how other goroutines reach AppKit.
		var err error
		if mainQueue, err = purego.Dlsym(purego.RTLD_DEFAULT, "_dispatch_main_q"); err != nil {
			appErr = err
			return
		}
		purego.RegisterLibFunc(&dispatchAsyncF, purego.RTLD_DEFAULT, "dispatch_async_f")
		drainCallback = purego.NewCallback(func(uintptr) { runQueued() })

		withPool(func() {
			class, err := objc.RegisterClass("WindstreamWindowHelper", objc.GetClass("NSObject"), nil, nil, []objc.MethodDef{
				{Cmd: sel("clicked:"), Fn: helperClicked},
				{Cmd: sel("controlTextDidChange:"), Fn: helperTextChanged},
				{Cmd: sel("numberOfRowsInTableView:"), Fn: helperRowCount},
				{Cmd: sel("tableView:objectValueForTableColumn:row:"), Fn: helperRowText},
				{Cmd: sel("tableViewSelectionDidChange:"), Fn: helperRowPicked},
				{Cmd: sel("applicationShouldHandleReopen:hasVisibleWindows:"), Fn: helperReopen},
				{Cmd: sel("applicationShouldTerminateAfterLastWindowClosed:"), Fn: helperQuitWhenClosed},
				{Cmd: sel("applicationShouldTerminate:"), Fn: helperShouldTerminate},
			})
			if err != nil {
				appErr = err
				return
			}
			helper = objc.ID(class).Send(sel("new"))
			app = cls("NSApplication").Send(sel("sharedApplication"))
			app.Send(sel("setDelegate:"), helper)
			// The bundle is marked as a background app (the streaming server
			// runs from it with no Dock icon); the window is a regular one.
			app.Send(sel("setActivationPolicy:"), 0)
			buildMenu()
		})
	})
	return appErr
}

// buildMenu is the menu bar. The Edit menu is what makes Cmd-C, Cmd-V and
// Cmd-A work in the text boxes.
func buildMenu() {
	bar := cls("NSMenu").Send(sel("new"))
	add := func(title string, items [][3]string) {
		top := cls("NSMenuItem").Send(sel("new"))
		menu := cls("NSMenu").Send(sel("alloc")).Send(sel("initWithTitle:"), nsString(title))
		for _, it := range items {
			if it[0] == "" {
				menu.Send(sel("addItem:"), cls("NSMenuItem").Send(sel("separatorItem")))
				continue
			}
			menu.Send(sel("addItemWithTitle:action:keyEquivalent:"), nsString(it[0]), sel(it[1]), nsString(it[2]))
		}
		top.Send(sel("setSubmenu:"), menu)
		bar.Send(sel("addItem:"), top)
	}
	add("Windstream", [][3]string{
		{"Hide Windstream", "hide:", "h"},
		{"", "", ""},
		{"Quit Windstream Window", "terminate:", "q"},
	})
	add("Edit", [][3]string{
		{"Undo", "undo:", "z"},
		{"", "", ""},
		{"Cut", "cut:", "x"},
		{"Copy", "copy:", "c"},
		{"Paste", "paste:", "v"},
		{"Select All", "selectAll:", "a"},
	})
	add("Window", [][3]string{
		{"Minimize", "performMiniaturize:", "m"},
		{"Close", "performClose:", "w"},
	})
	app.Send(sel("setMainMenu:"), bar)
}

// appRun handles clicks and keys until the app quits. First thread only;
// it does not return.
func appRun() { app.Send(sel("run")) }

// onMain runs fn on the first thread. Safe from any goroutine.
func onMain(fn func()) {
	queueMu.Lock()
	queue = append(queue, fn)
	queueMu.Unlock()
	dispatchAsyncF(mainQueue, 0, drainCallback)
}

func runQueued() {
	queueMu.Lock()
	q := queue
	queue = nil
	queueMu.Unlock()
	if len(q) == 0 {
		return
	}
	withPool(func() {
		for _, fn := range q {
			safely(fn)
		}
	})
}

// ---- what AppKit calls ----

func helperClicked(_ objc.ID, _ objc.SEL, sender objc.ID) {
	if c := byView[sender]; c != nil {
		safely(c.command)
	}
}

func helperTextChanged(_ objc.ID, _ objc.SEL, note objc.ID) {
	if c := byView[note.Send(sel("object"))]; c != nil {
		safely(c.edited)
	}
}

func helperRowCount(_ objc.ID, _ objc.SEL, table objc.ID) int {
	if c := byView[table]; c != nil {
		return len(c.rows)
	}
	return 0
}

func helperRowText(_ objc.ID, _ objc.SEL, table, _ objc.ID, row int) objc.ID {
	if c := byView[table]; c != nil && row >= 0 && row < len(c.rows) {
		return nsString(c.rows[row])
	}
	return nsString("")
}

func helperRowPicked(_ objc.ID, _ objc.SEL, note objc.ID) {
	if c := byView[note.Send(sel("object"))]; c != nil && c.onChange != nil && !c.ui.filling {
		safely(c.onChange)
	}
}

// helperReopen: the app was opened again (Dock, Finder, Launchpad) while
// its window was closed or behind others.
func helperReopen(_ objc.ID, _ objc.SEL, _ objc.ID, _ bool) bool {
	if theUI != nil {
		safely(theUI.show)
	}
	return true
}

// helperQuitWhenClosed: closing the window ends the window's process, and
// with it the sign-in. The streaming server is another process and keeps
// running.
func helperQuitWhenClosed(_ objc.ID, _ objc.SEL, _ objc.ID) bool { return true }

// appQuitting, if set, is asked when the app is about to quit (the window
// was closed, or Quit was chosen from the menu): false keeps it running.
var appQuitting func() bool

func helperShouldTerminate(_ objc.ID, _ objc.SEL, _ objc.ID) int {
	const cancel, now = 0, 1
	quit := true
	if appQuitting != nil {
		safely(func() { quit = appQuitting() })
	}
	if quit {
		return now
	}
	return cancel
}

func (c *widget) command() {
	switch c.kind {
	case kindButton:
		if c.onClick != nil {
			c.onClick()
		}
	case kindCheck:
		if !c.ui.filling {
			if c.onClick != nil {
				c.onClick()
			}
			if c.onChange != nil {
				c.onChange()
			}
		}
	case kindCombo, kindSlider, kindTabs:
		if c.onChange != nil && !c.ui.filling {
			c.onChange()
		}
	}
}

// edited: the user typed in a text box. Keeps it to its limit, then tells
// the screen.
func (c *widget) edited() {
	if c.kind != kindEdit {
		return
	}
	if c.max > 0 || c.digits {
		cur := c.value()
		if want := clipText(cur, c.max, c.digits); want != cur {
			c.put(want)
		}
	}
	if c.onChange != nil && !c.ui.filling {
		c.onChange()
	}
}

func clipText(s string, most int, digits bool) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if digits && (r < '0' || r > '9') {
			continue
		}
		if most > 0 && n >= most {
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// ---- the window ----

func newUI(title string, w, h int) (u *ui, err error) {
	if err := appInit(); err != nil {
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			u, err = nil, fmt.Errorf("%v", r)
		}
	}()
	u = &ui{clientW: w, clientH: h, byID: map[int]*widget{}, nextID: 10000, done: make(chan struct{})}
	const titled, closable, miniaturizable = 1, 2, 4
	u.win = cls("NSWindow").Send(sel("alloc")).Send(sel("initWithContentRect:styleMask:backing:defer:"),
		nsRect{0, 0, px(w), px(h)}, titled|closable|miniaturizable, 2 /* buffered */, false)
	if u.win == 0 {
		return nil, errors.New("macOS did not make the window")
	}
	u.win.Send(sel("setReleasedWhenClosed:"), false)
	u.win.Send(sel("setTitle:"), nsString(title))
	u.win.Send(sel("setAutorecalculatesKeyViewLoop:"), true)
	u.win.Send(sel("center"))
	u.content = u.win.Send(sel("contentView"))
	font := func(maker string, size float64) objc.ID {
		return cls("NSFont").Send(sel(maker), size).Send(sel("retain"))
	}
	u.fonts[fontBody] = font("systemFontOfSize:", 13)
	u.fonts[fontBold] = font("boldSystemFontOfSize:", 13)
	u.fonts[fontTitle] = font("boldSystemFontOfSize:", 22)
	u.fonts[fontBig] = font("boldSystemFontOfSize:", 16)
	u.fonts[fontMono] = font("userFixedPitchFontOfSize:", 12)
	theUI = u
	return u, nil
}

// show brings the window to the front.
func (u *ui) show() {
	if objc.Send[bool](u.win, sel("isMiniaturized")) {
		u.win.Send(sel("deminiaturize:"), objc.ID(0))
	}
	u.win.Send(sel("makeKeyAndOrderFront:"), objc.ID(0))
	app.Send(sel("activateIgnoringOtherApps:"), true)
}

func (u *ui) post(fn func()) { onMain(fn) }

// close takes the window off the screen for good and stops its timer.
// First thread only; other goroutines use u.post(u.close).
func (u *ui) close() {
	u.closed.Do(func() {
		close(u.done)
		u.win.Send(sel("orderOut:"), objc.ID(0))
		for _, c := range u.all {
			delete(byView, c.ctl)
		}
		if theUI == u {
			theUI = nil
		}
	})
}

// startTimer calls fn on the first thread every so often, never two at a
// time.
func (u *ui) startTimer(every uint32, fn func()) {
	go func() {
		t := time.NewTicker(time.Duration(every) * time.Millisecond)
		defer t.Stop()
		var waiting atomic.Bool
		for {
			select {
			case <-u.done:
				return
			case <-t.C:
			}
			if waiting.CompareAndSwap(false, true) {
				u.post(func() {
					waiting.Store(false)
					select {
					case <-u.done:
					default:
						fn()
					}
				})
			}
		}
	}()
}

// unfocus takes the keyboard out of whatever box it was in.
func (u *ui) unfocus() { u.win.Send(sel("makeFirstResponder:"), objc.ID(0)) }

// setDefault says which button Return presses (nil: none).
func (u *ui) setDefault(c *widget) {
	if u.def == c {
		return
	}
	if u.def != nil {
		u.def.view.Send(sel("setKeyEquivalent:"), nsString(""))
	}
	u.def = c
	if c != nil {
		c.view.Send(sel("setKeyEquivalent:"), nsString("\r"))
	}
}

// ---- creating controls ----

func nsColor(col colorKind) objc.ID {
	name := "labelColor"
	switch col {
	case colMuted:
		name = "secondaryLabelColor"
	case colError:
		name = "systemRedColor"
	case colGood:
		name = "systemGreenColor"
	case colWarn:
		name = "systemOrangeColor"
	case colLink:
		name = "linkColor"
	}
	return cls("NSColor").Send(sel(name))
}

// frame is where a control sits in its parent. AppKit measures from the
// bottom left; the layout from the top.
func (u *ui) frame(c *widget) nsRect {
	ph := u.clientH
	if c.parent != nil {
		ph = c.parent.h
	}
	top, height := px(c.y), px(c.h)
	if c.natural > 0 && c.natural < height {
		// Mac boxes and buttons have one height; a taller frame would
		// only leave their words off-centre.
		top += math.Floor((height - c.natural) / 2)
		height = c.natural
	}
	return nsRect{px(c.x), px(ph) - top - height, px(c.w), height}
}

// place adds the control to its parent (the window if nil) at its layout
// position.
func (u *ui) place(parent *widget, c *widget, id int) *widget {
	if c.view == 0 {
		panic("macOS did not make a control")
	}
	into := u.content
	if parent != nil {
		into = parent.view
	}
	c.parent = parent
	c.view.Send(sel("setFrame:"), u.frame(c))
	into.Send(sel("addSubview:"), c.view)
	if id == 0 {
		u.nextID++
		id = u.nextID
	}
	c.ui, c.id = u, id
	if c.ctl == 0 {
		c.ctl = c.view
	}
	if c.kind != kindBox {
		c.shown = true
	}
	u.byID[id] = c
	byView[c.ctl] = c
	u.all = append(u.all, c)
	return c
}

// box is an invisible area that holds one screen (or one tab) of controls,
// shown and hidden as a whole.
func (u *ui) box(parent *widget, x, y, w, h int) *widget {
	c := &widget{kind: kindBox, x: x, y: y, w: w, h: h}
	c.view = cls("NSView").Send(sel("alloc")).Send(sel("initWithFrame:"), nsRect{0, 0, px(w), px(h)})
	u.place(parent, c, 0)
	c.view.Send(sel("setHidden:"), true)
	return c
}

func (u *ui) text(parent *widget, id, x, y, w, h int, text string, font fontKind, col colorKind, align alignKind, wraps, selectable bool) *widget {
	c := &widget{kind: kindLabel, x: x, y: y, w: w, h: h, text: text, wraps: wraps}
	maker := "labelWithString:"
	if wraps {
		maker = "wrappingLabelWithString:"
	}
	c.view = cls("NSTextField").Send(sel(maker), nsString(text))
	c.view.Send(sel("setSelectable:"), selectable)
	c.view.Send(sel("setFont:"), u.fonts[font])
	c.view.Send(sel("setTextColor:"), nsColor(col))
	if align != alignLeft {
		// NSTextAlignmentCenter and Right swap between Intel and Apple chips.
		center, right := 1, 2
		if runtime.GOARCH == "amd64" {
			center, right = 2, 1
		}
		if align == alignCenter {
			c.view.Send(sel("setAlignment:"), center)
		} else {
			c.view.Send(sel("setAlignment:"), right)
		}
	}
	return u.place(parent, c, id)
}

func (u *ui) label(parent *widget, x, y, w, h int, text string, font fontKind, col colorKind) *widget {
	return u.text(parent, 0, x, y, w, h, text, font, col, alignLeft, true, false)
}

func (u *ui) centered(parent *widget, x, y, w, h int, text string, font fontKind, col colorKind) *widget {
	return u.text(parent, 0, x, y, w, h, text, font, col, alignCenter, true, false)
}

// aligned is a label with an id of its own (the tests read it) and a side
// to sit on.
func (u *ui) aligned(parent *widget, id, x, y, w, h int, text string, font fontKind, col colorKind, align alignKind) *widget {
	return u.text(parent, id, x, y, w, h, text, font, col, align, true, false)
}

// plainText is one line the user can select and copy, with no box around
// it.
func (u *ui) plainText(parent *widget, id, x, y, w, h int, font fontKind, col colorKind) *widget {
	return u.text(parent, id, x, y, w, h, "", font, col, alignLeft, false, true)
}

// edit is a one-line text box; style adds esPassword or esNumber.
func (u *ui) edit(parent *widget, id, x, y, w, h int, style uint32, font fontKind) *widget {
	c := &widget{kind: kindEdit, x: x, y: y, w: w, h: h, digits: style&esNumber != 0, natural: 22}
	if font == fontBig {
		c.natural = 27
	}
	class := "NSTextField"
	if style&esPassword != 0 {
		class = "NSSecureTextField"
	}
	c.view = cls(class).Send(sel("alloc")).Send(sel("initWithFrame:"), nsRect{0, 0, px(w), px(h)})
	cell := c.view.Send(sel("cell"))
	cell.Send(sel("setWraps:"), false)
	cell.Send(sel("setScrollable:"), true)
	cell.Send(sel("setUsesSingleLineMode:"), true)
	c.view.Send(sel("setFont:"), u.fonts[font])
	c.view.Send(sel("setDelegate:"), helper)
	return u.place(parent, c, id)
}

// logView is a scrolling read-only text area.
func (u *ui) logView(parent *widget, x, y, w, h int) *widget {
	c := &widget{kind: kindLog, x: x, y: y, w: w, h: h}
	c.view = cls("NSTextView").Send(sel("scrollableTextView"))
	c.ctl = c.view.Send(sel("documentView"))
	c.view.Send(sel("setBorderType:"), 1 /* line */)
	u.place(parent, c, 0)
	c.ctl.Send(sel("setEditable:"), false)
	c.ctl.Send(sel("setRichText:"), false)
	c.ctl.Send(sel("setFont:"), u.fonts[fontMono])
	c.ctl.Send(sel("setTextColor:"), cls("NSColor").Send(sel("textColor")))
	return c
}

// textView is a scrolling read-only area of entries, one to a line, that
// breaks an entry longer than it is wide over lines: for entries a list
// would cut off with "…".
func (u *ui) textView(parent *widget, x, y, w, h int) *widget {
	c := u.logView(parent, x, y, w, h)
	c.ctl.Send(sel("setFont:"), u.fonts[fontBody])
	c.ctl.Send(sel("setHorizontallyResizable:"), false)
	c.ctl.Send(sel("textContainer")).Send(sel("setWidthTracksTextView:"), true)
	c.view.Send(sel("setHasHorizontalScroller:"), false)
	return c
}

func (u *ui) button(parent *widget, id, x, y, w, h int, text string, onClick func()) *widget {
	c := &widget{kind: kindButton, x: x, y: y, w: w, h: h, text: text, onClick: onClick, natural: 32}
	c.view = cls("NSButton").Send(sel("buttonWithTitle:target:action:"), nsString(text), helper, sel("clicked:"))
	return u.place(parent, c, id)
}

// primary is a button Return presses while its screen shows (setDefault).
func (u *ui) primary(parent *widget, id, x, y, w, h int, text string, onClick func()) *widget {
	return u.button(parent, id, x, y, w, h, text, onClick)
}

func (u *ui) check(parent *widget, x, y, w, h int, text string) *widget {
	c := &widget{kind: kindCheck, x: x, y: y, w: w, h: h, text: text}
	c.view = cls("NSButton").Send(sel("checkboxWithTitle:target:action:"), nsString(text), helper, sel("clicked:"))
	return u.place(parent, c, 0)
}

// combo is a drop-down list.
func (u *ui) combo(parent *widget, x, y, w, h int) *widget {
	c := &widget{kind: kindCombo, x: x, y: y, w: w, h: h, natural: 26}
	c.view = cls("NSPopUpButton").Send(sel("alloc")).Send(sel("initWithFrame:pullsDown:"), nsRect{0, 0, px(w), px(h)}, false)
	c.view.Send(sel("setTarget:"), helper)
	c.view.Send(sel("setAction:"), sel("clicked:"))
	return u.place(parent, c, 0)
}

func (u *ui) list(parent *widget, x, y, w, h int) *widget {
	c := &widget{kind: kindList, x: x, y: y, w: w, h: h}
	frame := nsRect{0, 0, px(w), px(h)}
	c.view = cls("NSScrollView").Send(sel("alloc")).Send(sel("initWithFrame:"), frame)
	c.view.Send(sel("setHasVerticalScroller:"), true)
	c.view.Send(sel("setBorderType:"), 1 /* line */)
	c.ctl = cls("NSTableView").Send(sel("alloc")).Send(sel("initWithFrame:"), frame)
	col := cls("NSTableColumn").Send(sel("alloc")).Send(sel("initWithIdentifier:"), nsString("line"))
	col.Send(sel("setMaxWidth:"), float64(100000))
	col.Send(sel("setWidth:"), px(w)-24)
	col.Send(sel("setEditable:"), false)
	c.col = col
	c.ctl.Send(sel("addTableColumn:"), col)
	// spread sets the column's width; the table must not set it back.
	c.ctl.Send(sel("setColumnAutoresizingStyle:"), 0 /* none */)
	c.ctl.Send(sel("setHeaderView:"), objc.ID(0))
	c.ctl.Send(sel("setAllowsMultipleSelection:"), false)
	c.ctl.Send(sel("setAllowsEmptySelection:"), true)
	c.ctl.Send(sel("setDataSource:"), helper)
	c.ctl.Send(sel("setDelegate:"), helper)
	c.view.Send(sel("setDocumentView:"), c.ctl)
	return u.place(parent, c, 0)
}

func (u *ui) slider(parent *widget, x, y, w, h, lo, hi int) *widget {
	c := &widget{kind: kindSlider, x: x, y: y, w: w, h: h}
	c.view = cls("NSSlider").Send(sel("sliderWithValue:minValue:maxValue:target:action:"),
		float64(lo), float64(lo), float64(hi), helper, sel("clicked:"))
	return u.place(parent, c, 0)
}

// picture shows a QR code.
func (u *ui) picture(parent *widget, x, y, w, h int) *widget {
	c := &widget{kind: kindPicture, x: x, y: y, w: w, h: h}
	c.view = cls("NSImageView").Send(sel("alloc")).Send(sel("initWithFrame:"), nsRect{0, 0, px(w), px(h)})
	c.view.Send(sel("setImageScaling:"), 3 /* fit, keeping its shape */)
	return u.place(parent, c, 0)
}

func (u *ui) tabs(parent *widget, x, y, w, h int, names []string) *widget {
	c := &widget{kind: kindTabs, x: x, y: y, w: w, h: h}
	labels := cls("NSMutableArray").Send(sel("array"))
	for _, n := range names {
		labels.Send(sel("addObject:"), nsString(n))
	}
	c.view = cls("NSSegmentedControl").Send(sel("segmentedControlWithLabels:trackingMode:target:action:"),
		labels, 0 /* one at a time */, helper, sel("clicked:"))
	u.place(parent, c, 0)
	c.view.Send(sel("setSelectedSegment:"), 0)
	return c
}

// ---- using controls ----

// setText changes what a label, button or text box says.
func (c *widget) setText(s string) {
	switch c.kind {
	case kindEdit:
		if c.value() == s { // leave the caret where the user put it
			return
		}
		c.text = s
		was := c.ui.filling
		c.ui.filling = true
		c.put(s)
		c.ui.filling = was
	case kindLabel:
		if c.text == s {
			return
		}
		c.text = s
		c.view.Send(sel("setStringValue:"), nsString(s))
	case kindButton, kindCheck:
		if c.text == s {
			return
		}
		c.text = s
		c.view.Send(sel("setTitle:"), nsString(s))
	}
}

// put replaces what a text box holds. While the box is being typed in, the
// text lives in the window's shared editor: changing it there keeps the
// keyboard in the box.
func (c *widget) put(s string) {
	if ed := c.view.Send(sel("currentEditor")); ed != 0 {
		ed.Send(sel("setString:"), nsString(s))
		return
	}
	c.view.Send(sel("setStringValue:"), nsString(s))
}

// value is what is typed in a text box (or shown by a label).
func (c *widget) value() string {
	if c.kind != kindEdit && c.kind != kindLabel {
		return c.text
	}
	return goString(c.view.Send(sel("stringValue")))
}

// setLog replaces the text of a log view, keeping it scrolled to the end
// if it was there (or where the user scrolled to otherwise).
func (c *widget) setLog(s string) {
	if c.text == s {
		return
	}
	atEnd := c.text == ""
	if !atEnd {
		seen := objc.Send[nsRect](c.view, sel("documentVisibleRect"))
		all := objc.Send[nsRect](c.ctl, sel("frame"))
		atEnd = seen.Y+seen.H >= all.H-4
	}
	c.text = s
	c.ctl.Send(sel("setString:"), nsString(s))
	if atEnd {
		c.ctl.Send(sel("scrollToEndOfDocument:"), objc.ID(0))
	}
}

func (c *widget) show(on bool) {
	if c.shown == on {
		return
	}
	c.shown = on
	c.view.Send(sel("setHidden:"), !on)
}

// visible reports whether the control and everything it sits in is shown.
func (c *widget) visible() bool {
	return !objc.Send[bool](c.view, sel("isHiddenOrHasHiddenAncestor"))
}

func (c *widget) enable(on bool) {
	switch c.kind {
	case kindButton, kindCheck, kindCombo, kindEdit, kindSlider, kindTabs, kindList:
		c.ctl.Send(sel("setEnabled:"), on)
	}
}

func (c *widget) focus() { c.ui.win.Send(sel("makeFirstResponder:"), c.ctl) }

// hasFocus reports whether the keyboard is in this control.
func (c *widget) hasFocus() bool {
	if c.kind == kindEdit {
		return c.view.Send(sel("currentEditor")) != 0
	}
	return c.ui.win.Send(sel("firstResponder")) == c.ctl
}

func (c *widget) limit(chars int) { c.max = chars }

func (c *widget) checked() bool { return objc.Send[int](c.view, sel("state")) == 1 }

func (c *widget) setChecked(on bool) {
	if c.checked() == on {
		return
	}
	state := 0
	if on {
		state = 1
	}
	c.view.Send(sel("setState:"), state)
}

// setColor changes the colour of a label's text.
func (c *widget) setColor(col colorKind) {
	if c.kind == kindLabel {
		c.view.Send(sel("setTextColor:"), nsColor(col))
	}
}

// setChoices fills a drop-down list and selects value.
func (c *widget) setChoices(list []window.Choice, value string) {
	same := len(list) == len(c.values)
	for i := 0; same && i < len(list); i++ {
		same = list[i].Value == c.values[i]
	}
	was := c.ui.filling
	c.ui.filling = true
	defer func() { c.ui.filling = was }()
	if !same || c.lines != choiceLabels(list) {
		c.view.Send(sel("removeAllItems"))
		// Through the menu: the button's own "add" drops entries that read
		// the same.
		menu := c.view.Send(sel("menu"))
		c.values = c.values[:0]
		for _, ch := range list {
			menu.Send(sel("addItemWithTitle:action:keyEquivalent:"), nsString(ch.Label), objc.SEL(0), nsString(""))
			c.values = append(c.values, ch.Value)
		}
		c.lines = choiceLabels(list)
	}
	pick := 0
	for i, v := range c.values {
		if v == value {
			pick = i
		}
	}
	if len(c.values) > 0 && objc.Send[int](c.view, sel("indexOfSelectedItem")) != pick {
		c.view.Send(sel("selectItemAtIndex:"), pick)
	}
}

func choiceLabels(list []window.Choice) string {
	s := ""
	for _, c := range list {
		s += c.Label + "\n"
	}
	return s
}

// setEntries fills a text view with entries, one to a line.
func (c *widget) setEntries(entries []string) {
	s := strings.Join(entries, "\n")
	if c.text == s {
		return
	}
	c.text = s
	c.ctl.Send(sel("setString:"), nsString(s))
}

// choice is what the selected entry of a drop-down list saves.
func (c *widget) choice() string {
	if i := objc.Send[int](c.view, sel("indexOfSelectedItem")); i >= 0 && i < len(c.values) {
		return c.values[i]
	}
	return ""
}

// setLines fills a list, keeping the selected row.
func (c *widget) setLines(lines []string) {
	joined := ""
	for _, l := range lines {
		joined += l + "\n"
	}
	if joined == c.lines {
		return
	}
	c.lines = joined
	was := c.ui.filling
	c.ui.filling = true
	defer func() { c.ui.filling = was }()
	row := c.selected()
	c.rows = append([]string(nil), lines...)
	c.ctl.Send(sel("reloadData"))
	c.spread()
	if row >= 0 && row < len(lines) {
		c.selectRow(row)
	} else {
		c.ctl.Send(sel("deselectAll:"), objc.ID(0))
	}
}

// rowWidth is how many points across a list's row needs to show whole.
func (c *widget) rowWidth(row int) float64 {
	cell := c.ctl.Send(sel("preparedCellAtColumn:row:"), 0, row)
	if cell == 0 {
		return 0
	}
	return objc.Send[nsSize](cell, sel("cellSize")).W
}

// spread makes a list's column as wide as its longest row when a row is
// wider than the list shows. Such a row would end in "…" with the rest
// out of reach; this way the list scrolls sideways to it, and only then.
func (c *widget) spread() {
	if c.kind != kindList {
		return
	}
	fits := px(c.w) - 24
	width, scrolls := fits, false
	seen := objc.Send[nsRect](c.view, sel("documentVisibleRect")).W
	for row := range c.rows {
		need := math.Ceil(c.rowWidth(row))
		from := objc.Send[nsRect](c.ctl, sel("frameOfCellAtColumn:row:"), 0, row).X
		if need > fits || from+need > seen {
			scrolls = true
		}
		width = max(width, need+4)
	}
	if !scrolls {
		width = fits
	}
	c.view.Send(sel("setHasHorizontalScroller:"), scrolls)
	if width != objc.Send[float64](c.col, sel("width")) {
		c.col.Send(sel("setWidth:"), width)
	}
}

func (c *widget) selectRow(row int) {
	c.ctl.Send(sel("selectRowIndexes:byExtendingSelection:"), cls("NSIndexSet").Send(sel("indexSetWithIndex:"), row), false)
}

// selected is the selected row of a list or tab strip, or -1.
func (c *widget) selected() int {
	if c.kind == kindTabs {
		return objc.Send[int](c.view, sel("selectedSegment"))
	}
	return objc.Send[int](c.ctl, sel("selectedRow"))
}

func (c *widget) selectTab(i int) {
	c.view.Send(sel("setSelectedSegment:"), i)
	if c.onChange != nil {
		c.onChange()
	}
}

func (c *widget) pos() int {
	return int(math.Round(objc.Send[float64](c.view, sel("doubleValue"))))
}

// setPos moves a slider, widening its range if the value is outside it.
func (c *widget) setPos(v, lo, hi int) {
	was := c.ui.filling
	c.ui.filling = true
	c.view.Send(sel("setMinValue:"), float64(min(lo, v)))
	c.view.Send(sel("setMaxValue:"), float64(max(hi, v)))
	c.view.Send(sel("setDoubleValue:"), float64(v))
	c.ui.filling = was
}

// setQR shows the QR code for text (nothing if text is empty).
func (c *widget) setQR(text string) {
	if c.text == text {
		return
	}
	c.text = text
	c.qr = nil
	if text != "" {
		c.qr, _ = window.QRModules(text)
	}
	var img objc.ID
	if data := qrPNG(c.qr); len(data) > 0 {
		ns := cls("NSData").Send(sel("dataWithBytes:length:"), unsafe.Pointer(&data[0]), len(data))
		runtime.KeepAlive(data)
		img = cls("NSImage").Send(sel("alloc")).Send(sel("initWithData:"), ns)
	}
	c.view.Send(sel("setImage:"), img)
	if img != 0 {
		img.Send(sel("release"))
	}
}

// qrPNG draws a QR code black on white (the grid brings its own white
// border), large enough to stay sharp when the window sizes it.
func qrPNG(modules [][]bool) []byte {
	n := len(modules)
	if n == 0 {
		return nil
	}
	const cell, margin = 12, 0
	side := (n + 2*margin) * cell
	img := image.NewGray(image.Rect(0, 0, side, side))
	for i := range img.Pix {
		img.Pix[i] = 0xFF
	}
	for y, row := range modules {
		for x, dark := range row {
			if !dark {
				continue
			}
			for dy := 0; dy < cell; dy++ {
				for dx := 0; dx < cell; dx++ {
					img.SetGray((x+margin)*cell+dx, (y+margin)*cell+dy, color.Gray{})
				}
			}
		}
	}
	var buf bytes.Buffer
	if png.Encode(&buf, img) != nil {
		return nil
	}
	return buf.Bytes()
}

// ---- window-level helpers ----

// ask shows a Yes/No question on top of the window.
func (u *ui) ask(text string) bool {
	if u.answer != nil {
		return u.answer(text)
	}
	alert := cls("NSAlert").Send(sel("new"))
	defer alert.Send(sel("release"))
	alert.Send(sel("setMessageText:"), nsString(text))
	alert.Send(sel("addButtonWithTitle:"), nsString("Yes"))
	alert.Send(sel("addButtonWithTitle:"), nsString("No"))
	u.alert = alert
	defer func() { u.alert = 0 }()
	const firstButton = 1000
	return objc.Send[int](alert, sel("runModal")) == firstButton
}

// copyText puts text on the clipboard.
func (u *ui) copyText(text string) error {
	board := cls("NSPasteboard").Send(sel("generalPasteboard"))
	board.Send(sel("clearContents"))
	if !objc.Send[bool](board, sel("setString:forType:"), nsString(text), nsString("public.utf8-plain-text")) {
		return errors.New("the clipboard did not take the text")
	}
	return nil
}

// need is how tall a label has to be to show all of its words at the
// width it has, in layout units (0 with no words).
func (c *widget) need() int {
	if c.kind != kindLabel || c.text == "" {
		return 0
	}
	size := objc.Send[nsSize](c.view.Send(sel("cell")), sel("cellSizeForBounds:"), nsRect{0, 0, px(c.w), 10000})
	// One unit to spare: a frame a fraction short drops the whole last line.
	return int(math.Ceil(size.H/layoutScale)) + 1
}

// moveTo puts a control at another height down its parent, as tall as
// given: how a screen makes room for text that turned out long.
func (c *widget) moveTo(y, h int) {
	if c.y == y && c.h == h {
		return
	}
	c.y, c.h = y, h
	c.view.Send(sel("setFrame:"), c.ui.frame(c))
}

// overflow is how many points a control's words are wider and taller than
// the control: above zero, some of them are cut off.
func (c *widget) overflow() (wide, tall float64) {
	const far = 10000
	switch c.kind {
	case kindLabel:
		if c.text == "" {
			return 0, 0
		}
		bounds := nsRect{0, 0, far, far}
		if c.wraps {
			bounds.W = px(c.w)
		}
		need := objc.Send[nsSize](c.view.Send(sel("cell")), sel("cellSizeForBounds:"), bounds)
		return need.W - px(c.w), need.H - px(c.h)
	case kindButton, kindCheck, kindTabs:
		need := objc.Send[nsSize](c.view.Send(sel("cell")), sel("cellSize"))
		return need.W - px(c.w), 0
	case kindList:
		// A row wider than its place in the table ends in "…". A row
		// that ends past what the list shows is only fine when the list
		// can scroll sideways as far as the row goes.
		table := objc.Send[nsRect](c.ctl, sel("frame"))
		seen := objc.Send[nsRect](c.view, sel("documentVisibleRect"))
		scrolls := objc.Send[bool](c.view, sel("hasHorizontalScroller"))
		for row := range c.rows {
			place := objc.Send[nsRect](c.ctl, sel("frameOfCellAtColumn:row:"), 0, row)
			need := c.rowWidth(row)
			wide = max(wide, need-place.W)
			if end := place.X + need; end > seen.W+1 && !(scrolls && table.W+1 >= end) {
				wide = max(wide, end-seen.W)
			}
		}
		return wide, 0
	}
	return 0, 0
}
