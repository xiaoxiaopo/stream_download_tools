// Command hlsgo 是 HLSGo 视频下载器的入口。
//
// 界面是嵌在程序里的网页（internal/desktop/frontend），由系统自带的 WebView2
// （Edge 内核）显示；下载逻辑在 internal/hls 和 internal/tools。
//
// 开发时直接运行：
//
//	go run ./cmd/hlsgo
//
// 构建不带控制台窗口的正式版：
//
//	go build -tags production -ldflags="-H windowsgui -s -w" -o HLSGo.exe ./cmd/hlsgo
//
// -tags production 让 Wails 使用正式版的资源服务器，-H windowsgui 去掉黑色控制台窗口。
package main

import (
	"log"

	"github.com/local/hlsgo/internal/desktop"
	"github.com/wailsapp/wails/v3/pkg/application"
)

func main() {
	core := desktop.New()

	app := application.New(application.Options{
		Name:        "HLSGo",
		Description: "HLS 视频下载器",
		Assets: application.AssetOptions{
			Handler: core.Handler(),
		},
	})
	// 程序退出前把正在下载的任务改成“暂停中”并补写一次任务记录。
	app.OnShutdown(core.Shutdown)

	app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:            "HLSGo 视频下载器",
		Width:            1040,
		Height:           760,
		MinWidth:         900,
		MinHeight:        620,
		BackgroundColour: application.NewRGB(23, 25, 29),
		URL:              "/",
	})

	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}
