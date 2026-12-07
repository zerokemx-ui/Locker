//go:build windows

// Locker - 離座鎖定鍵盤滑鼠，亂動就全螢幕大字 + 警報聲；
// 警報觸發後自動進入 Windows 鎖定畫面，需電腦主人密碼解鎖才會停止警報。
// 只用 Go 標準庫的 syscall，無第三方相依。
package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	wtsapi32 = syscall.NewLazyDLL("wtsapi32.dll")

	pSetHook      = user32.NewProc("SetWindowsHookExW")
	pCallNext     = user32.NewProc("CallNextHookEx")
	pGetMessage   = user32.NewProc("GetMessageW")
	pTranslate    = user32.NewProc("TranslateMessage")
	pDispatch     = user32.NewProc("DispatchMessageW")
	pPostQuit     = user32.NewProc("PostQuitMessage")
	pPostMessage  = user32.NewProc("PostMessageW")
	pRegisterCls  = user32.NewProc("RegisterClassExW")
	pCreateWindow = user32.NewProc("CreateWindowExW")
	pDefWindow    = user32.NewProc("DefWindowProcW")
	pSetWinPos    = user32.NewProc("SetWindowPos")
	pShowWindow   = user32.NewProc("ShowWindow")
	pSetTimer     = user32.NewProc("SetTimer")
	pKillTimer    = user32.NewProc("KillTimer")
	pInvalidate   = user32.NewProc("InvalidateRect")
	pBeginPaint   = user32.NewProc("BeginPaint")
	pEndPaint     = user32.NewProc("EndPaint")
	pGetClientRc  = user32.NewProc("GetClientRect")
	pFillRect     = user32.NewProc("FillRect")
	pDrawText     = user32.NewProc("DrawTextW")
	pSysMetrics   = user32.NewProc("GetSystemMetrics")
	pKeybdEvent   = user32.NewProc("keybd_event")
	pLoadCursor   = user32.NewProc("LoadCursorW")
	pEnumMon      = user32.NewProc("EnumDisplayMonitors")
	pSetDPIAware  = user32.NewProc("SetProcessDPIAware")
	pLockWS       = user32.NewProc("LockWorkStation")
	pBlockCreate  = user32.NewProc("ShutdownBlockReasonCreate")
	pBlockDestroy = user32.NewProc("ShutdownBlockReasonDestroy")

	pWTSRegister = wtsapi32.NewProc("WTSRegisterSessionNotification")

	pGetModule  = kernel32.NewProc("GetModuleHandleW")
	pBeep       = kernel32.NewProc("Beep")
	pMutex      = kernel32.NewProc("CreateMutexW")
	pGetLastErr = kernel32.NewProc("GetLastError")

	pCreateFont = gdi32.NewProc("CreateFontW")
	pSelectObj  = gdi32.NewProc("SelectObject")
	pDeleteObj  = gdi32.NewProc("DeleteObject")
	pSetBkMode  = gdi32.NewProc("SetBkMode")
	pSetTextCol = gdi32.NewProc("SetTextColor")
	pCreateBrsh = gdi32.NewProc("CreateSolidBrush")
)

const (
	wmTimer           = 0x0113
	wmPaint           = 0x000F
	wmErase           = 0x0014
	wmAppShow         = 0x8001
	wmAppHide         = 0x8002
	wmQueryEndSession = 0x0011
	wmSessionChange   = 0x02B1 // WM_WTSSESSION_CHANGE
	wtsSessionLock    = 0x7
	wtsSessionUnlock  = 0x8
)

type point struct{ x, y int32 }
type rect struct{ l, t, r, b int32 }
type msg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      point
}
type wndClassEx struct {
	size       uint32
	style      uint32
	wndProc    uintptr
	clsExtra   int32
	wndExtra   int32
	instance   uintptr
	icon       uintptr
	cursor     uintptr
	background uintptr
	menuName   *uint16
	className  *uint16
	iconSm     uintptr
}
type paintStruct struct {
	hdc     uintptr
	erase   int32
	rc      rect
	restore int32
	incUpd  int32
	rsv     [32]byte
}
type kbdHook struct {
	vk, scan, flags, time uint32
	extra                 uintptr
}
type mouseHook struct {
	pt    point
	data  uint32
	flags uint32
	time  uint32
	extra uintptr
}

// ---------- 設定 ----------

type hotkey struct {
	vk                    uint32
	ctrl, alt, shift, win bool
}

type config struct {
	lock, exit hotkey
	grace      time.Duration
	osLock     time.Duration // 警報後幾秒進入 Windows 鎖定畫面；<0 表示關閉
	lines      []string
}

func parseHotkey(s string) (hotkey, bool) {
	var h hotkey
	for _, p := range strings.Split(s, "+") {
		p = strings.ToUpper(strings.TrimSpace(p))
		switch p {
		case "":
			continue
		case "CTRL", "CONTROL":
			h.ctrl = true
		case "ALT":
			h.alt = true
		case "SHIFT":
			h.shift = true
		case "WIN":
			h.win = true
		default:
			named := map[string]uint32{"SPACE": 0x20, "ESC": 0x1B, "TAB": 9, "ENTER": 0x0D,
				"PAUSE": 0x13, "SCROLLLOCK": 0x91, "INSERT": 0x2D, "HOME": 0x24, "END": 0x23,
				"DELETE": 0x2E, "PAGEUP": 0x21, "PAGEDOWN": 0x22, "BACKSPACE": 8}
			if v, ok := named[p]; ok {
				h.vk = v
			} else if len(p) == 1 && ((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= '0' && p[0] <= '9')) {
				h.vk = uint32(p[0])
			} else if p[0] == 'F' {
				n, err := strconv.Atoi(p[1:])
				if err != nil || n < 1 || n > 24 {
					return h, false
				}
				h.vk = 0x70 + uint32(n-1)
			} else {
				return h, false
			}
		}
	}
	return h, h.vk != 0
}

const defaultINI = "# Locker 設定檔（請存成 UTF-8）。修改後，下次按鎖定快捷鍵就會生效，不必重開程式。\r\n" +
	"# 快捷鍵格式：Ctrl / Alt / Shift / Win 搭配一個按鍵，用 + 連接。例：Ctrl+Alt+F9、Ctrl+Shift+L\r\n" +
	"lock_hotkey=Ctrl+Alt+F9\r\n" +
	"# 結束程式用的快捷鍵（只有在未鎖定時有效）\r\n" +
	"exit_hotkey=Ctrl+Alt+F12\r\n" +
	"# 鎖定後幾秒內的動作會被忽略（給你手離開鍵盤滑鼠的時間）\r\n" +
	"grace_seconds=2\r\n" +
	"# 警報響起後幾秒自動進入 Windows 鎖定畫面（要你的密碼／PIN 解鎖，解鎖後警報才停）。設 -1 關閉此功能\r\n" +
	"auto_os_lock_seconds=2\r\n" +
	"# 警告大字，多行用 | 分隔\r\n" +
	"text=亂動別人電腦！！|找死！！！\r\n"

func loadConfig(path string) *config {
	c := &config{grace: 2 * time.Second, osLock: 2 * time.Second, lines: []string{"亂動別人電腦！！", "找死！！！"}}
	c.lock, _ = parseHotkey("Ctrl+Alt+F9")
	c.exit, _ = parseHotkey("Ctrl+Alt+F12")
	b, err := os.ReadFile(path)
	if err != nil {
		_ = os.WriteFile(path, []byte("\xef\xbb\xbf"+defaultINI), 0644)
		return c
	}
	txt := strings.TrimPrefix(string(b), "\xef\xbb\xbf")
	for _, ln := range strings.Split(txt, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || ln[0] == '#' || ln[0] == ';' {
			continue
		}
		kv := strings.SplitN(ln, "=", 2)
		if len(kv) != 2 {
			continue
		}
		k, v := strings.ToLower(strings.TrimSpace(kv[0])), strings.TrimSpace(kv[1])
		switch k {
		case "lock_hotkey":
			if h, ok := parseHotkey(v); ok {
				c.lock = h
			}
		case "exit_hotkey":
			if h, ok := parseHotkey(v); ok {
				c.exit = h
			}
		case "grace_seconds":
			if n, err := strconv.ParseFloat(v, 64); err == nil && n >= 0 {
				c.grace = time.Duration(n * float64(time.Second))
			}
		case "auto_os_lock_seconds":
			if n, err := strconv.ParseFloat(v, 64); err == nil {
				if n < 0 {
					c.osLock = -1
				} else {
					c.osLock = time.Duration(n * float64(time.Second))
				}
			}
		case "text":
			if v != "" {
				c.lines = strings.Split(v, "|")
			}
		}
	}
	return c
}

// ---------- 狀態 ----------

var (
	cfg         atomic.Pointer[config]
	cfgPath     string
	locked      int32
	alarming    int32
	graceUntil  atomic.Int64 // unix nano
	alarmHwnd   atomic.Uintptr
	pressed     [256]bool
	flash       bool
	alarmStart  atomic.Int64 // 警報開始時間 unix nano
	lastLockTry int64        // 上次呼叫 LockWorkStation（只在警告視窗執行緒存取）
	sessLocked  int32        // Windows 工作階段目前是否在鎖定畫面
	resetKeys   int32        // 解鎖後請鍵盤 hook 清掉殘留的按鍵狀態
)

func (h hotkey) matches(vk uint32) bool {
	if vk != h.vk {
		return false
	}
	ctrl := pressed[0xA2] || pressed[0xA3] || pressed[0x11]
	alt := pressed[0xA4] || pressed[0xA5] || pressed[0x12]
	shift := pressed[0xA0] || pressed[0xA1] || pressed[0x10]
	win := pressed[0x5B] || pressed[0x5C]
	return ctrl == h.ctrl && alt == h.alt && shift == h.shift && win == h.win
}

func releaseModifiers() {
	for _, vk := range []uintptr{0xA0, 0xA1, 0xA2, 0xA3, 0xA4, 0xA5, 0x5B, 0x5C} {
		pKeybdEvent.Call(vk, 0, 2, 0) // KEYEVENTF_KEYUP（注入事件，我們的 hook 會略過）
	}
}

func toggle() {
	if atomic.LoadInt32(&locked) == 1 {
		atomic.StoreInt32(&locked, 0)
		atomic.StoreInt32(&alarming, 0)
		if h := alarmHwnd.Load(); h != 0 {
			pPostMessage.Call(h, wmAppHide, 0, 0)
		}
		releaseModifiers()
		return
	}
	c := loadConfig(cfgPath)
	cfg.Store(c)
	graceUntil.Store(time.Now().Add(c.grace).UnixNano())
	atomic.StoreInt32(&locked, 1)
}

func triggerAlarm() {
	if time.Now().UnixNano() < graceUntil.Load() {
		return
	}
	if atomic.CompareAndSwapInt32(&alarming, 0, 1) {
		alarmStart.Store(time.Now().UnixNano())
		if h := alarmHwnd.Load(); h != 0 {
			pPostMessage.Call(h, wmAppShow, 0, 0)
		}
	}
}

// ---------- Hook ----------

func kbProc(nCode, wParam, lParam uintptr) uintptr {
	if int32(nCode) < 0 {
		r, _, _ := pCallNext.Call(0, nCode, wParam, lParam)
		return r
	}
	k := (*kbdHook)(unsafe.Pointer(lParam))
	if k.flags&0x10 != 0 { // 注入事件
		r, _, _ := pCallNext.Call(0, nCode, wParam, lParam)
		return r
	}
	down := wParam == 0x100 || wParam == 0x104
	up := wParam == 0x101 || wParam == 0x105
	if atomic.CompareAndSwapInt32(&resetKeys, 1, 0) {
		pressed = [256]bool{}
	}
	vk := k.vk & 0xFF
	repeat := pressed[vk]
	if down {
		pressed[vk] = true
	} else if up {
		pressed[vk] = false
	}
	c := cfg.Load()
	if down && c.lock.matches(vk) {
		if !repeat {
			toggle()
		}
		return 1
	}
	isLocked := atomic.LoadInt32(&locked) == 1
	if !isLocked && down && !repeat && c.exit.matches(vk) {
		pPostQuit.Call(0)
		return 1
	}
	if isLocked {
		if down {
			triggerAlarm()
		}
		return 1
	}
	r, _, _ := pCallNext.Call(0, nCode, wParam, lParam)
	return r
}

func mouseProc(nCode, wParam, lParam uintptr) uintptr {
	if int32(nCode) >= 0 && atomic.LoadInt32(&locked) == 1 {
		m := (*mouseHook)(unsafe.Pointer(lParam))
		if m.flags&0x1 == 0 { // 非注入
			triggerAlarm()
			return 1
		}
	}
	r, _, _ := pCallNext.Call(0, nCode, wParam, lParam)
	return r
}

// ---------- 警告視窗 ----------

func metric(i uintptr) int32 { r, _, _ := pSysMetrics.Call(i); return int32(r) }

func wndProc(hwnd, m, wParam, lParam uintptr) uintptr {
	switch m {
	case wmAppShow:
		vx, vy, vw, vh := metric(76), metric(77), metric(78), metric(79)
		pSetWinPos.Call(hwnd, ^uintptr(0), uintptr(vx), uintptr(vy), uintptr(vw), uintptr(vh), 0x40)
		pSetTimer.Call(hwnd, 1, 250, 0)
		// 有人從 Ctrl+Alt+Del 按登出時，Windows 會顯示「Locker 正在阻止登出」
		pBlockCreate.Call(hwnd, uintptr(unsafe.Pointer(u16("警報中：請由電腦主人解鎖"))))
		return 0
	case wmAppHide:
		pKillTimer.Call(hwnd, 1)
		pShowWindow.Call(hwnd, 0)
		pBlockDestroy.Call(hwnd)
		return 0
	case wmQueryEndSession:
		if atomic.LoadInt32(&alarming) == 1 {
			return 0 // 警報中拒絕登出／關機（使用者仍可選「強制登出」）
		}
		return 1
	case wmSessionChange:
		switch wParam {
		case wtsSessionLock:
			atomic.StoreInt32(&sessLocked, 1)
			// 進入 Windows 鎖定畫面後放開鍵鼠封鎖，確保主人能輸入密碼；警報聲持續
			atomic.StoreInt32(&locked, 0)
		case wtsSessionUnlock:
			atomic.StoreInt32(&sessLocked, 0)
			atomic.StoreInt32(&resetKeys, 1)
			if atomic.CompareAndSwapInt32(&alarming, 1, 0) {
				pKillTimer.Call(hwnd, 1)
				pShowWindow.Call(hwnd, 0)
				pBlockDestroy.Call(hwnd)
			}
			atomic.StoreInt32(&locked, 0)
			releaseModifiers()
		}
		return 0
	case wmTimer:
		tryOSLock()
		flash = !flash
		pSetWinPos.Call(hwnd, ^uintptr(0), 0, 0, 0, 0, 0x13) // NOMOVE|NOSIZE|NOACTIVATE，維持最上層
		pInvalidate.Call(hwnd, 0, 0)
		return 0
	case wmErase:
		return 1
	case wmPaint:
		paint(hwnd)
		return 0
	}
	r, _, _ := pDefWindow.Call(hwnd, m, wParam, lParam)
	return r
}

// 警報後到時間就進 Windows 鎖定畫面；若被 Ctrl+Alt+Del 畫面擋住而失敗，每秒重試
func tryOSLock() {
	c := cfg.Load()
	if c.osLock < 0 || atomic.LoadInt32(&alarming) == 0 || atomic.LoadInt32(&sessLocked) == 1 {
		return
	}
	now := time.Now().UnixNano()
	if now < alarmStart.Load()+int64(c.osLock) || now-lastLockTry < int64(time.Second) {
		return
	}
	lastLockTry = now
	pLockWS.Call()
}

// 列舉所有螢幕的範圍（虛擬桌面座標）
var monRects []rect
var monCb = syscall.NewCallback(func(hMon, hdc, lprc, data uintptr) uintptr {
	monRects = append(monRects, *(*rect)(unsafe.Pointer(lprc)))
	return 1
})

func monitorRects() []rect {
	monRects = nil
	pEnumMon.Call(0, 0, monCb, 0)
	if len(monRects) == 0 { // 列舉失敗就退回主螢幕
		monRects = []rect{{0, 0, metric(0), metric(1)}}
	}
	return monRects
}

func rgb(r, g, b uint32) uintptr { return uintptr(r | g<<8 | b<<16) }

func paint(hwnd uintptr) {
	var ps paintStruct
	hdc, _, _ := pBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
	var rc rect
	pGetClientRc.Call(hwnd, uintptr(unsafe.Pointer(&rc)))
	bg, fg := rgb(200, 0, 0), rgb(255, 255, 255)
	if flash {
		bg, fg = rgb(0, 0, 0), rgb(255, 230, 0)
	}
	br, _, _ := pCreateBrsh.Call(bg)
	pFillRect.Call(hdc, uintptr(unsafe.Pointer(&rc)), br)
	pDeleteObj.Call(br)

	c := cfg.Load()
	lines := c.lines
	vx, vy := metric(76), metric(77) // 視窗左上角在虛擬桌面的座標
	maxRunes := 1
	for _, l := range lines {
		if n := len([]rune(l)); n > maxRunes {
			maxRunes = n
		}
	}
	face := u16("Microsoft JhengHei")
	n := int32(len(lines))
	for _, mr := range monitorRects() {
		// 轉成視窗客戶區座標，每個螢幕各自置中繪字
		mr = rect{mr.l - vx, mr.t - vy, mr.r - vx, mr.b - vy}
		W, H := mr.r-mr.l, mr.b-mr.t
		fh := H / (n + 1)
		if w := W / int32(maxRunes+1); w < fh {
			fh = w
		}
		font, _, _ := pCreateFont.Call(uintptr(fh), 0, 0, 0, 900, 0, 0, 0, 1, 0, 0, 4, 0, uintptr(unsafe.Pointer(face)))
		old, _, _ := pSelectObj.Call(hdc, font)
		pSetBkMode.Call(hdc, 1)
		pSetTextCol.Call(hdc, fg)
		for i, l := range lines {
			r := rect{mr.l, mr.t + int32(i)*H/n, mr.r, mr.t + int32(i+1)*H/n}
			pDrawText.Call(hdc, uintptr(unsafe.Pointer(u16(l))), ^uintptr(0), uintptr(unsafe.Pointer(&r)), 0x25)
		}
		pSelectObj.Call(hdc, old)
		pDeleteObj.Call(font)
	}
	pEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
}

func alarmWindowThread() {
	runtime.LockOSThread()
	inst, _, _ := pGetModule.Call(0)
	cls := u16("LockerAlarmWnd")
	cur, _, _ := pLoadCursor.Call(0, 32512)
	wc := wndClassEx{className: cls, instance: inst, cursor: cur, wndProc: syscall.NewCallback(wndProc)}
	wc.size = uint32(unsafe.Sizeof(wc))
	pRegisterCls.Call(uintptr(unsafe.Pointer(&wc)))
	// WS_EX_TOPMOST|TOOLWINDOW|NOACTIVATE，WS_POPUP
	hwnd, _, _ := pCreateWindow.Call(0x08000088, uintptr(unsafe.Pointer(cls)), 0, 0x80000000, 0, 0, 100, 100, 0, 0, inst, 0)
	alarmHwnd.Store(hwnd)
	pWTSRegister.Call(hwnd, 0) // NOTIFY_FOR_THIS_SESSION：接收鎖定／解鎖通知
	var m msg
	for {
		r, _, _ := pGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			return
		}
		pTranslate.Call(uintptr(unsafe.Pointer(&m)))
		pDispatch.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func beepLoop() {
	for {
		if atomic.LoadInt32(&alarming) == 1 {
			for i := 0; i < 4 && atomic.LoadInt32(&alarming) == 1; i++ { // BBBB
				pBeep.Call(1800, 150)
				time.Sleep(60 * time.Millisecond)
			}
			time.Sleep(350 * time.Millisecond)
		} else {
			time.Sleep(50 * time.Millisecond)
		}
	}
}

func main() {
	runtime.LockOSThread()
	pSetDPIAware.Call() // 讓多螢幕座標為實際像素，避免混合縮放時錯位
	h, _, _ := pMutex.Call(0, 0, uintptr(unsafe.Pointer(u16("Local\\LockerSingleton"))))
	if e, _, _ := pGetLastErr.Call(); e == 183 || h == 0 {
		return
	}
	exe, _ := os.Executable()
	cfgPath = filepath.Join(filepath.Dir(exe), "locker.ini")
	cfg.Store(loadConfig(cfgPath))

	go alarmWindowThread()
	go beepLoop()

	inst, _, _ := pGetModule.Call(0)
	pSetHook.Call(13, syscall.NewCallback(kbProc), inst, 0)
	pSetHook.Call(14, syscall.NewCallback(mouseProc), inst, 0)

	var m msg
	for {
		r, _, _ := pGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			return
		}
		pTranslate.Call(uintptr(unsafe.Pointer(&m)))
		pDispatch.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func u16(s string) *uint16 { p, _ := syscall.UTF16PtrFromString(s); return p }
