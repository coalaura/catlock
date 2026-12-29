//go:build windows

package windows

import (
	"time"
	"unsafe"
)

const (
	topmostTimer    = 1
	counterTimer    = 2
	counterInterval = 100 * time.Millisecond
)

type Application struct {
	hwnd uintptr
	hook uintptr

	capture           *CaptureLog
	capturePath       string
	keyCount          uint64
	version           string
	openCaptureOnExit bool

	displayCount     uint64
	lastCounterPaint time.Time
	counterPending   bool

	button       Rect
	logButton    Rect
	toggleButton Rect
	compact      bool

	keysDown [256]bool
	shift    bool
	ctrl     bool
	alt      bool
	win      bool
	caps     bool

	windowX      int32
	windowY      int32
	windowWidth  int32
	windowHeight int32
}

func (app *Application) runUI() error {
	// Run pins this goroutine to its OS thread, so the request and restoration stay on the same thread.
	previousState, _, _ := procSetThreadExecutionState.Call(esContinuous | esSystemRequired | esDisplayRequired)
	if previousState == 0 {
		return win32Error("SetThreadExecutionState", nil)
	}

	defer procSetThreadExecutionState.Call(previousState | esContinuous)

	app.refreshMetrics()

	instance, _, lastErr := procGetModuleHandleW.Call(0)
	if instance == 0 {
		return win32Error("GetModuleHandleW", lastErr)
	}

	className := utf16Ptr("CatLockWindowClass")
	title := utf16Ptr("CatLock")

	cursor, _, lastErr := procLoadCursorW.Call(0, 32512)
	if cursor == 0 {
		return win32Error("LoadCursorW", lastErr)
	}

	windowClass := windowClassEx{
		size:       uint32(unsafe.Sizeof(windowClassEx{})),
		style:      csDropShadow,
		windowProc: windowCallback,
		instance:   instance,
		cursor:     cursor,
		className:  className,
	}

	atom, _, lastErr := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&windowClass)))
	if atom == 0 {
		return win32Error("RegisterClassExW", lastErr)
	}

	hwnd, _, lastErr := procCreateWindowExW.Call(
		wsExTopmost|wsExToolWindow,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(title)),
		wsPopup,
		uintptr(app.windowX),
		uintptr(app.windowY),
		uintptr(app.windowWidth),
		uintptr(app.windowHeight),
		0,
		0,
		instance,
		0,
	)

	if hwnd == 0 {
		return win32Error("CreateWindowExW", lastErr)
	}

	app.hwnd = hwnd

	module, _, lastErr := procGetModuleHandleW.Call(0)
	if module == 0 {
		procDestroyWindow.Call(hwnd)

		return win32Error("GetModuleHandleW", lastErr)
	}

	hook, _, lastErr := procSetWindowsHookExW.Call(whKeyboardLL, keyboardCallback, module, 0)
	if hook == 0 {
		procDestroyWindow.Call(hwnd)

		return win32Error("SetWindowsHookExW", lastErr)
	}

	app.hook = hook

	defer procUnhookWindowsHookEx.Call(hook)

	capsState, _, _ := procGetKeyState.Call(vkCapital)
	app.caps = int16(capsState&0xffff)&1 != 0

	timer, _, lastErr := procSetTimer.Call(hwnd, topmostTimer, 1000, 0)
	if timer == 0 {
		procDestroyWindow.Call(hwnd)

		return win32Error("SetTimer", lastErr)
	}

	defer procKillTimer.Call(hwnd, timer)

	timer, _, lastErr = procSetTimer.Call(hwnd, counterTimer, uintptr(counterInterval.Milliseconds()), 0)
	if timer == 0 {
		procDestroyWindow.Call(hwnd)

		return win32Error("SetTimer", lastErr)
	}

	defer procKillTimer.Call(hwnd, timer)

	procSetWindowPos.Call(
		hwnd,
		^uintptr(0), // HWND_TOPMOST
		uintptr(app.windowX),
		uintptr(app.windowY),
		uintptr(app.windowWidth),
		uintptr(app.windowHeight),
		0,
	)

	procShowWindow.Call(hwnd, swShow)

	var message Message

	for {
		result, _, lastErr := procGetMessageW.Call(uintptr(unsafe.Pointer(&message)), 0, 0, 0)

		switch int32(result) {
		case -1:
			return win32Error("GetMessageW", lastErr)
		case 0:
			return nil
		}

		procTranslateMessage.Call(uintptr(unsafe.Pointer(&message)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&message)))
	}
}

func (app *Application) refreshMetrics() {
	screenWidth := max(systemMetric(smCXScreen), int32(1))
	screenHeight := max(systemMetric(smCYScreen), int32(1))

	margin := preferredMargin
	width := preferredWidth
	height := preferredHeight

	if app.compact {
		margin = compactMargin
		width = compactWidth
		height = compactHeight
	}

	if screenWidth <= 2*margin || screenHeight <= 2*margin {
		margin = 0
	}

	app.windowWidth = min(width, screenWidth-2*margin)
	app.windowHeight = min(height, screenHeight-2*margin)

	app.windowX = (screenWidth - app.windowWidth) / 2
	app.windowY = (screenHeight - app.windowHeight) / 2

	if app.compact {
		app.windowX = margin
		app.windowY = margin
	}
}

func (app *Application) toggleCompact(hwnd uintptr) {
	app.compact = !app.compact
	app.refreshMetrics()

	result, _, _ := procSetWindowPos.Call(
		hwnd,
		^uintptr(0),
		uintptr(app.windowX),
		uintptr(app.windowY),
		uintptr(app.windowWidth),
		uintptr(app.windowHeight),
		swpNoActivate,
	)

	if result == 0 {
		app.compact = !app.compact
		app.refreshMetrics()
	}

	// Ignore queued clicks on the old layout until the new one is painted.
	app.button = Rect{}
	app.logButton = Rect{}
	app.toggleButton = Rect{}

	app.invalidate(hwnd, nil)
}

func windowProc(hwnd uintptr, message uint32, wParam, lParam uintptr) uintptr {
	app := activeApp
	if app == nil {
		result, _, _ := procDefWindowProcW.Call(hwnd, uintptr(message), wParam, lParam)

		return result
	}

	switch message {
	case wmPaint:
		app.paint(hwnd)

		return 0
	case wmEraseBkgnd:
		return 1
	case wmLButtonUp:
		var cursor Point

		result, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&cursor)))
		if result != 0 {
			procScreenToClient.Call(hwnd, uintptr(unsafe.Pointer(&cursor)))

			if app.toggleButton.contains(cursor) {
				app.toggleCompact(hwnd)

				return 0
			}

			if !app.compact && app.logButton.contains(cursor) {
				app.openCaptureOnExit = true
			}

			if !app.compact && (app.button.contains(cursor) || app.logButton.contains(cursor)) {
				procPostMessageW.Call(hwnd, wmUnlock, 0, 0)
			}
		}

		return 0
	case wmUnlock:
		procDestroyWindow.Call(hwnd)

		return 0
	case wmClose:
		// The frameless window has no close button, ignoring WM_CLOSE prevents
		return 0
	case wmDisplayChange:
		app.refreshMetrics()

		procSetWindowPos.Call(
			hwnd,
			^uintptr(0),
			uintptr(app.windowX),
			uintptr(app.windowY),
			uintptr(app.windowWidth),
			uintptr(app.windowHeight),
			0,
		)

		app.invalidate(hwnd, nil)

		return 0
	case wmTimer:
		if wParam == counterTimer {
			app.invalidateCounter(hwnd)

			return 0
		}

		if wParam != topmostTimer {
			break
		}

		// Reassert the topmost position in case another topmost window appeared.
		procSetWindowPos.Call(
			hwnd,
			^uintptr(0),
			0,
			0,
			0,
			0,
			swpNoMove|swpNoSize|swpNoActivate,
		)

		return 0
	case wmDestroy:
		app.hwnd = 0

		procPostQuitMessage.Call(0)

		return 0
	}

	result, _, _ := procDefWindowProcW.Call(hwnd, uintptr(message), wParam, lParam)
	return result
}
