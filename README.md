# Locker
Go（僅標準庫）。重新編譯（在 NAS 這個資料夾內，GOCACHE 指到專案內，編完刪除）：
GOCACHE=$PWD/.gocache GOPATH=$PWD/.gopath GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-H=windowsgui -s -w" -o ../02_程式/Locker.exe .

## 警報後自動鎖定 Windows（2026-11-26）
- 警報響起 `auto_os_lock_seconds`（預設 2）秒後呼叫 LockWorkStation，進入 Windows 鎖定畫面；設 -1 關閉。
- 進入鎖定畫面時放開鍵鼠封鎖（確保能輸入密碼），警報聲持續；主人用密碼／PIN 解鎖後警報才停止。
- 被 Ctrl+Alt+Del 畫面擋住時每秒重試鎖定；警報中從 Ctrl+Alt+Del 按登出，會出現「Locker 正在阻止登出」（對方仍可強制登出）。
- 舊版備份在 ../99_舊版/。
