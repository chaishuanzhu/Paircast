package feiniu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chaishuanzhu/Paircast/server/internal/media"
)

func TestNormalizeBaseURL(t *testing.T) {
	cases := map[string]string{
		"http://10.0.0.104:5666/v":        "http://10.0.0.104:5666",
		"http://10.0.0.104:5666/v/":       "http://10.0.0.104:5666",
		"https://demo.fnos.net/v/api/v1":  "https://demo.fnos.net",
		"10.0.0.104:5666/web":             "http://10.0.0.104:5666",
		"https://demo.fnos.net/":          "https://demo.fnos.net",
		"":                                "",
	}
	for in, want := range cases {
		if got := normalizeBaseURL(in); got != want {
			t.Errorf("normalizeBaseURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func newFakeFeiniuServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var loginCount atomic.Int32
	var expiredOnce atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("/v/api/v1/user/loginByPassword", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"code": -1, "msg": "Invalid Params"})
	})
	mux.HandleFunc("/v/api/v1/login", func(w http.ResponseWriter, r *http.Request) {
		n := loginCount.Add(1)
		tok := "tok-" + string(rune('0'+n))
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"token": tok}})
	})
	mux.HandleFunc("/v/api/v1/mdb/list", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" || r.Header.Get("authx") == "" {
			json.NewEncoder(w).Encode(map[string]any{"code": -2, "msg": "Auth Failed"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": []map[string]any{
				{"guid": "lib-movies", "name": "Movies", "category": "Movie"},
				{"guid": "lib-tv", "name": "TV", "category": "TV"},
			},
		})
	})
	mux.HandleFunc("/v/api/v1/item/list", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req["ancestor_guid"] {
		case "lib-movies":
			json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"list": []map[string]any{
						{
							"guid":         "m1",
							"type":         "Movie",
							"title":        "Inception",
							"release_date": "2010-07-16",
							"overview":     "Dream heist",
							"poster":       "/p/m1.webp",
							"file_name":    "Inception.mkv",
						},
					},
				},
			})
		case "lib-tv":
			json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"list": []map[string]any{
						{"guid": "tv1", "type": "TV", "title": "Dark", "poster": "/p/tv1.webp"},
					},
				},
			})
		default:
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"list": []any{}}})
		}
	})
	mux.HandleFunc("/v/api/v1/season/list/tv1", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": []map[string]any{{"guid": "s1", "type": "Season"}}})
	})
	mux.HandleFunc("/v/api/v1/episode/list/s1", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": []map[string]any{
				{"guid": "ep1", "type": "Episode", "title": "Secrets", "season_number": 1, "episode_number": 1, "air_date": "2017-12-01"},
			},
		})
	})
	mux.HandleFunc("/v/api/v1/item/m1", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"guid":         "m1",
				"type":         "Movie",
				"title":        "Inception",
				"release_date": "2010-07-16",
				"overview":     "Dream heist",
				"posters":      "/p/m1.webp",
				"backdrops":    "/b/m1.webp",
				"file_name":    "Inception.mkv",
			},
		})
	})
	mux.HandleFunc("/v/api/v1/play/info", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"guid": "m1", "media_guid": "mg-1"},
		})
	})
	mux.HandleFunc("/v/api/v1/media/range/mg-1", func(w http.ResponseWriter, r *http.Request) {
		if !expiredOnce.Swap(true) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			json.NewEncoder(w).Encode(map[string]any{"code": -2, "msg": "Auth Failed"})
			return
		}
		if r.Header.Get("Range") != "bytes=0-3" {
			t.Errorf("expected Range bytes=0-3, got %q", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Content-Range", "bytes 0-3/100")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("1234"))
	})
	mux.HandleFunc("/v/api/v1/sys/img/p/m1.webp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/webp")
		_, _ = w.Write([]byte("WEBP"))
	})

	return httptest.NewServer(mux), &loginCount
}

func TestSourceListArtworkAndProxy(t *testing.T) {
	srv, logins := newFakeFeiniuServer(t)
	defer srv.Close()

	client, err := NewClient(ClientOptions{
		BaseURL:    srv.URL + "/v",
		Username:   "u",
		Password:   "p",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	src := New(client, Options{
		ID:           "fn",
		Name:         "Feiniu",
		ListCacheTTL: time.Minute,
	})

	ctx := context.Background()
	page, err := src.List(ctx, media.ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("expected 2 items (movie + tv episode), got %d: %+v", len(page.Items), page.Items)
	}
	if page.Items[0].Title != "Dark S01E01 · Secrets" {
		t.Errorf("unexpected episode title: %q", page.Items[0].Title)
	}
	if page.Items[1].ID != "fn:m1" || page.Items[1].Format != "mkv" || page.Items[1].Year != "2010" {
		t.Errorf("unexpected movie item: %+v", page.Items[1])
	}
	if !strings.HasPrefix(page.Items[1].PosterURL, media.ProxyImageScheme+"fn/") {
		t.Errorf("unexpected poster uri: %q", page.Items[1].PosterURL)
	}

	art, found, err := src.Artwork(ctx, "m1")
	if err != nil || !found {
		t.Fatalf("Artwork: found=%v err=%v", found, err)
	}
	if art.BackdropURL != media.ProxyImageScheme+"fn/b/m1.webp" {
		t.Errorf("unexpected backdrop: %q", art.BackdropURL)
	}

	playInfo, err := src.PlayURL(ctx, "m1")
	if err != nil {
		t.Fatalf("PlayURL: %v", err)
	}
	if playInfo.Format != "mkv" || playInfo.ExpiresAt <= 0 {
		t.Errorf("unexpected PlayInfo: %+v", playInfo)
	}

	// ProxyStream: 首次遇到 code=-2 自动重新登录并重试，返回 206
	req := httptest.NewRequest(http.MethodGet, "/media/stream", nil)
	req.Header.Set("Range", "bytes=0-3")
	rec := httptest.NewRecorder()
	if err := src.ProxyStream(ctx, "m1", rec, req); err != nil {
		t.Fatalf("ProxyStream: %v", err)
	}
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "1234" {
		t.Fatalf("ProxyStream got status=%d body=%q", rec.Code, rec.Body.String())
	}
	if logins.Load() < 2 {
		t.Errorf("expected re-login on -2, login count=%d", logins.Load())
	}

	// ProxyImage
	imgRec := httptest.NewRecorder()
	imgReq := httptest.NewRequest(http.MethodGet, "/media/image", nil)
	if err := src.ProxyImage(ctx, "/p/m1.webp", imgRec, imgReq); err != nil {
		t.Fatalf("ProxyImage: %v", err)
	}
	if imgRec.Code != http.StatusOK || imgRec.Body.String() != "WEBP" {
		t.Fatalf("ProxyImage got status=%d body=%q", imgRec.Code, imgRec.Body.String())
	}
}
