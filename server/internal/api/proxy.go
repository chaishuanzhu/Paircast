package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/chaishuanzhu/Paircast/server/internal/media"
)

const defaultImageProxyTTL = 24 * time.Hour

// WithProxySecret 设置用于签发 /media/stream 与 /media/image 短期访问 URL 的密钥。
func (s *Server) WithProxySecret(secret string) *Server {
	s.proxySecret = []byte(secret)
	return s
}

func (s *Server) signProxy(kind, target string, expMs int64) string {
	mac := hmac.New(sha256.New, s.proxySecret)
	mac.Write([]byte(kind))
	mac.Write([]byte{0})
	mac.Write([]byte(target))
	mac.Write([]byte{0})
	mac.Write([]byte(strconv.FormatInt(expMs, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) verifyProxy(kind, target, expStr, sig string) bool {
	if len(s.proxySecret) == 0 || target == "" || expStr == "" || sig == "" {
		return false
	}
	expMs, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || expMs <= time.Now().UnixMilli() {
		return false
	}
	expected := s.signProxy(kind, target, expMs)
	return hmac.Equal([]byte(expected), []byte(sig))
}

func requestOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if p := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); p != "" {
		if first, _, _ := strings.Cut(p, ","); strings.TrimSpace(first) != "" {
			scheme = strings.TrimSpace(first)
		}
	}
	host := r.Host
	if h := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); h != "" {
		if first, _, _ := strings.Cut(h, ","); strings.TrimSpace(first) != "" {
			host = strings.TrimSpace(first)
		}
	}
	return scheme + "://" + host
}

func (s *Server) signedStreamURL(r *http.Request, itemID string, expMs int64) string {
	if expMs <= 0 {
		expMs = time.Now().Add(6 * time.Hour).UnixMilli()
	}
	sig := s.signProxy("stream", itemID, expMs)
	return fmt.Sprintf("%s/media/stream?id=%s&exp=%d&sig=%s",
		requestOrigin(r), url.QueryEscape(itemID), expMs, sig)
}

func (s *Server) rewriteItemImages(r *http.Request, it *media.Item) {
	if len(s.proxySecret) == 0 {
		return
	}
	it.PosterURL = s.rewriteProxyImageURL(r, it.PosterURL)
	it.BackdropURL = s.rewriteProxyImageURL(r, it.BackdropURL)
}

func (s *Server) rewriteProxyImageURL(r *http.Request, raw string) string {
	if !strings.HasPrefix(raw, media.ProxyImageScheme) {
		return raw
	}
	rest := strings.TrimPrefix(raw, media.ProxyImageScheme)
	sourceID, imgPath, ok := strings.Cut(rest, "/")
	if !ok || sourceID == "" || imgPath == "" {
		return ""
	}
	target := sourceID + ":/" + imgPath
	expMs := time.Now().Add(defaultImageProxyTTL).UnixMilli()
	sig := s.signProxy("image", target, expMs)
	return fmt.Sprintf("%s/media/image?ref=%s&exp=%d&sig=%s",
		requestOrigin(r), url.QueryEscape(target), expMs, sig)
}

// HandleMediaStream 代理需要服务端鉴权的视频源（支持 Range / HEAD），供 VLC 等播放器直接播放。
// GET/HEAD /media/stream?id=<sourceId:nativeId>&exp=<unixMs>&sig=<hmac>
func (s *Server) HandleMediaStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.media == nil {
		http.Error(w, "media library not configured", http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query()
	id := q.Get("id")
	if !s.verifyProxy("stream", id, q.Get("exp"), q.Get("sig")) {
		http.Error(w, "invalid or expired stream signature", http.StatusUnauthorized)
		return
	}
	src, native, err := s.media.Registry.Resolve(id)
	if err != nil {
		writeMediaError(w, err)
		return
	}
	proxy, ok := src.(media.StreamProxySource)
	if !ok {
		http.Error(w, "source does not support stream proxy", http.StatusNotImplemented)
		return
	}
	// 视频流代理可能持续数小时，清除 http.Server 默认的 WriteTimeout。
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	if err := proxy.ProxyStream(r.Context(), native, w, r); err != nil {
		writeMediaError(w, err)
	}
}

// HandleMediaImage 代理需要服务端鉴权的海报 / 背景图。
// GET /media/image?ref=<sourceId:/path>&exp=<unixMs>&sig=<hmac>
func (s *Server) HandleMediaImage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.media == nil {
		http.Error(w, "media library not configured", http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query()
	ref := q.Get("ref")
	if !s.verifyProxy("image", ref, q.Get("exp"), q.Get("sig")) {
		http.Error(w, "invalid or expired image signature", http.StatusUnauthorized)
		return
	}
	sourceID, imgPath, ok := strings.Cut(ref, ":")
	if !ok || sourceID == "" || imgPath == "" {
		http.Error(w, "invalid image ref", http.StatusBadRequest)
		return
	}
	src, err := s.media.Registry.Source(sourceID)
	if err != nil {
		writeMediaError(w, err)
		return
	}
	proxy, ok := src.(media.ImageProxySource)
	if !ok {
		http.Error(w, "source does not support image proxy", http.StatusNotImplemented)
		return
	}
	if err := proxy.ProxyImage(r.Context(), imgPath, w, r); err != nil {
		writeMediaError(w, err)
	}
}
