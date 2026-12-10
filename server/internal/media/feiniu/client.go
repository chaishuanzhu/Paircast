// Package feiniu 实现飞牛影视（fnOS / trim.media）媒体库数据源与服务端流代理。
package feiniu

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultAppName = "trimemedia-web"
	authxSecret    = "NDzZTVxnRKP8Z0jXg1VAMonaG8akvh"
	authxAPIKey    = "16CCEB3D-AB42-077D-36A1-F355324E4237"
	clientHeader   = "web"
	clientVersion  = "631"
)

// Client 封装飞牛影视 HTTP API（/v/api/v1/*），负责 authx 签名、登录态维护与流/图代理。
type Client struct {
	baseURL    string // 无尾斜杠、不含 /v，例如 "http://10.0.0.104:5666"
	username   string
	password   string
	appName    string
	httpClient *http.Client
	streamHTTP *http.Client

	mu    sync.Mutex
	token string
}

// ClientOptions 配置飞牛客户端。
type ClientOptions struct {
	BaseURL            string
	Username           string
	Password           string
	AppName            string
	InsecureSkipVerify bool
	HTTPClient         *http.Client // 测试可注入
}

// NewClient 创建飞牛影视客户端。
func NewClient(opts ClientOptions) (*Client, error) {
	base := normalizeBaseURL(opts.BaseURL)
	if base == "" {
		return nil, errors.New("feiniu: base_url is required")
	}
	if strings.TrimSpace(opts.Username) == "" || opts.Password == "" {
		return nil, errors.New("feiniu: username and password are required")
	}
	appName := strings.TrimSpace(opts.AppName)
	if appName == "" {
		appName = defaultAppName
	}
	hc := opts.HTTPClient
	var streamHC *http.Client
	if hc == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		if opts.InsecureSkipVerify {
			tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
		}
		hc = &http.Client{Transport: tr, Timeout: 20 * time.Second}
		// 流代理不设总超时（大文件可能播放数小时），仅依赖请求 ctx 取消。
		streamHC = &http.Client{Transport: tr}
	} else {
		streamHC = hc
	}
	return &Client{
		baseURL:    base,
		username:   strings.TrimSpace(opts.Username),
		password:   opts.Password,
		appName:    appName,
		httpClient: hc,
		streamHTTP: streamHC,
	}, nil
}

// normalizeBaseURL 规范化飞牛地址：去掉尾部 /v、/api、/web 及尾斜杠。
func normalizeBaseURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return ""
	}
	p := strings.TrimRight(u.Path, "/")
	for _, suf := range []string{"/v/api/v1", "/v/api", "/api/v1", "/api", "/web", "/v"} {
		if strings.HasSuffix(p, suf) {
			p = strings.TrimSuffix(p, suf)
			break
		}
	}
	u.Path = strings.TrimRight(p, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/")
}

func makeAuthx(apiPath, data string) string {
	if !strings.HasPrefix(apiPath, "/v") {
		apiPath = "/v" + apiPath
	}
	nonce := strconv.Itoa(100000 + rand.Intn(900000))
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	dataSum := md5.Sum([]byte(data))
	dataHash := hex.EncodeToString(dataSum[:])
	raw := strings.Join([]string{authxSecret, apiPath, nonce, ts, dataHash, authxAPIKey}, "_")
	signSum := md5.Sum([]byte(raw))
	return fmt.Sprintf("nonce=%s&timestamp=%s&sign=%s", nonce, ts, hex.EncodeToString(signSum[:]))
}

type apiEnvelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

func (c *Client) getToken(ctx context.Context, forceRefresh bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && !forceRefresh {
		return c.token, nil
	}
	tok, err := c.loginLocked(ctx)
	if err != nil {
		return "", err
	}
	c.token = tok
	return tok, nil
}

func (c *Client) loginLocked(ctx context.Context) (string, error) {
	// 1. 新版接口：POST /v/api/v1/user/loginByPassword?channel=v2（SHA-256 密码）
	sum := sha256.Sum256([]byte(c.password))
	v2Payload := map[string]any{
		"username": c.username,
		"password": hex.EncodeToString(sum[:]),
		"app_name": c.appName,
	}
	if tok, err := c.tryLogin(ctx, "/v/api/v1/user/loginByPassword?channel=v2", v2Payload); err == nil && tok != "" {
		return tok, nil
	}

	// 2. 旧版接口：POST /v/api/v1/login（明文密码）
	v1Payload := map[string]any{
		"username": c.username,
		"password": c.password,
		"app_name": c.appName,
	}
	tok, err := c.tryLogin(ctx, "/v/api/v1/login", v1Payload)
	if err != nil {
		return "", fmt.Errorf("feiniu login failed: %w", err)
	}
	if tok == "" {
		return "", errors.New("feiniu login: empty token")
	}
	return tok, nil
}

func (c *Client) tryLogin(ctx context.Context, pathWithQuery string, payload map[string]any) (string, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+pathWithQuery, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("authx", makeAuthx(pathWithQuery, string(body)))
	req.Header.Set("X-Trim-Client", clientHeader)
	req.Header.Set("X-Trim-Client-Version", clientVersion)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("http %d", resp.StatusCode)
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", err
	}
	if env.Code != 0 {
		return "", fmt.Errorf("code=%d msg=%s", env.Code, env.Msg)
	}
	var data struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return "", err
	}
	return data.Token, nil
}

// doJSON 调用需要鉴权的飞牛 JSON 接口；遇到 code == -2（Auth Failed）时自动重新登录并重试一次。
func (c *Client) doJSON(ctx context.Context, method, apiPath, rawQuery string, payload any, out any) error {
	var bodyBytes []byte
	var err error
	if payload != nil {
		bodyBytes, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.getToken(ctx, attempt > 0)
		if err != nil {
			return err
		}
		fullURL := c.baseURL + apiPath
		signData := rawQuery
		var bodyReader io.Reader
		if method != http.MethodGet {
			bodyReader = bytes.NewReader(bodyBytes)
			signData = string(bodyBytes)
		} else if rawQuery != "" {
			fullURL += "?" + rawQuery
		}
		req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
		if err != nil {
			return err
		}
		if method != http.MethodGet {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("authx", makeAuthx(apiPath, signData))
		req.Header.Set("X-Trim-Client", clientHeader)
		req.Header.Set("X-Trim-Client-Version", clientVersion)
		req.Header.Set("Authorization", tok)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if readErr != nil {
			return readErr
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("feiniu %s %s: http %d", method, apiPath, resp.StatusCode)
		}
		var env apiEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			return fmt.Errorf("feiniu %s %s: invalid json: %w", method, apiPath, err)
		}
		if env.Code == -2 && attempt == 0 {
			continue
		}
		if env.Code != 0 {
			return &APIError{Path: apiPath, Code: env.Code, Msg: env.Msg}
		}
		if out != nil && len(env.Data) > 0 && string(env.Data) != "null" {
			if err := json.Unmarshal(env.Data, out); err != nil {
				return fmt.Errorf("feiniu %s %s: decode data: %w", method, apiPath, err)
			}
		}
		return nil
	}
	return errors.New("feiniu: auth retry exhausted")
}

// APIError 表示飞牛业务错误码。
type APIError struct {
	Path string
	Code int
	Msg  string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("feiniu %s: code=%d msg=%s", e.Path, e.Code, e.Msg)
}

// Library 是飞牛媒体库条目。
type Library struct {
	GUID     string `json:"guid"`
	Name     string `json:"name"`
	Title    string `json:"title"`
	Category string `json:"category"`
}

func (l Library) DisplayName() string {
	if l.Name != "" {
		return l.Name
	}
	return l.Title
}

// Libraries 返回当前账号可见的媒体库列表。
func (c *Client) Libraries(ctx context.Context) ([]Library, error) {
	var libs []Library
	if err := c.doJSON(ctx, http.MethodGet, "/v/api/v1/mdb/list", "", nil, &libs); err == nil {
		return libs, nil
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v/api/v1/mediadb/list", "", nil, &libs); err != nil {
		return nil, err
	}
	return libs, nil
}

// FNItem 是飞牛影片条目（列表或详情）。
type FNItem struct {
	GUID          string `json:"guid"`
	AncestorGUID  string `json:"ancestor_guid"`
	Type          string `json:"type"`
	Title         string `json:"title"`
	OriginalTitle string `json:"original_title"`
	TVTitle       string `json:"tv_title"`
	Overview      string `json:"overview"`
	Poster        string `json:"poster"`
	Posters       string `json:"posters"`
	Backdrops     string `json:"backdrops"`
	ReleaseDate   string `json:"release_date"`
	AirDate       string `json:"air_date"`
	SeasonNumber  int    `json:"season_number"`
	EpisodeNumber int    `json:"episode_number"`
	Duration      int    `json:"duration"`
	FileName      string `json:"file_name"`
}

// ListItems 列出指定库/目录下的条目。
func (c *Client) ListItems(ctx context.Context, ancestorGUID string) ([]FNItem, error) {
	req := map[string]any{
		"ancestor_guid":         ancestorGUID,
		"tags":                  map[string]any{"type": []string{"Movie", "TV", "Video", "Directory"}},
		"sort_type":             "DESC",
		"sort_column":           "create_time",
		"page":                  1,
		"page_size":             -1,
		"exclude_grouped_video": 1,
	}
	var resp struct {
		List []FNItem `json:"list"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/v/api/v1/item/list", "", req, &resp); err != nil {
		return nil, err
	}
	return resp.List, nil
}

// ListSeasons 列出剧集的季列表。
func (c *Client) ListSeasons(ctx context.Context, tvGUID string) ([]FNItem, error) {
	var items []FNItem
	if err := c.doJSON(ctx, http.MethodGet, "/v/api/v1/season/list/"+url.PathEscape(tvGUID), "", nil, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// ListEpisodes 列出某一季的集列表。
func (c *Client) ListEpisodes(ctx context.Context, seasonGUID string) ([]FNItem, error) {
	var items []FNItem
	if err := c.doJSON(ctx, http.MethodGet, "/v/api/v1/episode/list/"+url.PathEscape(seasonGUID), "", nil, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// GetItem 返回单个条目的详情。
func (c *Client) GetItem(ctx context.Context, guid string) (FNItem, error) {
	var item FNItem
	if err := c.doJSON(ctx, http.MethodGet, "/v/api/v1/item/"+url.PathEscape(guid), "", nil, &item); err != nil {
		return FNItem{}, err
	}
	return item, nil
}

// FNPlayInfo 是 /v/api/v1/play/info 的返回摘要。
type FNPlayInfo struct {
	GUID      string `json:"guid"`
	MediaGUID string `json:"media_guid"`
	VideoGUID string `json:"video_guid"`
	AudioGUID string `json:"audio_guid"`
}

// PlayInfo 查询条目的播放信息（获取 media_guid）。
func (c *Client) PlayInfo(ctx context.Context, itemGUID string) (FNPlayInfo, error) {
	var info FNPlayInfo
	if err := c.doJSON(ctx, http.MethodPost, "/v/api/v1/play/info", "", map[string]any{"item_guid": itemGUID}, &info); err != nil {
		return FNPlayInfo{}, err
	}
	return info, nil
}

// ProxyMediaRange 把飞牛原文件直链（/v/api/v1/media/range/<media_guid>）流式代理给客户端，透传 Range 请求头。
func (c *Client) ProxyMediaRange(ctx context.Context, mediaGUID string, w http.ResponseWriter, r *http.Request) error {
	targetURL := c.baseURL + "/v/api/v1/media/range/" + url.PathEscape(mediaGUID)
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.getToken(ctx, attempt > 0)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, r.Method, targetURL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", tok)
		if rng := r.Header.Get("Range"); rng != "" {
			req.Header.Set("Range", rng)
		}
		if ifRange := r.Header.Get("If-Range"); ifRange != "" {
			req.Header.Set("If-Range", ifRange)
		}

		resp, err := c.streamHTTP.Do(req)
		if err != nil {
			return err
		}

		// 飞牛鉴权失效时仍返回 HTTP 200 + application/json {"code":-2,"msg":"Auth Failed"}
		ct := strings.ToLower(resp.Header.Get("Content-Type"))
		if strings.HasPrefix(ct, "application/json") && attempt == 0 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			var env apiEnvelope
			if json.Unmarshal(body, &env) == nil && env.Code == -2 {
				continue
			}
			return fmt.Errorf("feiniu media/range unexpected json: %s", string(body))
		}

		defer resp.Body.Close()
		copyHeader(w.Header(), resp.Header, "Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified")
		if w.Header().Get("Accept-Ranges") == "" {
			w.Header().Set("Accept-Ranges", "bytes")
		}
		w.WriteHeader(resp.StatusCode)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, resp.Body)
		}
		return nil
	}
	return errors.New("feiniu media/range: auth retry exhausted")
}

// ProxyImage 代理飞牛图片（/v/api/v1/sys/img<imgPath>）。
func (c *Client) ProxyImage(ctx context.Context, imgPath string, w http.ResponseWriter, r *http.Request) error {
	if !strings.HasPrefix(imgPath, "/") {
		imgPath = "/" + imgPath
	}
	apiPath := "/v/api/v1/sys/img" + imgPath
	targetURL := c.baseURL + apiPath
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.getToken(ctx, attempt > 0)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", tok)
		req.Header.Set("authx", makeAuthx(apiPath, ""))
		req.Header.Set("X-Trim-Client", clientHeader)
		req.Header.Set("X-Trim-Client-Version", clientVersion)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}
		ct := strings.ToLower(resp.Header.Get("Content-Type"))
		if strings.HasPrefix(ct, "application/json") && attempt == 0 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			var env apiEnvelope
			if json.Unmarshal(body, &env) == nil && env.Code == -2 {
				continue
			}
			return fmt.Errorf("feiniu image unexpected json: %s", string(body))
		}
		defer resp.Body.Close()
		copyHeader(w.Header(), resp.Header, "Content-Type", "Content-Length", "ETag", "Last-Modified")
		w.Header().Set("Cache-Control", "private, max-age=86400")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return nil
	}
	return errors.New("feiniu image: auth retry exhausted")
}

func copyHeader(dst, src http.Header, keys ...string) {
	for _, k := range keys {
		if v := src.Get(k); v != "" {
			dst.Set(k, v)
		}
	}
}
