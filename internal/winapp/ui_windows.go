//go:build windows

package winapp

import (
	"errors"
	"math"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/coral-coder/windstream/internal/window"
)

// A small layer over the standard Windows controls (user32, gdi32,
// comctl32) for the Windstream window: an ordinary native window with
// ordinary buttons and text boxes. Everything here runs on the window's
// own thread; other goroutines hand work over with ui.post.

var (
	gdi32    = windows.NewLazySystemDLL("gdi32.dll")
	comctl32 = windows.NewLazySystemDLL("comctl32.dll")

	procRegisterClassExW      = user32.NewProc("RegisterClassExW")
	procCreateWindowExW       = user32.NewProc("CreateWindowExW")
	procDefWindowProcW        = user32.NewProc("DefWindowProcW")
	procDestroyWindow         = user32.NewProc("DestroyWindow")
	procGetMessageW           = user32.NewProc("GetMessageW")
	procTranslateMessage      = user32.NewProc("TranslateMessage")
	procDispatchMessageW      = user32.NewProc("DispatchMessageW")
	procIsDialogMessageW      = user32.NewProc("IsDialogMessageW")
	procPostQuitMessage       = user32.NewProc("PostQuitMessage")
	procPostMessageW          = user32.NewProc("PostMessageW")
	procSetWindowTextW        = user32.NewProc("SetWindowTextW")
	procGetWindowTextW        = user32.NewProc("GetWindowTextW")
	procGetWindowTextLengthW  = user32.NewProc("GetWindowTextLengthW")
	procEnableWindow          = user32.NewProc("EnableWindow")
	procIsWindowVisible       = user32.NewProc("IsWindowVisible")
	procSetFocus              = user32.NewProc("SetFocus")
	procGetFocus              = user32.NewProc("GetFocus")
	procIsChild               = user32.NewProc("IsChild")
	procSetTimer              = user32.NewProc("SetTimer")
	procKillTimer             = user32.NewProc("KillTimer")
	procLoadCursorW           = user32.NewProc("LoadCursorW")
	procGetDC                 = user32.NewProc("GetDC")
	procReleaseDC             = user32.NewProc("ReleaseDC")
	procSetWindowPos          = user32.NewProc("SetWindowPos")
	procAdjustWindowRectEx    = user32.NewProc("AdjustWindowRectEx")
	procAdjustWindowRectExDpi = user32.NewProc("AdjustWindowRectExForDpi")
	procGetDpiForWindow       = user32.NewProc("GetDpiForWindow")
	procSystemParametersInfoW = user32.NewProc("SystemParametersInfoW")
	procInvalidateRect        = user32.NewProc("InvalidateRect")
	procFillRect              = user32.NewProc("FillRect")
	procOpenClipboard         = user32.NewProc("OpenClipboard")
	procEmptyClipboard        = user32.NewProc("EmptyClipboard")
	procSetClipboardData      = user32.NewProc("SetClipboardData")
	procCloseClipboard        = user32.NewProc("CloseClipboard")
	procGetWindowRect         = user32.NewProc("GetWindowRect")
	procDrawTextW             = user32.NewProc("DrawTextW")
	procMonitorFromWindow     = user32.NewProc("MonitorFromWindow")
	procGetMonitorInfoW       = user32.NewProc("GetMonitorInfoW")

	procCreateFontW      = gdi32.NewProc("CreateFontW")
	procDeleteObject     = gdi32.NewProc("DeleteObject")
	procGetStockObject   = gdi32.NewProc("GetStockObject")
	procSetBkMode        = gdi32.NewProc("SetBkMode")
	procSetBkColor       = gdi32.NewProc("SetBkColor")
	procSetTextColor     = gdi32.NewProc("SetTextColor")
	procGetDeviceCaps    = gdi32.NewProc("GetDeviceCaps")
	procCreateSolidBrush = gdi32.NewProc("CreateSolidBrush")
	procSelectObject     = gdi32.NewProc("SelectObject")
	procTextExtentExW    = gdi32.NewProc("GetTextExtentExPointW")
	procTextExtentW      = gdi32.NewProc("GetTextExtentPoint32W")

	procInitCommonControlsEx = comctl32.NewProc("InitCommonControlsEx")

	procGlobalAlloc  = kernel32.NewProc("GlobalAlloc")
	procGlobalLock   = kernel32.NewProc("GlobalLock")
	procGlobalUnlock = kernel32.NewProc("GlobalUnlock")
	procGlobalFree   = kernel32.NewProc("GlobalFree")
)

const (
	wmDestroy        = 0x0002
	wmClose          = 0x0010
	wmSetFont        = 0x0030
	wmDrawItem       = 0x002B
	wmNotify         = 0x004E
	wmCommand        = 0x0111
	wmTimer          = 0x0113
	wmHScroll        = 0x0114
	wmCtlColorEdit   = 0x0133
	wmCtlColorBtn    = 0x0135
	wmCtlColorStatic = 0x0138
	wmDpiChanged     = 0x02E0
	wmSize           = 0x0005
	wmUser           = 0x0400
	wmAppRun         = 0x8000 + 1 // WM_APP+1: run what ui.post queued
	dmGetDefID       = wmUser     // which button Enter presses
	dcHasDefID       = 0x534B

	wsChild        = 0x40000000
	wsVisible      = 0x10000000
	wsClipChildren = 0x02000000
	wsCaption      = 0x00C00000
	wsSysMenu      = 0x00080000
	wsMinimizeBox  = 0x00020000
	wsTabStop      = 0x00010000
	wsVScroll      = 0x00200000
	wsHScroll      = 0x00100000
	wsExClientEdge = 0x00000200
	wsExCtlParent  = 0x00010000

	ssNoPrefix  = 0x0080
	ssCenter    = 0x0001
	ssOwnerDraw = 0x000D

	esPassword    = 0x0020
	esMultiline   = 0x0004
	esAutoVScroll = 0x0040
	esAutoHScroll = 0x0080
	esReadOnly    = 0x0800
	esNumber      = 0x2000

	bsDefPushButton = 0x0001
	bsAutoCheckBox  = 0x0003
	bsMultiline     = 0x2000

	cbsDropDownList = 0x0003
	lbsNotify       = 0x0001
	lbsNoIntegral   = 0x0100
	tbsNoTicks      = 0x0010

	bnClicked    = 0
	enChange     = 0x0300
	cbnSelChange = 1
	lbnSelChange = 1
	tcnSelChange = -551

	bmGetCheck      = 0x00F0
	bmSetCheck      = 0x00F1
	bmClick         = 0x00F5
	emSetLimitText  = 0x00C5
	emGetLineCount  = 0x00BA
	emGetFirstLine  = 0x00CE
	emLineScroll    = 0x00B6
	emSetSel        = 0x00B1
	cbAddString     = 0x0143
	cbGetCurSel     = 0x0147
	cbResetContent  = 0x014B
	cbSetCurSel     = 0x014E
	lbAddString     = 0x0180
	lbResetContent  = 0x0184
	lbSetCurSel     = 0x0186
	lbGetCurSel     = 0x0188
	lbSetHorzExtent = 0x0194
	tcmInsertItemW  = 0x133E
	tcmGetCurSel    = 0x130B
	tcmSetCurSel    = 0x130C
	tbmGetPos       = wmUser
	tbmSetPos       = wmUser + 5
	tbmSetRangeMin  = wmUser + 7
	tbmSetRangeMax  = wmUser + 8
	tbmSetPageSize  = wmUser + 21
	swHide          = 0
	swShowWnd       = 5
	swpNoZOrder     = 0x0004
	swpNoActivate   = 0x0010
	swpNoMove       = 0x0002
	swpNoSize       = 0x0001
	swpNoCopyBits   = 0x0100
	dtWordBreak     = 0x0010
	dtExpandTabs    = 0x0040
	dtCalcRect      = 0x0400
	dtNoPrefix      = 0x0800
	cfUnicodeText   = 13
	gmemMoveable    = 0x0002
	spiGetWorkArea  = 0x0030
	logPixelsX      = 88
	whiteBrushStock = 0
	idcArrow        = 32512
	cwUseDefault    = 0x80000000
)

// Colours (0x00BBGGRR).
const (
	colText  = 0x00201A1A
	colMuted = 0x00706B6B
	colError = 0x002020C0
	colGood  = 0x00207A20
	colWarn  = 0x000060B0
	colLink  = 0x00A85A0F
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

type rect struct{ left, top, right, bottom int32 }

type msgT struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      struct{ x, y int32 }
	private uint32
}

type wndClassEx struct {
	size       uint32
	style      uint32
	wndProc    uintptr
	clsExtra   int32
	wndExtra   int32
	instance   windows.Handle
	icon       uintptr
	cursor     uintptr
	background uintptr
	menuName   *uint16
	className  *uint16
	iconSm     uintptr
}

type drawItem struct {
	ctlType, ctlID, itemID, itemAction, itemState uint32
	hwndItem                                      uintptr
	hdc                                           uintptr
	rc                                            rect
	itemData                                      uintptr
}

type nmhdr struct {
	hwndFrom uintptr
	idFrom   uintptr
	code     int32
}

type tcItem struct {
	mask, state, stateMask uint32
	text                   *uint16
	textMax, image         int32
	lParam                 uintptr
}

// ptr turns an address Windows handed over in a message into a pointer.
func ptr(p uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&p)) }

func utf16(s string) *uint16 {
	p, err := windows.UTF16PtrFromString(s)
	if err != nil { // a NUL inside: cut there
		for i := 0; i < len(s); i++ {
			if s[i] == 0 {
				p, _ = windows.UTF16PtrFromString(s[:i])
				break
			}
		}
	}
	return p
}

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
)

// widget is one control (or a box holding controls).
type widget struct {
	ui         *ui
	parent     *widget // the box it is in; nil for a whole screen
	hwnd       uintptr
	id         int
	kind       widgetKind
	x, y, w, h int // in layout units, inside its parent
	font       fontKind
	color      uint32
	text       string
	drawn      string // kindLabel: text as the control shows it, overlong words broken
	shown      bool
	onClick    func()
	onChange   func()
	qr         [][]bool // kindPicture
	values     []string // kindCombo: what each entry saves
	lines      string   // kindList: what is shown, to skip needless refills
}

// ui is the window.
type ui struct {
	hwnd    uintptr
	scale   float64 // pixels per layout unit
	clientW int     // layout units
	clientH int
	fonts   [fontCount]uintptr
	white   uintptr
	black   uintptr
	byID    map[int]*widget
	byHwnd  map[uintptr]*widget
	all     []*widget
	nextID  int
	// defaultID is the button Enter presses on the screen showing.
	defaultID int
	onTimer   func()
	// onScale runs after everything was drawn at a new size (the window
	// moved to a screen with another scale): what was laid out by the
	// size of its words is laid out again.
	onScale func()
	scaling bool
	iconic  bool // minimized
	filling bool // the window itself is changing fields: not the user's edit

	mu    sync.Mutex
	queue []func()
}

var (
	theUI        *ui // the one window of this process
	registerOnce sync.Once
	registerErr  error
	wndProcPtr   = syscall.NewCallback(wndProc)
)

const windowClass = "WindstreamWindow"

func registerWindowClass() error {
	registerOnce.Do(func() {
		icc := struct{ size, icc uint32 }{8, 0x4000 | 0x8 | 0x4} // standard, tab and bar classes
		_, _, _ = procInitCommonControlsEx.Call(uintptr(unsafe.Pointer(&icc)))
		var hinst windows.Handle
		_ = windows.GetModuleHandleEx(0, nil, &hinst)
		cursor, _, _ := procLoadCursorW.Call(0, idcArrow)
		white, _, _ := procGetStockObject.Call(whiteBrushStock)
		wc := wndClassEx{wndProc: wndProcPtr, instance: hinst, cursor: cursor, background: white, className: utf16(windowClass)}
		wc.size = uint32(unsafe.Sizeof(wc))
		if r, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
			registerErr = err
		}
	})
	return registerErr
}

// newUI creates the (hidden) window with a client area of w by h layout
// units, scaled for the screen and shrunk if the screen is smaller.
func newUI(title string, w, h int) (*ui, error) {
	if err := registerWindowClass(); err != nil {
		return nil, err
	}
	u := &ui{clientW: w, clientH: h, byID: map[int]*widget{}, byHwnd: map[uintptr]*widget{}, nextID: 5000, scale: 1}
	u.white, _, _ = procGetStockObject.Call(whiteBrushStock)
	u.black, _, _ = procCreateSolidBrush.Call(0x00000000)
	var hinst windows.Handle
	_ = windows.GetModuleHandleEx(0, nil, &hinst)
	const style = wsCaption | wsSysMenu | wsMinimizeBox | wsClipChildren
	hwnd, _, err := procCreateWindowExW.Call(wsExCtlParent, uintptr(unsafe.Pointer(utf16(windowClass))), uintptr(unsafe.Pointer(utf16(title))),
		style, cwUseDefault, cwUseDefault, 400, 300, 0, 0, uintptr(hinst), 0)
	if hwnd == 0 {
		return nil, err
	}
	u.hwnd = hwnd
	theUI = u
	u.fit(nil)
	return u, nil
}

func (u *ui) dpi() int {
	if procGetDpiForWindow.Find() == nil {
		if d, _, _ := procGetDpiForWindow.Call(u.hwnd); d != 0 {
			return int(d)
		}
	}
	dc, _, _ := procGetDC.Call(u.hwnd)
	if dc == 0 {
		return 96
	}
	defer procReleaseDC.Call(u.hwnd, dc)
	if d, _, _ := procGetDeviceCaps.Call(dc, logPixelsX); d != 0 {
		return int(d)
	}
	return 96
}

// outer is the whole window's size for the client area at scale.
func (u *ui) outer(scale float64, dpi int) (w, h int32) {
	const style = wsCaption | wsSysMenu | wsMinimizeBox | wsClipChildren
	r := rect{0, 0, int32(float64(u.clientW)*scale + 0.5), int32(float64(u.clientH)*scale + 0.5)}
	if procAdjustWindowRectExDpi.Find() == nil {
		_, _, _ = procAdjustWindowRectExDpi.Call(uintptr(unsafe.Pointer(&r)), style, 0, wsExCtlParent, uintptr(dpi))
	} else {
		_, _, _ = procAdjustWindowRectEx.Call(uintptr(unsafe.Pointer(&r)), style, 0, wsExCtlParent)
	}
	return r.right - r.left, r.bottom - r.top
}

// fit sizes the window (and everything in it) for the screen's scale. at
// is where Windows wants the window after it moved to another screen; nil
// centres it.
func (u *ui) fit(at *rect) {
	dpi := u.dpi()
	scale := float64(dpi) / 96
	var work rect
	_, _, _ = procSystemParametersInfoW.Call(spiGetWorkArea, 0, uintptr(unsafe.Pointer(&work)), 0)
	ww, wh := work.right-work.left, work.bottom-work.top
	w, h := u.outer(scale, dpi)
	if ww > 200 && wh > 200 && (w > ww || h > wh) {
		// A small or heavily scaled screen: draw everything smaller rather
		// than let the bottom of the window fall off the screen.
		shrink := min(float64(ww)/float64(w), float64(wh)/float64(h)) * 0.98
		scale *= shrink
		w, h = u.outer(scale, dpi)
	}
	changed := scale != u.scale || u.fonts[fontBody] == 0
	u.scale = scale
	x, y := work.left+(ww-w)/2, work.top+(wh-h)/2
	if at != nil {
		x, y = at.left, at.top
	}
	_, _, _ = procSetWindowPos.Call(u.hwnd, 0, uintptr(x), uintptr(y), uintptr(w), uintptr(h), swpNoZOrder|swpNoActivate)
	if changed {
		u.makeFonts()
		for _, c := range u.all {
			c.place()
		}
		if u.onScale != nil && !u.scaling {
			u.scaling = true
			u.onScale()
			u.scaling = false
		}
	}
}

// grow makes the inside of the window h layout units tall if it is less,
// leaving the window where it is (moved up if its bottom would fall off
// the screen it is on). It reports whether the window is that tall now: a
// minimized window is not sized (it would come back at its old size), so
// ask again when it is back, which onScale does.
func (u *ui) grow(h int) bool {
	if h <= u.clientH {
		return true
	}
	if r, _, _ := procIsIconic.Call(u.hwnd); r != 0 {
		return false
	}
	u.clientH = h
	var r rect
	_, _, _ = procGetWindowRect.Call(u.hwnd, uintptr(unsafe.Pointer(&r)))
	u.fit(&r)
	_, _, _ = procGetWindowRect.Call(u.hwnd, uintptr(unsafe.Pointer(&r)))
	mi := struct {
		size          uint32
		monitor, work rect
		flags         uint32
	}{}
	mi.size = uint32(unsafe.Sizeof(mi))
	m, _, _ := procMonitorFromWindow.Call(u.hwnd, 2 /* the nearest screen */)
	if ok, _, _ := procGetMonitorInfoW.Call(m, uintptr(unsafe.Pointer(&mi))); m == 0 || ok == 0 {
		return true
	}
	if over := r.bottom - mi.work.bottom; over > 0 && r.top > mi.work.top {
		y := max(mi.work.top, r.top-over)
		_, _, _ = procSetWindowPos.Call(u.hwnd, 0, uintptr(r.left), uintptr(y), 0, 0, swpNoZOrder|swpNoActivate|swpNoSize)
	}
	return true
}

// measuring runs fn with a drawing context that has font selected.
func (u *ui) measuring(font fontKind, fn func(hdc uintptr)) {
	hdc, _, _ := procGetDC.Call(u.hwnd)
	if hdc == 0 {
		return
	}
	old, _, _ := procSelectObject.Call(hdc, u.fonts[font])
	fn(hdc)
	_, _, _ = procSelectObject.Call(hdc, old)
	_, _, _ = procReleaseDC.Call(u.hwnd, hdc)
}

// wrapped is text with every word that is wider than width pixels broken
// over lines. A label only starts a new line between words and cuts off
// the rest of a longer one: a web address or a file path in an error.
func (u *ui) wrapped(text string, font fontKind, width int) string {
	if width <= 0 || text == "" {
		return text
	}
	space := func(r rune) bool { return r <= ' ' }
	var b strings.Builder
	broken := false
	u.measuring(font, func(hdc uintptr) {
		for rest := text; rest != ""; {
			n := strings.IndexFunc(rest, func(r rune) bool { return !space(r) })
			if n < 0 {
				n = len(rest)
			}
			b.WriteString(rest[:n]) // spaces and line ends stay as they are
			rest = rest[n:]
			n = strings.IndexFunc(rest, space)
			if n < 0 {
				n = len(rest)
			}
			word := rest[:n]
			rest = rest[n:]
			units, err := windows.UTF16FromString(word)
			if err != nil || len(units) < 2 {
				b.WriteString(word)
				continue
			}
			for units = units[:len(units)-1]; len(units) > 0; {
				var fits int32
				var size struct{ cx, cy int32 }
				ok, _, _ := procTextExtentExW.Call(hdc, uintptr(unsafe.Pointer(&units[0])), uintptr(len(units)), uintptr(width),
					uintptr(unsafe.Pointer(&fits)), 0, uintptr(unsafe.Pointer(&size)))
				if ok == 0 || int(fits) >= len(units) {
					b.WriteString(windows.UTF16ToString(units))
					break
				}
				k := max(int(fits), 1)
				if units[k-1] >= 0xD800 && units[k-1] < 0xDC00 {
					// Never between the two halves of one character.
					if k > 1 {
						k--
					} else {
						k = 2
					}
				}
				b.WriteString(windows.UTF16ToString(units[:k]))
				b.WriteString("\r\n")
				units = units[k:]
				broken = true
			}
		}
	})
	if !broken {
		return text
	}
	return b.String()
}

func (u *ui) px(v int) int { return int(float64(v)*u.scale + 0.5) }

func (u *ui) makeFonts() {
	old := u.fonts
	mk := func(pt float64, weight int, face string) uintptr {
		height := -int32(pt*96/72*u.scale + 0.5)
		f, _, _ := procCreateFontW.Call(uintptr(height), 0, 0, 0, uintptr(weight), 0, 0, 0, 1 /* DEFAULT_CHARSET */, 0, 0, 5, /* CLEARTYPE_QUALITY */
			0, uintptr(unsafe.Pointer(utf16(face))))
		return f
	}
	u.fonts[fontBody] = mk(9, 400, "Segoe UI")
	u.fonts[fontBold] = mk(9, 600, "Segoe UI")
	u.fonts[fontTitle] = mk(16, 600, "Segoe UI")
	u.fonts[fontBig] = mk(12, 600, "Segoe UI")
	u.fonts[fontMono] = mk(9.5, 400, "Consolas")
	for _, f := range old {
		if f != 0 {
			_, _, _ = procDeleteObject.Call(f)
		}
	}
}

// post runs fn on the window's thread. Safe from any goroutine.
func (u *ui) post(fn func()) {
	u.mu.Lock()
	u.queue = append(u.queue, fn)
	u.mu.Unlock()
	_, _, _ = procPostMessageW.Call(u.hwnd, wmAppRun, 0, 0)
}

func (u *ui) runQueued() {
	u.mu.Lock()
	q := u.queue
	u.queue = nil
	u.mu.Unlock()
	for _, fn := range q {
		fn()
	}
}

// run shows the window and handles its messages until it is closed.
func (u *ui) run() {
	_, _, _ = procShowWindow.Call(u.hwnd, swShowWnd)
	var m msgT
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		// Tab, Shift+Tab, Enter and the arrow keys move between and press
		// controls like in any Windows dialog.
		if r, _, _ := procIsDialogMessageW.Call(u.hwnd, uintptr(unsafe.Pointer(&m))); r != 0 {
			continue
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	if theUI == u {
		theUI = nil
	}
	for _, f := range u.fonts {
		if f != 0 {
			_, _, _ = procDeleteObject.Call(f)
		}
	}
	_, _, _ = procDeleteObject.Call(u.black)
}

// close closes the window (and ends run). Window thread only; other
// goroutines use u.post(u.close).
func (u *ui) close() { _, _, _ = procDestroyWindow.Call(u.hwnd) }

func (u *ui) startTimer(every uint32, fn func()) {
	u.onTimer = fn
	_, _, _ = procSetTimer.Call(u.hwnd, 1, uintptr(every), 0)
}

func wndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	u := theUI
	if u == nil {
		r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
		return r
	}
	switch msg {
	case wmCommand:
		id, code := int(wParam&0xFFFF), int(wParam>>16&0xFFFF)
		if lParam == 0 && id == idOK && u.defaultID != 0 {
			id, code = u.defaultID, bnClicked // Enter with no default button known to Windows
		}
		if c := u.byID[id]; c != nil {
			c.command(code)
			return 0
		}
	case wmNotify:
		if h := (*nmhdr)(ptr(lParam)); h != nil && h.code == tcnSelChange {
			if c := u.byHwnd[h.hwndFrom]; c != nil && c.onChange != nil {
				c.onChange()
			}
			return 0
		}
	case wmHScroll:
		if c := u.byHwnd[lParam]; c != nil && c.kind == kindSlider && c.onChange != nil && !u.filling {
			c.onChange()
		}
	case wmCtlColorStatic, wmCtlColorBtn:
		col := uint32(colText)
		if c := u.byHwnd[lParam]; c != nil && c.color != 0 {
			col = c.color
		}
		_, _, _ = procSetTextColor.Call(wParam, uintptr(col))
		_, _, _ = procSetBkColor.Call(wParam, 0x00FFFFFF)
		_, _, _ = procSetBkMode.Call(wParam, 2 /* OPAQUE */)
		return u.white
	case wmDrawItem:
		if d := (*drawItem)(ptr(lParam)); d != nil {
			if c := u.byHwnd[d.hwndItem]; c != nil && c.kind == kindPicture {
				c.paintQR(d.hdc, d.rc)
				return 1
			}
		}
	case dmGetDefID:
		if hwnd == u.hwnd && u.defaultID != 0 {
			return uintptr(dcHasDefID)<<16 | uintptr(u.defaultID)
		}
	case wmTimer:
		if hwnd == u.hwnd && u.onTimer != nil {
			u.onTimer()
			return 0
		}
	case wmAppRun:
		if hwnd == u.hwnd {
			u.runQueued()
			return 0
		}
	case wmDpiChanged:
		if hwnd == u.hwnd {
			u.fit((*rect)(ptr(lParam)))
			return 0
		}
	case wmSize:
		if hwnd == u.hwnd {
			was := u.iconic
			u.iconic = wParam == 1 // SIZE_MINIMIZED
			if was && !u.iconic && u.onScale != nil && !u.scaling {
				// Back from the taskbar: what could not grow meanwhile does now.
				u.scaling = true
				u.onScale()
				u.scaling = false
			}
		}
	case wmClose:
		if hwnd == u.hwnd {
			u.close()
			return 0
		}
	case wmDestroy:
		if hwnd == u.hwnd {
			_, _, _ = procKillTimer.Call(hwnd, 1)
			_, _, _ = procPostQuitMessage.Call(0)
			return 0
		}
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}

func (c *widget) command(code int) {
	switch c.kind {
	case kindButton:
		if code == bnClicked && c.onClick != nil {
			c.onClick()
		}
	case kindCheck:
		if code == bnClicked && !c.ui.filling {
			if c.onClick != nil {
				c.onClick()
			}
			if c.onChange != nil {
				c.onChange()
			}
		}
	case kindEdit:
		if code == enChange && c.onChange != nil && !c.ui.filling {
			c.onChange()
		}
	case kindCombo:
		if code == cbnSelChange && c.onChange != nil && !c.ui.filling {
			c.onChange()
		}
	case kindList:
		if code == lbnSelChange && c.onChange != nil && !c.ui.filling {
			c.onChange()
		}
	}
}

// ---- creating controls ----

func (u *ui) create(parent *widget, kind widgetKind, class, text string, style, exStyle uint32, id, x, y, w, h int, font fontKind) *widget {
	if id == 0 {
		u.nextID++
		id = u.nextID
	}
	c := &widget{ui: u, parent: parent, id: id, kind: kind, x: x, y: y, w: w, h: h, font: font, text: text, shown: style&wsVisible != 0}
	p := u.hwnd
	if parent != nil {
		p = parent.hwnd
	}
	if kind == kindLabel {
		c.drawn = u.wrapped(text, font, u.px(w))
		text = c.drawn
	}
	var hinst windows.Handle
	_ = windows.GetModuleHandleEx(0, nil, &hinst)
	c.hwnd, _, _ = procCreateWindowExW.Call(uintptr(exStyle), uintptr(unsafe.Pointer(utf16(class))), uintptr(unsafe.Pointer(utf16(text))),
		uintptr(style|wsChild), uintptr(u.px(x)), uintptr(u.px(y)), uintptr(u.px(w)), uintptr(u.px(h)), p, uintptr(id), uintptr(hinst), 0)
	u.byID[id], u.byHwnd[c.hwnd] = c, c
	u.all = append(u.all, c)
	if kind != kindBox {
		_, _, _ = procSendMessageW.Call(c.hwnd, wmSetFont, u.fonts[font], 0)
	}
	return c
}

// place puts the control where its layout says, at the current scale.
func (c *widget) place() {
	u := c.ui
	h := c.h
	_, _, _ = procSetWindowPos.Call(c.hwnd, 0, uintptr(u.px(c.x)), uintptr(u.px(c.y)), uintptr(u.px(c.w)), uintptr(u.px(h)), swpNoZOrder|swpNoActivate)
	if c.kind != kindBox {
		_, _, _ = procSendMessageW.Call(c.hwnd, wmSetFont, u.fonts[c.font], 1)
	}
	c.spread() // a list's rows are another width now
	if c.kind == kindLabel {
		// Words are another size now: an overlong one breaks elsewhere.
		if drawn := u.wrapped(c.text, c.font, u.px(c.w)); drawn != c.drawn {
			c.drawn = drawn
			_, _, _ = procSetWindowTextW.Call(c.hwnd, uintptr(unsafe.Pointer(utf16(drawn))))
		}
	}
}

// need is the height in layout units a label needs to show all of its
// words at its width (0 with no words).
func (c *widget) need() int {
	if c.kind != kindLabel || c.text == "" {
		return 0
	}
	u := c.ui
	var tall int32
	u.measuring(c.font, func(hdc uintptr) {
		rc := rect{right: int32(u.px(c.w))}
		_, _, _ = procDrawTextW.Call(hdc, uintptr(unsafe.Pointer(utf16(c.drawn))), ^uintptr(0), uintptr(unsafe.Pointer(&rc)),
			dtCalcRect|dtWordBreak|dtExpandTabs|dtNoPrefix)
		tall = rc.bottom
	})
	if tall <= 0 {
		return max(c.h, 18) // could not measure: leave it be
	}
	return int(math.Ceil(float64(tall)/u.scale)) + 1
}

// moveTo puts the control at y, h tall (layout units), in its parent.
func (c *widget) moveTo(y, h int) {
	if c.y == y && c.h == h {
		return
	}
	c.y, c.h = y, h
	u := c.ui
	_, _, _ = procSetWindowPos.Call(c.hwnd, 0, uintptr(u.px(c.x)), uintptr(u.px(c.y)), uintptr(u.px(c.w)), uintptr(u.px(c.h)),
		swpNoZOrder|swpNoActivate|swpNoCopyBits)
	_, _, _ = procInvalidateRect.Call(c.hwnd, 0, 1)
}

// box is an invisible area that holds one screen (or one tab) of controls,
// shown and hidden as a whole.
func (u *ui) box(parent *widget, x, y, w, h int) *widget {
	return u.create(parent, kindBox, windowClass, "", wsClipChildren, wsExCtlParent, 0, x, y, w, h, fontBody)
}

func (u *ui) label(parent *widget, x, y, w, h int, text string, font fontKind, color uint32) *widget {
	c := u.create(parent, kindLabel, "STATIC", text, wsVisible|ssNoPrefix, 0, 0, x, y, w, h, font)
	c.color = color
	return c
}

func (u *ui) centered(parent *widget, x, y, w, h int, text string, font fontKind, color uint32) *widget {
	c := u.create(parent, kindLabel, "STATIC", text, wsVisible|ssNoPrefix|ssCenter, 0, 0, x, y, w, h, font)
	c.color = color
	return c
}

// edit is a one-line text box; style adds esPassword, esNumber or
// esReadOnly.
func (u *ui) edit(parent *widget, id, x, y, w, h int, style uint32, font fontKind) *widget {
	return u.create(parent, kindEdit, "EDIT", "", wsVisible|wsTabStop|esAutoHScroll|style, wsExClientEdge, id, x, y, w, h, font)
}

// plainText is text the user can select and copy, with no box around it.
func (u *ui) plainText(parent *widget, id, x, y, w, h int, font fontKind, color uint32) *widget {
	c := u.create(parent, kindEdit, "EDIT", "", wsVisible|esAutoHScroll|esReadOnly, 0, id, x, y, w, h, font)
	c.color = color
	return c
}

// logView is a scrolling read-only text area.
func (u *ui) logView(parent *widget, x, y, w, h int) *widget {
	return u.create(parent, kindEdit, "EDIT", "", wsVisible|wsTabStop|wsVScroll|esMultiline|esAutoVScroll|esReadOnly, wsExClientEdge, 0, x, y, w, h, fontMono)
}

// textView is a scrolling read-only text area in the window's own font,
// for entries that can be longer than it is wide: they go on over the
// next line (a list would cut them off at its edge).
func (u *ui) textView(parent *widget, x, y, w, h int) *widget {
	return u.create(parent, kindEdit, "EDIT", "", wsVisible|wsTabStop|wsVScroll|esMultiline|esAutoVScroll|esReadOnly, wsExClientEdge, 0, x, y, w, h, fontBody)
}

func (u *ui) button(parent *widget, id, x, y, w, h int, text string, onClick func()) *widget {
	c := u.create(parent, kindButton, "BUTTON", text, wsVisible|wsTabStop, 0, id, x, y, w, h, fontBody)
	c.onClick = onClick
	return c
}

// primary is the button Enter presses on its screen.
func (u *ui) primary(parent *widget, id, x, y, w, h int, text string, onClick func()) *widget {
	c := u.create(parent, kindButton, "BUTTON", text, wsVisible|wsTabStop|bsDefPushButton, 0, id, x, y, w, h, fontBody)
	c.onClick = onClick
	return c
}

func (u *ui) check(parent *widget, x, y, w, h int, text string) *widget {
	return u.create(parent, kindCheck, "BUTTON", text, wsVisible|wsTabStop|bsAutoCheckBox|bsMultiline, 0, 0, x, y, w, h, fontBody)
}

// combo is a drop-down list; h is the height of the closed box.
func (u *ui) combo(parent *widget, x, y, w, h int) *widget {
	c := u.create(parent, kindCombo, "COMBOBOX", "", wsVisible|wsTabStop|wsVScroll|cbsDropDownList, 0, 0, x, y, w, h, fontBody)
	c.h = h + 240 // room for the list when it drops down
	c.place()
	return c
}

func (u *ui) list(parent *widget, x, y, w, h int) *widget {
	// (The bar to scroll sideways only shows when spread finds a row that
	// is wider than the list.)
	return u.create(parent, kindList, "LISTBOX", "", wsVisible|wsTabStop|wsVScroll|wsHScroll|lbsNotify|lbsNoIntegral, wsExClientEdge, 0, x, y, w, h, fontBody)
}

func (u *ui) slider(parent *widget, x, y, w, h, lo, hi int) *widget {
	c := u.create(parent, kindSlider, "msctls_trackbar32", "", wsVisible|wsTabStop|tbsNoTicks, 0, 0, x, y, w, h, fontBody)
	_, _, _ = procSendMessageW.Call(c.hwnd, tbmSetRangeMin, 0, uintptr(lo))
	_, _, _ = procSendMessageW.Call(c.hwnd, tbmSetRangeMax, 1, uintptr(hi))
	_, _, _ = procSendMessageW.Call(c.hwnd, tbmSetPageSize, 0, 5)
	return c
}

// picture shows a QR code.
func (u *ui) picture(parent *widget, x, y, w, h int) *widget {
	return u.create(parent, kindPicture, "STATIC", "", wsVisible|ssOwnerDraw, 0, 0, x, y, w, h, fontBody)
}

func (u *ui) tabs(parent *widget, x, y, w, h int, names []string) *widget {
	c := u.create(parent, kindTabs, "SysTabControl32", "", wsVisible|wsTabStop, 0, 0, x, y, w, h, fontBody)
	for i, n := range names {
		it := tcItem{mask: 1 /* TCIF_TEXT */, text: utf16(n)}
		_, _, _ = procSendMessageW.Call(c.hwnd, tcmInsertItemW, uintptr(i), uintptr(unsafe.Pointer(&it)))
	}
	return c
}

// ---- using controls ----

// setText changes what a label, button or text box says.
func (c *widget) setText(s string) {
	if c.kind == kindEdit {
		if c.value() == s { // leave the caret where the user put it
			return
		}
	} else if c.text == s {
		return
	}
	c.text = s
	if c.kind == kindLabel {
		c.drawn = c.ui.wrapped(s, c.font, c.ui.px(c.w))
		s = c.drawn
	}
	was := c.ui.filling
	c.ui.filling = true
	_, _, _ = procSetWindowTextW.Call(c.hwnd, uintptr(unsafe.Pointer(utf16(s))))
	c.ui.filling = was
}

// value is what is typed in a text box.
func (c *widget) value() string {
	n, _, _ := procGetWindowTextLengthW.Call(c.hwnd)
	if n == 0 {
		return ""
	}
	buf := make([]uint16, n+1)
	got, _, _ := procGetWindowTextW.Call(c.hwnd, uintptr(unsafe.Pointer(&buf[0])), n+1)
	return windows.UTF16ToString(buf[:got])
}

// setLog replaces the text of a log view, keeping it scrolled to the end
// if it was there (or where the user scrolled to otherwise).
func (c *widget) setLog(s string) {
	if c.text == s {
		return
	}
	lines, _, _ := procSendMessageW.Call(c.hwnd, emGetLineCount, 0, 0)
	first, _, _ := procSendMessageW.Call(c.hwnd, emGetFirstLine, 0, 0)
	visible := uintptr(max(c.h/15, 1))
	atEnd := c.text == "" || first+visible+1 >= lines
	c.text = s
	_, _, _ = procSetWindowTextW.Call(c.hwnd, uintptr(unsafe.Pointer(utf16(s))))
	if atEnd {
		first, _, _ = procSendMessageW.Call(c.hwnd, emGetLineCount, 0, 0)
	}
	_, _, _ = procSendMessageW.Call(c.hwnd, emLineScroll, 0, first)
}

// setEntries replaces what a text view shows, one entry to a line (longer
// ones go on over the next), leaving it where the user scrolled to.
func (c *widget) setEntries(entries []string) {
	s := strings.Join(entries, "\r\n")
	if c.text == s {
		return
	}
	first, _, _ := procSendMessageW.Call(c.hwnd, emGetFirstLine, 0, 0)
	c.text = s
	was := c.ui.filling
	c.ui.filling = true
	_, _, _ = procSetWindowTextW.Call(c.hwnd, uintptr(unsafe.Pointer(utf16(s))))
	c.ui.filling = was
	_, _, _ = procSendMessageW.Call(c.hwnd, emLineScroll, 0, first)
}

func (c *widget) show(on bool) {
	if c.shown == on {
		return
	}
	c.shown = on
	cmd := uintptr(swHide)
	if on {
		cmd = swShowWnd
	}
	_, _, _ = procShowWindow.Call(c.hwnd, cmd)
}

func (c *widget) visible() bool {
	r, _, _ := procIsWindowVisible.Call(c.hwnd)
	return r != 0
}

func (c *widget) enable(on bool) {
	v := uintptr(0)
	if on {
		v = 1
	}
	_, _, _ = procEnableWindow.Call(c.hwnd, v)
}

func (c *widget) focus() { _, _, _ = procSetFocus.Call(c.hwnd) }

// hasFocus reports whether the keyboard is in this control or (for a box)
// one inside it.
func (c *widget) hasFocus() bool {
	f, _, _ := procGetFocus.Call()
	if f == 0 {
		return false
	}
	if f == c.hwnd {
		return true
	}
	r, _, _ := procIsChild.Call(c.hwnd, f)
	return r != 0
}

func (c *widget) limit(chars int) {
	_, _, _ = procSendMessageW.Call(c.hwnd, emSetLimitText, uintptr(chars), 0)
}

func (c *widget) checked() bool {
	r, _, _ := procSendMessageW.Call(c.hwnd, bmGetCheck, 0, 0)
	return r == 1
}

func (c *widget) setChecked(on bool) {
	v := uintptr(0)
	if on {
		v = 1
	}
	if c.checked() != on {
		_, _, _ = procSendMessageW.Call(c.hwnd, bmSetCheck, v, 0)
	}
}

// setColor changes the colour of a label's text.
func (c *widget) setColor(col uint32) {
	if c.color == col {
		return
	}
	c.color = col
	_, _, _ = procInvalidateRect.Call(c.hwnd, 0, 1)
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
		_, _, _ = procSendMessageW.Call(c.hwnd, cbResetContent, 0, 0)
		c.values = c.values[:0]
		for _, ch := range list {
			_, _, _ = procSendMessageW.Call(c.hwnd, cbAddString, 0, uintptr(unsafe.Pointer(utf16(ch.Label))))
			c.values = append(c.values, ch.Value)
		}
		c.lines = choiceLabels(list)
	}
	sel := 0
	for i, v := range c.values {
		if v == value {
			sel = i
		}
	}
	if cur, _, _ := procSendMessageW.Call(c.hwnd, cbGetCurSel, 0, 0); int32(cur) != int32(sel) {
		_, _, _ = procSendMessageW.Call(c.hwnd, cbSetCurSel, uintptr(sel), 0)
	}
}

func choiceLabels(list []window.Choice) string {
	s := ""
	for _, c := range list {
		s += c.Label + "\n"
	}
	return s
}

// choice is what the selected entry of a drop-down list saves.
func (c *widget) choice() string {
	cur, _, _ := procSendMessageW.Call(c.hwnd, cbGetCurSel, 0, 0)
	if i := int(int32(cur)); i >= 0 && i < len(c.values) {
		return c.values[i]
	}
	return ""
}

// setLines fills a list box, keeping the selected row.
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
	sel := c.selected()
	_, _, _ = procSendMessageW.Call(c.hwnd, lbResetContent, 0, 0)
	for _, l := range lines {
		_, _, _ = procSendMessageW.Call(c.hwnd, lbAddString, 0, uintptr(unsafe.Pointer(utf16(l))))
	}
	if sel >= 0 && sel < len(lines) {
		_, _, _ = procSendMessageW.Call(c.hwnd, lbSetCurSel, uintptr(sel), 0)
	}
	c.spread()
}

// spread tells a list box how wide its widest row is, so that a row that
// is wider than the list can be scrolled to instead of being cut off at
// the edge (the list shows the bar for it by itself, only then).
func (c *widget) spread() {
	if c.kind != kindList {
		return
	}
	u := c.ui
	widest := 0
	u.measuring(c.font, func(hdc uintptr) {
		for _, l := range strings.Split(c.lines, "\n") {
			units, err := windows.UTF16FromString(l)
			if err != nil || len(units) < 2 {
				continue
			}
			var size struct{ cx, cy int32 }
			if ok, _, _ := procTextExtentW.Call(hdc, uintptr(unsafe.Pointer(&units[0])), uintptr(len(units)-1), uintptr(unsafe.Pointer(&size))); ok != 0 {
				widest = max(widest, int(size.cx))
			}
		}
	})
	if widest > 0 {
		widest += u.px(8) // the gap a list leaves before and after its words
	}
	_, _, _ = procSendMessageW.Call(c.hwnd, lbSetHorzExtent, uintptr(widest), 0)
}

// selected is the selected row of a list box or tab strip, or -1.
func (c *widget) selected() int {
	msg := uintptr(lbGetCurSel)
	if c.kind == kindTabs {
		msg = tcmGetCurSel
	}
	r, _, _ := procSendMessageW.Call(c.hwnd, msg, 0, 0)
	return int(int32(r))
}

func (c *widget) selectTab(i int) {
	_, _, _ = procSendMessageW.Call(c.hwnd, tcmSetCurSel, uintptr(i), 0)
	if c.onChange != nil {
		c.onChange()
	}
}

func (c *widget) pos() int {
	r, _, _ := procSendMessageW.Call(c.hwnd, tbmGetPos, 0, 0)
	return int(int32(r))
}

// setPos moves a slider, widening its range if the value is outside it.
func (c *widget) setPos(v, lo, hi int) {
	was := c.ui.filling
	c.ui.filling = true
	_, _, _ = procSendMessageW.Call(c.hwnd, tbmSetRangeMin, 0, uintptr(min(lo, v)))
	_, _, _ = procSendMessageW.Call(c.hwnd, tbmSetRangeMax, 1, uintptr(max(hi, v)))
	_, _, _ = procSendMessageW.Call(c.hwnd, tbmSetPos, 1, uintptr(v))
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
	_, _, _ = procInvalidateRect.Call(c.hwnd, 0, 1)
}

func (c *widget) paintQR(hdc uintptr, rc rect) {
	_, _, _ = procFillRect.Call(hdc, uintptr(unsafe.Pointer(&rc)), c.ui.white)
	n := len(c.qr)
	if n == 0 {
		return
	}
	side := min(rc.right-rc.left, rc.bottom-rc.top)
	cell := side / int32(n)
	if cell < 1 {
		return
	}
	x0 := rc.left + (rc.right-rc.left-cell*int32(n))/2
	y0 := rc.top + (rc.bottom-rc.top-cell*int32(n))/2
	for y, row := range c.qr {
		for x := 0; x < len(row); x++ {
			if !row[x] {
				continue
			}
			run := x // draw each run of dark squares in one go
			for run+1 < len(row) && row[run+1] {
				run++
			}
			r := rect{x0 + int32(x)*cell, y0 + int32(y)*cell, x0 + int32(run+1)*cell, y0 + int32(y+1)*cell}
			_, _, _ = procFillRect.Call(hdc, uintptr(unsafe.Pointer(&r)), c.ui.black)
			x = run
		}
	}
}

// ---- window-level helpers ----

// ask shows a Yes/No question on top of the window.
func (u *ui) ask(text string) bool {
	r, _ := windows.MessageBox(windows.HWND(u.hwnd), utf16(text), utf16("Windstream"), mbYesNo|mbIconQuestion)
	return r == idYes
}

// copyText puts text on the clipboard.
func (u *ui) copyText(text string) error {
	s, err := windows.UTF16FromString(text)
	if err != nil {
		return err
	}
	h, _, _ := procGlobalAlloc.Call(gmemMoveable, uintptr(len(s)*2))
	if h == 0 {
		return errors.New("out of memory")
	}
	p, _, _ := procGlobalLock.Call(h)
	if p == 0 {
		_, _, _ = procGlobalFree.Call(h)
		return errors.New("out of memory")
	}
	copy(unsafe.Slice((*uint16)(ptr(p)), len(s)), s)
	_, _, _ = procGlobalUnlock.Call(h)
	if r, _, _ := procOpenClipboard.Call(u.hwnd); r == 0 {
		_, _, _ = procGlobalFree.Call(h)
		return errors.New("the clipboard is busy")
	}
	defer procCloseClipboard.Call()
	_, _, _ = procEmptyClipboard.Call()
	if r, _, _ := procSetClipboardData.Call(cfUnicodeText, h); r == 0 {
		_, _, _ = procGlobalFree.Call(h)
		return errors.New("the clipboard did not take the text")
	}
	return nil
}
