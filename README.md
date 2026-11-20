# Locker
Go（僅標準庫）。重新編譯（在 NAS 這個資料夾內，GOCACHE 指到專案內，編完刪除）：
GOCACHE=$PWD/.gocache GOPATH=$PWD/.gopath GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-H=windowsgui -s -w" -o ../02_程式/Locker.exe .
