package server

import (
	"bufio"
	"crypto/subtle"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"
)

// authCookieName 是前端镜像 Bearer token 用的 Cookie 名。
//
// 浏览器加载 <img>/<video> 或直接打开已下载文件时无法附带 Authorization 头，
// 所以前端把 token 同步到这个同源 Cookie；中间件只在读取媒体类 GET/HEAD 时
// 接受它，其余 /api/* 仍然只认 Bearer 头。
const authCookieName = "tg_down_auth"

// statusRecorder 包装 ResponseWriter 以记录状态码。
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.wrote {
		return
	}
	r.wrote = true
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wrote {
		r.WriteHeader(http.StatusOK)
	}
	return r.ResponseWriter.Write(b)
}

// Flush 转发到下层 writer，保证 SSE 等流式响应不被中间件破坏。
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap 支持 http.ResponseController 访问底层 writer。
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// Hijack 转发 WebSocket 升级所需的连接接管。
func (r *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := r.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("response writer 不支持 Hijack")
	}
	return hijacker.Hijack()
}

// loggingMiddleware 记录每个请求的方法、路径、状态码与耗时。
// 不记录 header 与请求体，避免把 token 打进日志。
func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		log.Printf("http %s %s %d %.1fms", r.Method, r.URL.Path, rec.status,
			float64(time.Since(start).Microseconds())/1000)
	})
}

// recoverMiddleware 捕获 handler panic，避免整个进程退出。
func recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				log.Printf("http panic: %s %s: %v\n%s", r.Method, r.URL.Path, v, debug.Stack())
				writeError(w, http.StatusInternalServerError, "internal_error", "服务器内部错误")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// securityHeaders 追加基础安全响应头。
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// bearerAuth 对 /api/* 校验 Bearer token；静态资源不需要鉴权。
// token 为空表示只监听回环地址，直接放行。
//
// 图片、音频、视频等子资源由浏览器直接请求，无法携带 Authorization 头。
// 因此媒体类 GET/HEAD 请求额外接受与 token 同步的同源 Cookie，见 authCookieName。
func bearerAuth(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	want := []byte("Bearer " + token)
	wantToken := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 静态资源与接口文档不需要 token；文档里可以点 Authorize 再调受保护接口。
		if !strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/api/openapi.json" {
			next.ServeHTTP(w, r)
			return
		}
		if requestAuthorized(r, want, wantToken) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="tg_down"`)
		writeError(w, http.StatusUnauthorized, "unauthorized", "缺少或错误的 Bearer token")
	})
}

// requestAuthorized 判断请求是否通过鉴权：优先看 Bearer 头，
// 媒体子资源在没有 Authorization 头时再退回 Cookie。
func requestAuthorized(r *http.Request, wantHeader, wantToken []byte) bool {
	got := []byte(strings.TrimSpace(r.Header.Get("Authorization")))
	if len(got) > 0 {
		return subtle.ConstantTimeCompare(got, wantHeader) == 1
	}
	if !isAssetRequest(r) {
		return false
	}
	cookie, err := r.Cookie(authCookieName)
	if err != nil {
		return false
	}
	// 前端用 encodeURIComponent 写入，这里按路径转义还原（不会把 + 变成空格）。
	decoded, err := url.PathUnescape(cookie.Value)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(decoded), wantToken) == 1
}

// isAssetRequest 判断是不是需要浏览器直接加载的媒体子资源请求。
// 只有这些 GET/HEAD 请求接受 Cookie 鉴权，状态变更接口一律仍要 Bearer 头。
func isAssetRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	path := r.URL.Path
	switch {
	case strings.HasPrefix(path, "/api/v1/media/thumbnail/"):
		return singlePathSegment(strings.TrimPrefix(path, "/api/v1/media/thumbnail/"))
	case strings.HasPrefix(path, "/api/v1/accounts/"):
		parts := strings.Split(strings.TrimPrefix(path, "/api/v1/accounts/"), "/")
		return len(parts) == 2 && parts[0] != "" && parts[1] == "avatar"
	case strings.HasPrefix(path, "/api/v1/downloads/"):
		parts := strings.Split(strings.TrimPrefix(path, "/api/v1/downloads/"), "/")
		switch len(parts) {
		case 2:
			return parts[0] != "" && (parts[1] == "thumbnail" || parts[1] == "file")
		case 3:
			return parts[0] == "history" && parts[1] != "" && parts[2] == "cover"
		}
	}
	return false
}

// singlePathSegment 判断路径是否正好只剩一段（避免把 /thumbnail/x 也当媒体地址）。
func singlePathSegment(rest string) bool {
	return rest != "" && !strings.Contains(rest, "/")
}
