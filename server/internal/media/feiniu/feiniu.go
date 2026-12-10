package feiniu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chaishuanzhu/Paircast/server/internal/config"
	"github.com/chaishuanzhu/Paircast/server/internal/media"
)

// Options 配置飞牛影视数据源。
type Options struct {
	ID           string
	Name         string
	Libraries    []string // 可选：按名称或 GUID 过滤媒体库；空表示全部
	PlayURLTTL   time.Duration
	ListCacheTTL time.Duration
	Now          func() time.Time
}

// Source 实现飞牛影视的 media.Source、ArtworkSource、StreamProxySource、ImageProxySource。
type Source struct {
	client *Client
	opts   Options

	mu        sync.Mutex
	cached    []media.Item
	fetchedAt time.Time
	mediaGUID map[string]string // item_guid -> media_guid（减少 Range 请求时重复查 play/info）
}

var (
	_ media.Source            = (*Source)(nil)
	_ media.ArtworkSource     = (*Source)(nil)
	_ media.StreamProxySource = (*Source)(nil)
	_ media.ImageProxySource  = (*Source)(nil)
)

// New 用给定飞牛客户端创建视频源。
func New(client *Client, opts Options) *Source {
	if opts.PlayURLTTL <= 0 {
		opts.PlayURLTTL = 6 * time.Hour
	}
	if opts.ListCacheTTL <= 0 {
		opts.ListCacheTTL = 60 * time.Second
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Source{
		client:    client,
		opts:      opts,
		mediaGUID: make(map[string]string),
	}
}

// FromConfig 按配置创建飞牛影视数据源。
func FromConfig(sc config.MediaSourceConfig, m config.MediaConfig) (*Source, error) {
	client, err := NewClient(ClientOptions{
		BaseURL:            sc.Feiniu.BaseURL,
		Username:           sc.Feiniu.Username,
		Password:           sc.Feiniu.Password,
		AppName:            sc.Feiniu.AppName,
		InsecureSkipVerify: sc.Feiniu.InsecureSkipVerify,
	})
	if err != nil {
		return nil, fmt.Errorf("media source %s: %w", sc.ID, err)
	}
	name := sc.Name
	if name == "" {
		name = sc.ID
	}
	return New(client, Options{
		ID:           sc.ID,
		Name:         name,
		Libraries:    sc.Feiniu.Libraries,
		PlayURLTTL:   time.Duration(m.PlayURLTTL),
		ListCacheTTL: time.Duration(m.ListCacheTTL),
	}), nil
}

// Factory 是 FromConfig 的 media.SourceFactory 形式，注册为 type "feiniu"。
func Factory(sc config.MediaSourceConfig, m config.MediaConfig) (media.Source, error) {
	return FromConfig(sc, m)
}

// Info 实现 media.Source。
func (s *Source) Info() media.SourceInfo {
	return media.SourceInfo{
		ID:           s.opts.ID,
		Name:         s.opts.Name,
		Type:         "feiniu",
		Capabilities: []string{"artwork", "stream_proxy"},
	}
}

// List 实现 media.Source：列出媒体库中的所有影片，支持搜索与分页，结果缓存 ListCacheTTL。
func (s *Source) List(ctx context.Context, opt media.ListOptions) (media.Page, error) {
	items, err := s.all(ctx, opt.Refresh)
	if err != nil {
		return media.Page{}, err
	}
	if q := strings.ToLower(strings.TrimSpace(opt.Query)); q != "" {
		filtered := make([]media.Item, 0, len(items))
		for _, it := range items {
			if strings.Contains(strings.ToLower(it.Title), q) || strings.Contains(strings.ToLower(it.NativeID), q) {
				filtered = append(filtered, it)
			}
		}
		items = filtered
	}
	limit := opt.Limit
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	offset, _ := strconv.Atoi(opt.Cursor)
	if offset < 0 || offset > len(items) {
		offset = len(items)
	}
	end := min(offset+limit, len(items))
	page := media.Page{Items: append([]media.Item(nil), items[offset:end]...)}
	if end < len(items) {
		page.NextCursor = strconv.Itoa(end)
	}
	return page, nil
}

func (s *Source) all(ctx context.Context, refresh bool) ([]media.Item, error) {
	s.mu.Lock()
	fresh := s.cached != nil && s.opts.Now().Sub(s.fetchedAt) < s.opts.ListCacheTTL
	if fresh && !refresh {
		items := s.cached
		s.mu.Unlock()
		return items, nil
	}
	s.mu.Unlock()

	libs, err := s.client.Libraries(ctx)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool, len(s.opts.Libraries))
	for _, l := range s.opts.Libraries {
		if l = strings.TrimSpace(l); l != "" {
			allowed[strings.ToLower(l)] = true
		}
	}

	var items []media.Item
	seen := make(map[string]bool)
	for _, lib := range libs {
		if len(allowed) > 0 && !allowed[strings.ToLower(lib.GUID)] && !allowed[strings.ToLower(lib.DisplayName())] {
			continue
		}
		collected, err := s.collectItems(ctx, lib.GUID, seen)
		if err != nil {
			return nil, err
		}
		items = append(items, collected...)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Title < items[j].Title })

	s.mu.Lock()
	s.cached, s.fetchedAt = items, s.opts.Now()
	s.mu.Unlock()
	return items, nil
}

func (s *Source) collectItems(ctx context.Context, ancestorGUID string, seen map[string]bool) ([]media.Item, error) {
	raw, err := s.client.ListItems(ctx, ancestorGUID)
	if err != nil {
		return nil, err
	}
	var out []media.Item
	for _, fn := range raw {
		if fn.GUID == "" || seen[fn.GUID] {
			continue
		}
		seen[fn.GUID] = true
		switch fn.Type {
		case "Directory":
			sub, err := s.collectItems(ctx, fn.GUID, seen)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
		case "TV":
			eps, err := s.collectTVEpisodes(ctx, fn, seen)
			if err != nil {
				return nil, err
			}
			out = append(out, eps...)
		default: // Movie / Video / Episode
			out = append(out, s.toMediaItem(fn, ""))
		}
	}
	return out, nil
}

func (s *Source) collectTVEpisodes(ctx context.Context, tv FNItem, seen map[string]bool) ([]media.Item, error) {
	seasons, err := s.client.ListSeasons(ctx, tv.GUID)
	if err != nil {
		return nil, nil // 某部剧集拉取季失败时不阻塞整个列表
	}
	var out []media.Item
	for _, se := range seasons {
		eps, err := s.client.ListEpisodes(ctx, se.GUID)
		if err != nil {
			continue
		}
		for _, ep := range eps {
			if ep.GUID == "" || seen[ep.GUID] {
				continue
			}
			seen[ep.GUID] = true
			if ep.Poster == "" && ep.Posters == "" {
				ep.Poster = tv.Poster
				ep.Posters = tv.Posters
			}
			out = append(out, s.toMediaItem(ep, tv.Title))
		}
	}
	return out, nil
}

func (s *Source) toMediaItem(fn FNItem, showTitle string) media.Item {
	title := strings.TrimSpace(fn.Title)
	if fn.Type == "Episode" || showTitle != "" {
		base := showTitle
		if base == "" {
			base = fn.TVTitle
		}
		if base != "" {
			if fn.SeasonNumber > 0 || fn.EpisodeNumber > 0 {
				tag := fmt.Sprintf("S%02dE%02d", fn.SeasonNumber, fn.EpisodeNumber)
				if title != "" && title != base {
					title = fmt.Sprintf("%s %s · %s", base, tag, title)
				} else {
					title = fmt.Sprintf("%s %s", base, tag)
				}
			} else if title != "" && title != base {
				title = base + " · " + title
			} else {
				title = base
			}
		}
	}
	if title == "" {
		title = fn.GUID
	}
	year := parseYear(fn.ReleaseDate)
	if year == "" {
		year = parseYear(fn.AirDate)
	}
	format := media.VideoFormat(fn.FileName)
	if format == "" {
		format = "mp4"
	}
	poster := s.proxyImageURI(firstNonEmpty(fn.Poster, fn.Posters))
	backdrop := s.proxyImageURI(fn.Backdrops)
	return media.Item{
		ID:          media.ItemID(s.opts.ID, fn.GUID),
		SourceID:    s.opts.ID,
		NativeID:    fn.GUID,
		Title:       title,
		Year:        year,
		Overview:    fn.Overview,
		PosterURL:   poster,
		BackdropURL: backdrop,
		Format:      format,
	}
}

func (s *Source) proxyImageURI(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return raw
	}
	if !strings.HasPrefix(raw, "/") {
		raw = "/" + raw
	}
	return media.ProxyImageScheme + s.opts.ID + raw
}

func parseYear(date string) string {
	date = strings.TrimSpace(date)
	if len(date) >= 4 {
		y := date[:4]
		if _, err := strconv.Atoi(y); err == nil {
			return y
		}
	}
	return ""
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// Get 实现 media.Source。
func (s *Source) Get(ctx context.Context, nativeID string) (media.Item, error) {
	if strings.TrimSpace(nativeID) == "" {
		return media.Item{}, media.ErrInvalidID
	}
	fn, err := s.client.GetItem(ctx, nativeID)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Code == -6 {
			return media.Item{}, media.ErrNotFound
		}
		return media.Item{}, err
	}
	if fn.GUID == "" {
		return media.Item{}, media.ErrNotFound
	}
	return s.toMediaItem(fn, fn.TVTitle), nil
}

// PlayURL 实现 media.Source：校验条目可播并缓存 media_guid；实际播放地址由 HTTP 层写成带签名的 /media/stream 代理 URL。
func (s *Source) PlayURL(ctx context.Context, nativeID string) (media.PlayInfo, error) {
	if _, err := s.resolveMediaGUID(ctx, nativeID); err != nil {
		return media.PlayInfo{}, err
	}
	format := "mp4"
	if it, err := s.Get(ctx, nativeID); err == nil && it.Format != "" {
		format = it.Format
	}
	return media.PlayInfo{
		ExpiresAt: s.opts.Now().Add(s.opts.PlayURLTTL).UnixMilli(),
		Format:    format,
	}, nil
}

func (s *Source) resolveMediaGUID(ctx context.Context, nativeID string) (string, error) {
	s.mu.Lock()
	if mg := s.mediaGUID[nativeID]; mg != "" {
		s.mu.Unlock()
		return mg, nil
	}
	s.mu.Unlock()

	info, err := s.client.PlayInfo(ctx, nativeID)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Code == -6 {
			return "", media.ErrNotFound
		}
		return "", err
	}
	if info.MediaGUID == "" {
		return "", media.ErrNotFound
	}
	s.mu.Lock()
	s.mediaGUID[nativeID] = info.MediaGUID
	s.mu.Unlock()
	return info.MediaGUID, nil
}

// ProxyStream 实现 media.StreamProxySource：流式代理飞牛 /v/api/v1/media/range/<media_guid>，透传 Range。
func (s *Source) ProxyStream(ctx context.Context, nativeID string, w http.ResponseWriter, r *http.Request) error {
	mg, err := s.resolveMediaGUID(ctx, nativeID)
	if err != nil {
		return err
	}
	return s.client.ProxyMediaRange(ctx, mg, w, r)
}

// ProxyImage 实现 media.ImageProxySource：代理飞牛海报 / 背景图。
func (s *Source) ProxyImage(ctx context.Context, imagePath string, w http.ResponseWriter, r *http.Request) error {
	clean := path.Clean("/" + imagePath)
	if clean == "/" || strings.Contains(clean, "..") {
		return media.ErrNotFound
	}
	return s.client.ProxyImage(ctx, clean, w, r)
}

// Artwork 实现 media.ArtworkSource：直接返回飞牛自带的影片元数据与海报。
func (s *Source) Artwork(ctx context.Context, nativeID string) (media.Artwork, bool, error) {
	it, err := s.Get(ctx, nativeID)
	if err != nil {
		return media.Artwork{}, false, err
	}
	art := media.Artwork{
		Title:       it.Title,
		Year:        it.Year,
		Overview:    it.Overview,
		PosterURL:   it.PosterURL,
		BackdropURL: it.BackdropURL,
	}
	found := art.Title != "" || art.PosterURL != "" || art.BackdropURL != ""
	return art, found, nil
}

// Sidecars 实现 media.Source：飞牛暂不提供独立 sidecar 字幕列表，返回空切片（仍支持共享/在线字幕）。
func (s *Source) Sidecars(_ context.Context, _ string) ([]media.SubtitleRef, error) {
	return []media.SubtitleRef{}, nil
}

// OpenSidecar 实现 media.Source。
func (s *Source) OpenSidecar(_ context.Context, _ string) (io.ReadCloser, error) {
	return nil, media.ErrUnsupported
}
