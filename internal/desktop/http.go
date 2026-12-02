package desktop

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
)

// frontendFS 是嵌入进程序的网页界面（frontend 目录下的 HTML、CSS、JS）。
//
//go:embed frontend
var frontendFS embed.FS

// Handler 返回交给 Wails 的 http.Handler：/api/... 是接口，其余路径返回网页文件。
//
// Wails 的资源服务器会先处理它自己的 /wails/... 路径，剩下的请求才交给这里，
// 所以网页里用 fetch("/api/state") 就能直接调到下面的处理函数。
func (a *App) Handler() http.Handler {
	static, err := fs.Sub(frontendFS, "frontend")
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.snapshot())
	})

	// 解析与加入队列
	mux.HandleFunc("POST /api/parse", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Links     string `json:"links"`
			MaxHeight int    `json:"max_height"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		respond(w, nil, a.startParse(req.Links, req.MaxHeight))
	})
	mux.HandleFunc("POST /api/parse/clear", func(w http.ResponseWriter, r *http.Request) {
		a.clearParse()
		respond(w, nil, nil)
	})
	mux.HandleFunc("POST /api/add", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Selections   map[string]string `json:"selections"`
			OutputDir    string            `json:"output_dir"`
			OutputFormat string            `json:"output_format"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		n, err := a.addTasks(req.Selections, req.OutputDir, req.OutputFormat)
		respond(w, map[string]int{"added": n}, err)
	})

	// 任务操作
	mux.HandleFunc("POST /api/task", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     string `json:"id"`
			Action string `json:"action"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		var err error
		switch req.Action {
		case "pause":
			a.pauseTask(req.ID)
		case "resume":
			a.resumeTask(req.ID)
		case "cancel":
			a.cancelTask(req.ID)
		case "retry":
			a.retryTask(req.ID)
		case "delete":
			a.deleteHistoryTask(req.ID)
		case "open":
			if out := a.taskOutput(req.ID); out != "" {
				err = openInExplorer(out)
			} else {
				err = errors.New("找不到这个任务")
			}
		default:
			err = fmt.Errorf("未知操作：%s", req.Action)
		}
		respond(w, nil, err)
	})
	// 日志：GET /api/logs?task=<ID> 返回这个任务的记录，不带 task 返回最近的全部记录。
	mux.HandleFunc("GET /api/logs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"lines": a.logs.read(r.URL.Query().Get("task"), 800), "dir": a.logs.dir})
	})
	mux.HandleFunc("POST /api/logs/open", func(w http.ResponseWriter, r *http.Request) {
		respond(w, nil, openInExplorer(a.logs.dir))
	})
	mux.HandleFunc("POST /api/history/clear", func(w http.ResponseWriter, r *http.Request) {
		a.clearHistory()
		respond(w, nil, nil)
	})

	// 设置
	mux.HandleFunc("POST /api/settings", func(w http.ResponseWriter, r *http.Request) {
		var p settingsPatch
		if !readJSON(w, r, &p) {
			return
		}
		respond(w, nil, a.applySettings(p))
	})

	// 外部工具
	mux.HandleFunc("POST /api/tools/check", func(w http.ResponseWriter, r *http.Request) {
		a.checkTools()
		respond(w, nil, nil)
	})
	mux.HandleFunc("POST /api/tools/install", func(w http.ResponseWriter, r *http.Request) {
		respond(w, nil, a.startInstall())
	})
	mux.HandleFunc("POST /api/tools/install/cancel", func(w http.ResponseWriter, r *http.Request) {
		a.cancelInstall()
		respond(w, nil, nil)
	})
	mux.HandleFunc("POST /api/tools/install/dismiss", func(w http.ResponseWriter, r *http.Request) {
		a.dismissInstall()
		respond(w, nil, nil)
	})
	mux.HandleFunc("POST /api/tools/update", func(w http.ResponseWriter, r *http.Request) {
		respond(w, nil, a.startUpdate())
	})
	mux.HandleFunc("POST /api/tools/update/dismiss", func(w http.ResponseWriter, r *http.Request) {
		a.dismissUpdate()
		respond(w, nil, nil)
	})
	mux.HandleFunc("POST /api/tools/choose", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tool string `json:"tool"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		path, err := a.chooseTool(req.Tool)
		respond(w, map[string]string{"path": path}, err)
	})
	mux.HandleFunc("POST /api/tools/auto", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tool string `json:"tool"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		respond(w, nil, a.resetTool(req.Tool))
	})

	// 系统对话框与打开文件夹、网页
	mux.HandleFunc("POST /api/pick/folder", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Title string `json:"title"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		if req.Title == "" {
			req.Title = "选择文件夹"
		}
		path, err := pickNativeFolder(req.Title)
		respond(w, map[string]string{"path": path}, err)
	})
	mux.HandleFunc("POST /api/pick/cookies", func(w http.ResponseWriter, r *http.Request) {
		path, err := pickNativeFile("选择 cookies.txt", "Cookie 文件 (*.txt)|*.txt|所有文件 (*.*)|*.*")
		if err == nil && path != "" {
			err = a.applySettings(settingsPatch{CookiesFile: &path})
		}
		respond(w, map[string]string{"path": path}, err)
	})
	mux.HandleFunc("POST /api/open", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Path string `json:"path"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		if req.Path == "" {
			a.mu.Lock()
			req.Path = a.state.OutputDir
			a.mu.Unlock()
			_ = os.MkdirAll(req.Path, 0755)
		}
		respond(w, nil, openInExplorer(req.Path))
	})
	mux.HandleFunc("POST /api/open-url", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			URL string `json:"url"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		u, err := url.Parse(req.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			respond(w, nil, errors.New("只能打开 http 或 https 网址"))
			return
		}
		respond(w, nil, openURL(u.String()))
	})

	mux.Handle("/", http.FileServer(http.FS(static)))
	return noStore(mux)
}

// noStore 让 WebView2 不缓存网页和接口响应：改完前端重新编译后，打开就是新版本。
func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// readJSON 读取请求体里的 JSON；请求体为空时保持 v 的零值。出错时直接写回 400 并返回 false。
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.Body == nil {
		return true
	}
	defer r.Body.Close()
	err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
	if err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不对：" + err.Error()})
		return false
	}
	return true
}

// respond 统一回复格式：成功时返回 data（可为 nil），失败时返回 {"error": "..."}。
func respond(w http.ResponseWriter, data any, err error) {
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if data == nil {
		data = map[string]bool{"ok": true}
	}
	writeJSON(w, http.StatusOK, data)
}

// writeJSON 把 v 编码成 JSON 写回。
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
