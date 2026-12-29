package server

import (
	"net/http"
	"net/url"
	"testing"
)

// TestAuthCookieForMediaAssets 确认 token 模式下浏览器可直接加载的媒体子资源
// 接受同源 Cookie，而普通接口与写操作仍然只认 Bearer 头。
func TestAuthCookieForMediaAssets(t *testing.T) {
	h := New(Config{Token: "s3cret"}).Handler()
	cookie := authCookieName + "=" + url.PathEscape("s3cret")

	// 这些地址会被 <img>/<video>/新标签页直接请求，请求带不上 Authorization 头。
	for _, path := range []string{
		"/api/v1/media/thumbnail/tok",
		"/api/v1/accounts/1/avatar",
		"/api/v1/downloads/1/thumbnail",
		"/api/v1/downloads/1/file",
		"/api/v1/downloads/history/1/cover",
	} {
		t.Run("媒体 "+path, func(t *testing.T) {
			rec := doRequest(t, h, http.MethodGet, path, map[string]string{"Cookie": cookie})
			if rec.Code == http.StatusUnauthorized {
				t.Fatalf("带 Cookie 的媒体请求被拒绝: %d %s", rec.Code, rec.Body.String())
			}
		})
	}

	t.Run("普通接口不接受 Cookie", func(t *testing.T) {
		for _, path := range []string{
			"/api/v1/health",
			"/api/v1/downloads/history/1",
			"/api/v1/media/thumbnail/tok/extra",
		} {
			rec := doRequest(t, h, http.MethodGet, path, map[string]string{"Cookie": cookie})
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s 状态码 = %d，期望 401", path, rec.Code)
			}
		}
	})

	t.Run("错误 Cookie 被拒绝", func(t *testing.T) {
		rec := doRequest(t, h, http.MethodGet, "/api/v1/media/thumbnail/tok",
			map[string]string{"Cookie": authCookieName + "=wrong"})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("状态码 = %d，期望 401", rec.Code)
		}
	})

	t.Run("写操作即使路径像媒体也不接受 Cookie", func(t *testing.T) {
		rec := doRequest(t, h, http.MethodPost, "/api/v1/media/thumbnail/tok",
			map[string]string{"Cookie": cookie})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("状态码 = %d，期望 401", rec.Code)
		}
	})

	t.Run("特殊字符 token 经编码后仍可匹配", func(t *testing.T) {
		token := "a b+c%/=!;'"
		special := New(Config{Token: token}).Handler()
		rec := doRequest(t, special, http.MethodGet, "/api/v1/media/thumbnail/tok",
			map[string]string{"Cookie": authCookieName + "=" + url.PathEscape(token)})
		if rec.Code == http.StatusUnauthorized {
			t.Fatalf("编码后的 Cookie 未通过鉴权: %d %s", rec.Code, rec.Body.String())
		}
	})
}
