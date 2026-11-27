package source

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// LANUploadServer serves a zero-CDN local web page for uploading .m3u/.txt playlists from phones or PCs.
type LANUploadServer struct {
	mu       sync.Mutex
	server   *http.Server
	listener net.Listener
	addrURL  string
}

// StartLANUploadServer starts an embedded HTTP upload server on a random free port (or addr if specified).
func StartLANUploadServer(listenAddr string, onUpload func(title string, raw []byte) error) (*LANUploadServer, error) {
	if listenAddr == "" {
		listenAddr = "0.0.0.0:0"
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("本地配置上传服务启动失败：%w", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, lanUploadHTML)
	})
	mux.HandleFunc("POST /upload", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if err := r.ParseMultipartForm(maxPlaylistBytes); err != nil {
			http.Error(w, "解析表单失败："+err.Error(), http.StatusBadRequest)
			return
		}
		title := strings.TrimSpace(r.FormValue("title"))
		var raw []byte

		file, header, err := r.FormFile("file")
		if err == nil {
			defer file.Close()
			raw, err = io.ReadAll(io.LimitReader(file, maxPlaylistBytes))
			if err != nil {
				http.Error(w, "读取文件失败："+err.Error(), http.StatusBadRequest)
				return
			}
			if title == "" && header != nil {
				base := filepath.Base(header.Filename)
				title = strings.TrimSuffix(base, filepath.Ext(base))
			}
		} else {
			text := strings.TrimSpace(r.FormValue("content"))
			if text == "" {
				http.Error(w, "请选择文件或粘贴直播源文本", http.StatusBadRequest)
				return
			}
			raw = []byte(text)
		}

		if title == "" {
			title = "局域网上传配置"
		}
		if onUpload != nil {
			if err := onUpload(title, raw); err != nil {
				http.Error(w, "导入失败："+err.Error(), http.StatusUnprocessableEntity)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "导入成功："+title)
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	tcpAddr := ln.Addr().(*net.TCPAddr)
	host := detectLANIPv4()
	u := fmt.Sprintf("http://%s:%d", host, tcpAddr.Port)

	s := &LANUploadServer{
		server:   srv,
		listener: ln,
		addrURL:  u,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	return s, nil
}

// URL returns the reachable LAN URL (e.g. http://192.168.1.10:54321).
func (s *LANUploadServer) URL() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addrURL
}

// Close shuts down the upload server cleanly.
func (s *LANUploadServer) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	srv := s.server
	s.server = nil
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return srv.Shutdown(ctx)
}

func detectLANIPv4() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "127.0.0.1"
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok || ipNet.IP == nil {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 != nil && !v4.IsLoopback() && !v4.IsLinkLocalUnicast() {
				return v4.String()
			}
		}
	}
	return "127.0.0.1"
}

const lanUploadHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>kankan 局域网传源</title>
<style>
  body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; max-width: 560px; margin: 32px auto; padding: 0 16px; color: #18181b; background: #fafafa; }
  .card { background: #fff; border: 1px solid #e4e4e7; border-radius: 12px; padding: 20px; box-shadow: 0 4px 16px rgba(0,0,0,.04); }
  h1 { font-size: 20px; margin: 0 0 8px; }
  p { color: #71717a; font-size: 13px; margin: 0 0 16px; }
  label { display: block; font-size: 13px; font-weight: 600; margin: 12px 0 6px; }
  input[type=text], input[type=file], textarea { width: 100%; box-sizing: border-box; padding: 9px 10px; border: 1px solid #d4d4d8; border-radius: 8px; font-size: 14px; }
  textarea { min-height: 120px; font-family: monospace; }
  button { margin-top: 16px; width: 100%; padding: 10px; border: 0; border-radius: 8px; background: #2563eb; color: #fff; font-size: 14px; font-weight: 600; cursor: pointer; }
  button:disabled { opacity: .6; }
  #msg { margin-top: 12px; font-size: 13px; white-space: pre-wrap; }
</style>
</head>
<body>
<div class="card">
  <h1>kankan 局域网上传配置</h1>
  <p>上传 .m3u / .m3u8 / .txt 文件，或直接粘贴直播源内容，客户端会自动导入。</p>
  <form id="f">
    <label>配置名称（可选，默认取文件名）</label>
    <input type="text" name="title" placeholder="例如：家庭直播源">
    <label>选择本地文件</label>
    <input type="file" name="file" accept=".m3u,.m3u8,.txt">
    <label>或直接粘贴 M3U / TXT 内容</label>
    <textarea name="content" placeholder="#EXTM3U&#10;#EXTINF:-1,CCTV-1&#10;http://..."></textarea>
    <button id="btn" type="submit">上传并导入</button>
  </form>
  <div id="msg"></div>
</div>
<script>
const f = document.getElementById('f'), msg = document.getElementById('msg'), btn = document.getElementById('btn');
f.addEventListener('submit', async (e) => {
  e.preventDefault();
  btn.disabled = true;
  msg.textContent = '正在上传...';
  try {
    const res = await fetch('/upload', { method: 'POST', body: new FormData(f) });
    const txt = await res.text();
    msg.style.color = res.ok ? '#16a34a' : '#dc2626';
    msg.textContent = txt;
    if (res.ok) f.reset();
  } catch (err) {
    msg.style.color = '#dc2626';
    msg.textContent = '上传失败：' + err;
  } finally {
    btn.disabled = false;
  }
});
</script>
</body>
</html>`
