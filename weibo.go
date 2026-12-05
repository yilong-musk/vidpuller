package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Weibo download flow: the visitor endpoint hands out an anonymous SUB cookie
// (no account needed), the status endpoint returns page_info.media_info with a
// playback_list of MP4 renditions (up to 2K60), and the CDN serves the file to
// requests carrying https://weibo.com/ as the Referer. Media URLs expire after
// about an hour, so every download re-resolves the post instead of trusting a
// play_url from the timeline.
//
// Measured in 2026-12: the status endpoint answers 302 to the visitor page
// without a SUB cookie, and an unknown id silently returns a different post;
// the caller must verify the returned id matches the requested one.
const (
	platformWeibo = "weibo"
	weiboReferer  = "https://weibo.com/"
	weiboBase     = "https://weibo.com"
	weiboPassport = "https://passport.weibo.com"
	weiboAlphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
)

// Request bases are variables so tests can point them at a local server; the
// constants above remain the address shown to users.
var (
	weiboWebBase      = weiboBase
	weiboPassportBase = weiboPassport
)

var (
	weiboMidPathRe = regexp.MustCompile(`weibo\.com/\d+/(\d{15,16})(?:\D|$)`)
	weiboBidPathRe = regexp.MustCompile(`weibo\.com/\d+/([0-9A-Za-z]{9})(?:\D|$)`)
	weiboDetailRe  = regexp.MustCompile(`(?:m\.weibo\.cn/(?:detail|status)/|weibo\.com/status/)(\d{15,16})`)
	weiboOidRe     = regexp.MustCompile(`(?:weibo\.com/tv/show/|video\.weibo\.com/show\?(?:[^#\s]*&)?fid=)(1034:\d+)`)
	weiboBareIDRe  = regexp.MustCompile(`^\d{16}$`)
	weiboBareBidRe = regexp.MustCompile(`^[0-9A-Za-z]{9}$`)
	weiboTidRe     = regexp.MustCompile(`"tid"\s*:\s*"([^"]+)"`)
)

// weiboRef is the identity parsed from a Weibo URL: either a status id (mid)
// or a TV object id (1034:<media id>).
type weiboRef struct {
	mid string
	oid string
}

// weiboRendition is one downloadable MP4 quality level.
type weiboRendition struct {
	Name  string
	Label string
	URL   string
	Rank  int
}

// weiboVideo is the resolved video behind one post.
type weiboVideo struct {
	ID          string
	Title       string
	Description string
	Author      string
	AuthorID    string
	PublishedAt time.Time
	DurationMS  int
	CoverURL    string
	WebpageURL  string
	Renditions  []weiboRendition
}

func isWeiboURL(s string) bool {
	l := strings.ToLower(strings.TrimSpace(s))
	return strings.Contains(l, "weibo.com") || strings.Contains(l, "weibo.cn")
}

// parseWeiboRef accepts every URL shape Weibo uses for a video post:
//
//	https://weibo.com/<uid>/<mblogid>
//	https://weibo.com/<uid>/<mid>
//	https://m.weibo.cn/detail/<mid>
//	https://weibo.com/tv/show/1034:<media id>
//	https://video.weibo.com/show?fid=1034:<media id>
//	<mid> or <mblogid>
func parseWeiboRef(target string) (weiboRef, error) {
	t := strings.TrimSpace(target)
	if m := weiboOidRe.FindStringSubmatch(t); m != nil {
		return weiboRef{oid: m[1]}, nil
	}
	if m := weiboMidPathRe.FindStringSubmatch(t); m != nil {
		return weiboRef{mid: m[1]}, nil
	}
	if m := weiboDetailRe.FindStringSubmatch(t); m != nil {
		return weiboRef{mid: m[1]}, nil
	}
	if m := weiboBidPathRe.FindStringSubmatch(t); m != nil {
		mid, err := weiboBidToMid(m[1])
		if err != nil {
			return weiboRef{}, err
		}
		return weiboRef{mid: mid}, nil
	}
	if weiboBareIDRe.MatchString(t) {
		return weiboRef{mid: t}, nil
	}
	if weiboBareBidRe.MatchString(t) {
		mid, err := weiboBidToMid(t)
		if err != nil {
			return weiboRef{}, err
		}
		return weiboRef{mid: mid}, nil
	}
	return weiboRef{}, fmt.Errorf("unsupported weibo URL: %s", target)
}

// weiboBidToMid converts the 9-character mblogid used in weibo.com/<uid>/<bid>
// paths into the 16-digit status id. The numeric id is split into 7-digit
// chunks from the right; each chunk is base62-encoded (the leading chunk is 2
// digits and 1 character).
func weiboBidToMid(bid string) (string, error) {
	if len(bid) != 9 {
		return "", fmt.Errorf("invalid weibo mblogid %q: want 9 characters", bid)
	}
	parts := []struct {
		from, to, digits int
	}{{0, 1, 2}, {1, 5, 7}, {5, 9, 7}}
	var b strings.Builder
	for _, p := range parts {
		n, err := weiboBase62(bid[p.from:p.to])
		if err != nil {
			return "", err
		}
		b.WriteString(fmt.Sprintf("%0*d", p.digits, n))
	}
	mid := b.String()
	if !weiboBareIDRe.MatchString(mid) {
		return "", fmt.Errorf("invalid weibo mblogid %q: decoded id %q", bid, mid)
	}
	return mid, nil
}

func weiboBase62(s string) (int64, error) {
	var n int64
	for _, c := range s {
		i := strings.IndexRune(weiboAlphabet, c)
		if i < 0 {
			return 0, fmt.Errorf("invalid base62 character %q in weibo id", c)
		}
		n = n*62 + int64(i)
	}
	return n, nil
}

// weiboClient returns an HTTP client with a cookie jar. Supplied cookies (for
// example a logged-in SUB) take precedence over the anonymous visitor session.
func weiboClient(cookies []*http.Cookie) *http.Client {
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 60 * time.Second}
	if len(cookies) > 0 {
		base, _ := url.Parse(weiboWebBase)
		jar.SetCookies(base, cookies)
	}
	return client
}

func weiboHasVisitor(client *http.Client) bool {
	base, _ := url.Parse(weiboWebBase)
	for _, c := range client.Jar.Cookies(base) {
		if c.Name == "SUB" && c.Value != "" {
			return true
		}
	}
	return false
}

// weiboEnsureVisitor obtains the anonymous visitor cookies (SUB/SUBP) that
// every weibo.com AJAX endpoint requires. Pass force to discard an existing
// session that the server has started redirecting.
func weiboEnsureVisitor(client *http.Client, force bool) error {
	if !force && weiboHasVisitor(client) {
		return nil
	}
	if force {
		base, _ := url.Parse(weiboWebBase)
		client.Jar.SetCookies(base, []*http.Cookie{
			{Name: "SUB", Value: "", Path: "/", MaxAge: -1},
			{Name: "SUBP", Value: "", Path: "/", MaxAge: -1},
		})
	}
	fp := `{"os":"1","browser":"Chrome126,0,0,0","fonts":"undefined","screenInfo":"1920*1080*24","plugins":""}`
	form := url.Values{"cb": {"gen_callback"}, "fp": {fp}}
	body, code, err := weiboDo(client, http.MethodPost, weiboPassportBase+"/visitor/genvisitor", form, weiboReferer)
	if err != nil {
		return fmt.Errorf("weibo visitor bootstrap: %w", err)
	}
	if code != http.StatusOK {
		return fmt.Errorf("weibo visitor bootstrap returned HTTP %d", code)
	}
	m := weiboTidRe.FindSubmatch(body)
	if m == nil {
		return fmt.Errorf("weibo visitor bootstrap returned no tid")
	}
	q := url.Values{}
	q.Set("a", "incarnate")
	q.Set("t", string(m[1]))
	q.Set("w", "2")
	q.Set("c", "095")
	q.Set("gc", "")
	q.Set("cb", "cross_domain")
	q.Set("from", "weibo")
	q.Set("_rand", strconv.FormatInt(time.Now().UnixNano(), 10))
	if _, code, err := weiboDo(client, http.MethodGet, weiboPassportBase+"/visitor/visitor?"+q.Encode(), nil, weiboReferer); err != nil {
		return fmt.Errorf("weibo visitor incarnate: %w", err)
	} else if code != http.StatusOK {
		return fmt.Errorf("weibo visitor incarnate returned HTTP %d", code)
	}
	if !weiboHasVisitor(client) {
		return fmt.Errorf("weibo visitor session returned no SUB cookie")
	}
	return nil
}

// weiboDo performs one request and returns the body and status code.
func weiboDo(client *http.Client, method, target string, form url.Values, referer string) ([]byte, int, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(context.Background(), method, target, body)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "en,zh-CN;q=0.9,zh;q=0.8")
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return data, resp.StatusCode, nil
}

// weiboAJAX performs an AJAX request, bootstrapping or refreshing the visitor
// session once when the server answers with a redirect instead of JSON.
func weiboAJAX(client *http.Client, method, target string, form url.Values, referer string) ([]byte, error) {
	for attempt := 0; attempt < 2; attempt++ {
		body, code, err := weiboDo(client, method, target, form, referer)
		if err != nil {
			return nil, err
		}
		if code == http.StatusOK && len(body) > 0 && body[0] == '{' {
			return body, nil
		}
		if code != http.StatusOK && code != http.StatusFound {
			return nil, fmt.Errorf("weibo returned HTTP %d: %s", code, truncate(string(body), 120))
		}
		if err := weiboEnsureVisitor(client, true); err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("weibo redirected the request even after a fresh visitor session; the endpoint may be blocked for this IP")
}

type weiboStatus struct {
	ID        int64  `json:"id"`
	Mblogid   string `json:"mblogid"`
	TextRaw   string `json:"text_raw"`
	CreatedAt string `json:"created_at"`
	User      struct {
		ID         int64  `json:"id"`
		ScreenName string `json:"screen_name"`
	} `json:"user"`
	PageInfo struct {
		PageTitle string `json:"page_title"`
		PagePic   string `json:"page_pic"`
		MediaInfo struct {
			Duration  int    `json:"duration"`
			StreamURL string `json:"stream_url"`
			StreamHD  string `json:"stream_url_hd"`
			MP4HD     string `json:"mp4_hd_url"`
			MP4720    string `json:"mp4_720p_mp4"`
			BigPic    struct {
				PicBig struct {
					URL string `json:"url"`
				} `json:"pic_big"`
			} `json:"big_pic_info"`
			PlaybackList []struct {
				Meta struct {
					Label        string `json:"label"`
					QualityLabel string `json:"quality_label"`
					QualityIndex int    `json:"quality_index"`
				} `json:"meta"`
				PlayInfo struct {
					Mime string `json:"mime"`
					URL  string `json:"url"`
				} `json:"play_info"`
			} `json:"playback_list"`
		} `json:"media_info"`
	} `json:"page_info"`
}

func weiboStatusByID(client *http.Client, mid string) (weiboStatus, error) {
	var st weiboStatus
	target := weiboWebBase + "/ajax/statuses/show?id=" + url.QueryEscape(mid)
	body, err := weiboAJAX(client, http.MethodGet, target, nil, weiboReferer)
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(body, &st); err != nil {
		return st, fmt.Errorf("parse weibo status: %w", err)
	}
	// An unknown id does not fail: the endpoint returns some other post, and a
	// deleted one can come back with no id at all.
	if st.ID == 0 {
		return st, fmt.Errorf("weibo returned no status for id %s (post may be deleted or private)", mid)
	}
	if strconv.FormatInt(st.ID, 10) != mid {
		return st, fmt.Errorf("weibo returned status %d for requested id %s (post may be deleted or private)", st.ID, mid)
	}
	return st, nil
}

type weiboTvComponent struct {
	Code string `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		Play struct {
			Mid      int64  `json:"mid"`
			OID      string `json:"oid"`
			Title    string `json:"title"`
			Text     string `json:"text"`
			Duration string `json:"duration"`
			RealDate int64  `json:"real_date"`
			Cover    string `json:"cover_image"`
			Author   string `json:"author"`
			Nickname string `json:"nickname"`
			User     struct {
				ID int64 `json:"id"`
			} `json:"user"`
			URLs map[string]string `json:"urls"`
		} `json:"Component_Play_Playinfo"`
	} `json:"data"`
}

func weiboTVByOID(client *http.Client, oid string) (weiboTvComponent, error) {
	var tv weiboTvComponent
	page := "/tv/show/" + oid
	target := weiboWebBase + "/tv/api/component?page=" + page
	form := url.Values{}
	form.Set("data", `{"Component_Play_Playinfo":{"oid":"`+oid+`"}}`)
	body, err := weiboAJAX(client, http.MethodPost, target, form, weiboWebBase+page)
	if err != nil {
		return tv, err
	}
	if err := json.Unmarshal(body, &tv); err != nil {
		return tv, fmt.Errorf("parse weibo tv component: %w", err)
	}
	if tv.Code != "100000" {
		return tv, fmt.Errorf("weibo tv component error %s: %s", tv.Code, tv.Msg)
	}
	if tv.Data.Play.Mid == 0 {
		return tv, fmt.Errorf("weibo tv component has no status id")
	}
	return tv, nil
}

// normalizeWeiboMediaURL turns the protocol-relative CDN URLs returned by some
// endpoints into https URLs.
func normalizeWeiboMediaURL(u string) string {
	u = strings.TrimSpace(u)
	switch {
	case strings.HasPrefix(u, "//"):
		return "https:" + u
	case strings.HasPrefix(u, "http://"):
		return "https://" + strings.TrimPrefix(u, "http://")
	}
	return u
}

// weiboRenditionRank maps a human label to a comparable height so renditions
// from the TV endpoint (which only exposes labels) sort the same way as the
// quality_index numbers from the status endpoint.
func weiboRenditionRank(label string) int {
	l := strings.ToLower(label)
	for _, p := range []struct {
		needle string
		rank   int
	}{{"4k", 2160}, {"2160", 2160}, {"2k", 1440}, {"1440", 1440}, {"1080", 1080}, {"720", 720}, {"480", 480}, {"360", 360}} {
		if strings.Contains(l, p.needle) {
			return p.rank
		}
	}
	return 0
}

// pickWeiboRendition returns the highest-ranked usable MP4 rendition.
func pickWeiboRendition(rs []weiboRendition) (weiboRendition, error) {
	var best weiboRendition
	found := false
	for _, r := range rs {
		if r.URL == "" {
			continue
		}
		if !found || r.Rank > best.Rank {
			best, found = r, true
		}
	}
	if !found {
		return weiboRendition{}, fmt.Errorf("no downloadable weibo rendition")
	}
	return best, nil
}

func weiboVideoFromStatus(st weiboStatus) weiboVideo {
	mi := st.PageInfo.MediaInfo
	vid := weiboVideo{
		ID:          strconv.FormatInt(st.ID, 10),
		Title:       weiboTitle(st.TextRaw, st.PageInfo.PageTitle),
		Description: strings.TrimSpace(st.TextRaw),
		Author:      st.User.ScreenName,
		AuthorID:    strconv.FormatInt(st.User.ID, 10),
		DurationMS:  mi.Duration * 1000,
		CoverURL:    normalizeWeiboMediaURL(st.PageInfo.PagePic),
	}
	if mi.BigPic.PicBig.URL != "" {
		vid.CoverURL = normalizeWeiboMediaURL(mi.BigPic.PicBig.URL)
	}
	if ts, err := time.Parse("Mon Jan 02 15:04:05 -0700 2006", st.CreatedAt); err == nil {
		vid.PublishedAt = ts
	}
	if st.Mblogid != "" && st.User.ID != 0 {
		vid.WebpageURL = fmt.Sprintf("%s/%d/%s", weiboBase, st.User.ID, st.Mblogid)
	} else {
		vid.WebpageURL = "https://m.weibo.cn/detail/" + vid.ID
	}
	for _, p := range mi.PlaybackList {
		if !strings.HasPrefix(strings.ToLower(p.PlayInfo.Mime), "video/") {
			continue
		}
		u := normalizeWeiboMediaURL(p.PlayInfo.URL)
		if u == "" {
			continue
		}
		name := p.Meta.QualityLabel
		if name == "" {
			name = p.Meta.Label
		}
		vid.Renditions = append(vid.Renditions, weiboRendition{
			Name:  name,
			Label: p.Meta.Label,
			URL:   u,
			Rank:  p.Meta.QualityIndex,
		})
	}
	if len(vid.Renditions) == 0 {
		// Older posts omit playback_list; fall back to the flat stream fields.
		for label, u := range map[string]string{
			"hd": mi.StreamHD, "sd": mi.StreamURL, "720p": mi.MP4720, "mp4_hd": mi.MP4HD,
		} {
			if u == "" {
				continue
			}
			vid.Renditions = append(vid.Renditions, weiboRendition{
				Name:  label,
				Label: label,
				URL:   normalizeWeiboMediaURL(u),
				Rank:  weiboRenditionRank(label),
			})
		}
	}
	return vid
}

func weiboVideoFromTV(tv weiboTvComponent) weiboVideo {
	p := tv.Data.Play
	vid := weiboVideo{
		ID:          strconv.FormatInt(p.Mid, 10),
		Title:       weiboTitle(p.Text, p.Title),
		Description: strings.TrimSpace(p.Text),
		Author:      p.Author,
		AuthorID:    strconv.FormatInt(p.User.ID, 10),
		CoverURL:    normalizeWeiboMediaURL(p.Cover),
		WebpageURL:  "https://m.weibo.cn/detail/" + strconv.FormatInt(p.Mid, 10),
	}
	if vid.Author == "" {
		vid.Author = p.Nickname
	}
	if p.RealDate > 0 {
		vid.PublishedAt = time.Unix(p.RealDate, 0)
	}
	vid.DurationMS = weiboDurationMS(p.Duration)
	for label, u := range p.URLs {
		if u == "" {
			continue
		}
		vid.Renditions = append(vid.Renditions, weiboRendition{
			Name:  label,
			Label: label,
			URL:   normalizeWeiboMediaURL(u),
			Rank:  weiboRenditionRank(label),
		})
	}
	return vid
}

// weiboDurationMS parses the TV endpoint's "m:ss" / "h:mm:ss" duration.
func weiboDurationMS(s string) int {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0
	}
	total := 0
	for _, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n < 0 {
			return 0
		}
		total = total*60 + n
	}
	return total * 1000
}

// weiboTitle prefers the post text's first line over the generic page title.
func weiboTitle(text, fallback string) string {
	line := strings.TrimSpace(text)
	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	line = strings.TrimSpace(strings.TrimRight(line, "\u200b"))
	if line == "" {
		line = strings.TrimSpace(fallback)
	}
	if line == "" {
		line = "weibo video"
	}
	return truncate(line, 120)
}

func fetchWeiboVideo(target string, cookies []*http.Cookie) (weiboVideo, error) {
	ref, err := parseWeiboRef(target)
	if err != nil {
		return weiboVideo{}, err
	}
	client := weiboClient(cookies)
	if err := weiboEnsureVisitor(client, false); err != nil {
		return weiboVideo{}, err
	}
	var vid weiboVideo
	if ref.mid != "" {
		st, err := weiboStatusByID(client, ref.mid)
		if err != nil {
			return vid, err
		}
		vid = weiboVideoFromStatus(st)
	} else {
		tv, err := weiboTVByOID(client, ref.oid)
		if err != nil {
			return vid, err
		}
		vid = weiboVideoFromTV(tv)
	}
	if len(vid.Renditions) == 0 {
		return vid, fmt.Errorf("weibo post has no video stream (it may need a logged-in session; pass --cookies)")
	}
	return vid, nil
}

func weiboMeta(target string, cookies []*http.Cookie) (videoMeta, error) {
	vid, err := fetchWeiboVideo(target, cookies)
	if err != nil {
		return videoMeta{}, err
	}
	meta := videoMeta{
		Platform:    platformWeibo,
		ID:          vid.ID,
		Title:       vid.Title,
		Description: vid.Description,
		Author:      vid.Author,
		AuthorID:    vid.AuthorID,
		DurationMS:  vid.DurationMS,
		CoverURL:    vid.CoverURL,
		WebpageURL:  vid.WebpageURL,
	}
	if !vid.PublishedAt.IsZero() {
		meta.PublishedAt = vid.PublishedAt.Format(time.RFC3339)
	}
	best, err := pickWeiboRendition(vid.Renditions)
	if err == nil {
		meta.Height = weiboRenditionHeight(best)
	}
	return meta, nil
}

// weiboRenditionHeight reports the pixel height behind a rendition. The status
// endpoint ranks 2K as 1500, so the label wins when it carries a height.
func weiboRenditionHeight(r weiboRendition) int {
	if h := weiboRenditionRank(r.Label); h > 0 {
		return h
	}
	if h := weiboRenditionRank(r.Name); h > 0 {
		return h
	}
	if r.Rank >= 1440 {
		return 1440
	}
	return r.Rank
}

// downloadWeiboItem downloads one Weibo video as a single MP4 (no ffmpeg
// merge) and writes the same cover/metadata layout as the other platforms.
func downloadWeiboItem(it Item, outRoot string, cookies []*http.Cookie) (downloadResult, error) {
	var res downloadResult
	target := it.URL
	if target == "" {
		target = it.AwemeID
	}
	vid, err := fetchWeiboVideo(target, cookies)
	if err != nil {
		return res, err
	}
	best, err := pickWeiboRendition(vid.Renditions)
	if err != nil {
		return res, err
	}
	res.Quality = best.Name
	it.AwemeID = vid.ID
	if it.Desc == "" {
		it.Desc = vid.Title
	}
	if it.Author == "" {
		it.Author = vid.Author
	}
	if it.Author == "" {
		it.Author = "unknown"
	}
	if it.CoverURL == "" {
		it.CoverURL = vid.CoverURL
	}
	if it.DurationMS == 0 {
		it.DurationMS = vid.DurationMS
	}
	if it.CreateTime == 0 && !vid.PublishedAt.IsZero() {
		it.CreateTime = vid.PublishedAt.Unix()
	}
	dir := filepath.Join(outRoot, platformWeibo, safeName(it.Author))
	base := it.AwemeID + "_" + safeName(it.Desc)
	res.Video = filepath.Join(dir, base+".mp4")
	res.Cover = filepath.Join(dir, base+".jpg")
	res.Meta = filepath.Join(dir, base+".json")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return res, err
	}

	client := weiboClient(cookies)
	// Media downloads can run for minutes: no client timeout here, downloadFile
	// carries its own 30-minute context.
	dlClient := &http.Client{Jar: client.Jar}
	if _, err := downloadFile(best.URL, res.Video, weiboReferer, dlClient); err != nil {
		// Some CDN tiers reject plain GETs and only serve bounded ranges.
		if _, err2 := downloadRanged(best.URL, res.Video, weiboReferer, dlClient); err2 != nil {
			return res, fmt.Errorf("video: %w (fallback also failed: %v)", err, err2)
		}
	}
	st, err := os.Stat(res.Video)
	if err != nil {
		return res, err
	}
	res.Bytes = st.Size()
	emitProgress(1.0)

	if it.CoverURL != "" {
		if _, err := downloadFile(it.CoverURL, res.Cover, weiboReferer, dlClient, progressRange{silent: true}); err != nil {
			fmt.Printf("  warning: cover download failed: %v\n", err)
			res.Cover = ""
		}
	}
	meta := struct {
		Platform  string `json:"platform"`
		Item      Item   `json:"item"`
		Quality   string `json:"quality"`
		FetchedAt string `json:"downloaded_at"`
	}{platformWeibo, it, best.Name, time.Now().Format(time.RFC3339)}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return res, err
	}
	if err := os.WriteFile(res.Meta, data, 0o644); err != nil {
		return res, fmt.Errorf("metadata: %w", err)
	}
	return res, nil
}

// runGetWeibo handles `vidpuller get <weibo-url>`.
func runGetWeibo(target string, o options) int {
	vid, err := fetchWeiboVideo(target, sessionCookies)
	if err != nil {
		fmt.Fprintln(os.Stderr, "resolve:", err)
		return 1
	}
	it := Item{AwemeID: vid.ID, Desc: vid.Title, Author: vid.Author, URL: target}
	if !o.force {
		st := loadState(o.out + "/" + stateFile)
		if st.has(platformWeibo, it.AwemeID) {
			fmt.Println("already downloaded, skip (use --force to download again)")
			return 0
		}
	}
	res, err := downloadWeiboItem(it, o.out, sessionCookies)
	if err != nil {
		fmt.Fprintln(os.Stderr, "download failed:", err)
		return 1
	}
	st := loadState(o.out + "/" + stateFile)
	st.mark(platformWeibo, it, res.Video)
	if err := st.save(o.out + "/" + stateFile); err != nil {
		fmt.Fprintf(os.Stderr, "warning: save state: %v\n", err)
	}
	quality := ""
	if res.Quality != "" {
		quality = ", " + res.Quality
	}
	fmt.Printf("done %s (%s%s)\n", res.Video, humanBytes(res.Bytes), quality)
	return 0
}
