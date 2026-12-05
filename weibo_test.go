package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWeiboBidToMid(t *testing.T) {
	cases := []struct {
		bid string
		mid string
	}{
		{"RuxIe2GUO", "5372794340641626"},
		{"Ruvrh9InI", "5372706952315558"},
	}
	for _, tc := range cases {
		got, err := weiboBidToMid(tc.bid)
		if err != nil {
			t.Fatalf("%s: %v", tc.bid, err)
		}
		if got != tc.mid {
			t.Fatalf("%s -> %s, want %s", tc.bid, got, tc.mid)
		}
	}
	for _, bad := range []string{"", "short", "RuxIe2GU!", "1234567890"} {
		if _, err := weiboBidToMid(bad); err == nil {
			t.Fatalf("%q should be rejected", bad)
		}
	}
}

func TestParseWeiboRef(t *testing.T) {
	const mid = "5372794340641626"
	const oid = "1034:5372794016301079"
	cases := []struct {
		target string
		mid    string
		oid    string
	}{
		{"https://weibo.com/6198648442/RuxIe2GUO", mid, ""},
		{"https://weibo.com/6198648442/5372794340641626?refer_flag=1001030103_", mid, ""},
		{"https://m.weibo.cn/detail/5372794340641626", mid, ""},
		{"https://m.weibo.cn/status/5372794340641626", mid, ""},
		{"https://weibo.com/tv/show/1034:5372794016301079", "", oid},
		{"https://video.weibo.com/show?fid=1034:5372794016301079", "", oid},
		{"RuxIe2GUO", mid, ""},
		{"5372794340641626", mid, ""},
	}
	for _, tc := range cases {
		ref, err := parseWeiboRef(tc.target)
		if err != nil {
			t.Fatalf("%s: %v", tc.target, err)
		}
		if ref.mid != tc.mid || ref.oid != tc.oid {
			t.Fatalf("%s -> %+v, want mid=%q oid=%q", tc.target, ref, tc.mid, tc.oid)
		}
	}
	if _, err := parseWeiboRef("https://example.com/watch?v=1"); err == nil {
		t.Fatal("non-weibo URL should be rejected")
	}
}

func TestPickWeiboRendition(t *testing.T) {
	rs := []weiboRendition{
		{Name: "480p", Label: "mp4_hd", URL: "u480", Rank: 480},
		{Name: "2K60", Label: "mp4_1440p60", URL: "u1440", Rank: 1500},
		{Name: "1080p", Label: "mp4_1080p", URL: "u1080", Rank: 1080},
		{Name: "empty", Label: "mp4_720p", URL: "", Rank: 720},
	}
	best, err := pickWeiboRendition(rs)
	if err != nil {
		t.Fatal(err)
	}
	if best.URL != "u1440" {
		t.Fatalf("best = %+v", best)
	}
	if _, err := pickWeiboRendition(nil); err == nil {
		t.Fatal("empty renditions should fail")
	}
}

func TestWeiboRenditionHeight(t *testing.T) {
	cases := []struct {
		r    weiboRendition
		want int
	}{
		{weiboRendition{Label: "mp4_1440p60", Name: "2K60", Rank: 1500}, 1440},
		{weiboRendition{Label: "mp4_1080p", Name: "1080p", Rank: 1080}, 1080},
		{weiboRendition{Label: "super", Name: "4K", Rank: 2160}, 2160},
		{weiboRendition{Label: "x", Name: "y", Rank: 900}, 900},
	}
	for _, tc := range cases {
		if got := weiboRenditionHeight(tc.r); got != tc.want {
			t.Fatalf("%+v -> %d, want %d", tc.r, got, tc.want)
		}
	}
}

func TestNormalizeWeiboMediaURL(t *testing.T) {
	cases := map[string]string{
		"//f.video.weibocdn.com/a.mp4":   "https://f.video.weibocdn.com/a.mp4",
		"http://f.video.weibocdn.com/a":  "https://f.video.weibocdn.com/a",
		"https://f.video.weibocdn.com/a": "https://f.video.weibocdn.com/a",
		"":                               "",
	}
	for in, want := range cases {
		if got := normalizeWeiboMediaURL(in); got != want {
			t.Fatalf("%q -> %q, want %q", in, got, want)
		}
	}
}

func TestWeiboDurationMS(t *testing.T) {
	cases := map[string]int{"2:07": 127000, "1:02:03": 3723000, "": 0, "nope": 0}
	for in, want := range cases {
		if got := weiboDurationMS(in); got != want {
			t.Fatalf("%q -> %d, want %d", in, got, want)
		}
	}
}

// weiboStatusPayload is a trimmed copy of a real statuses/show response.
const weiboStatusPayload = `{
  "id": 5372794340641626,
  "mblogid": "RuxIe2GUO",
  "text_raw": "first line\nsecond line",
  "created_at": "Sat Dec 05 15:57:35 +0800 2026",
  "user": {"id": 6198648442, "screen_name": "tester"},
  "page_info": {
    "page_title": "tester video",
    "page_pic": "https://wx2.sinaimg.cn/orj480/cover.jpg",
    "media_info": {
      "duration": 127,
      "big_pic_info": {"pic_big": {"url": "https://wx2.sinaimg.cn/orj1080/cover.jpg"}},
      "playback_list": [
        {"meta": {"label": "mp4_1440p60", "quality_label": "2K60", "quality_index": 1500},
         "play_info": {"mime": "video/mp4", "url": "//f.video.weibocdn.com/1440.mp4"}},
        {"meta": {"label": "mp4_1080p", "quality_label": "1080p", "quality_index": 1080},
         "play_info": {"mime": "video/mp4", "url": "//f.video.weibocdn.com/1080.mp4"}},
        {"meta": {"label": "scrubber_hd"},
         "play_info": {"mime": "image/jpeg", "url": "//wx4.sinaimg.cn/scrubber.jpg"}},
        {"meta": {"label": "zh_media_subtitle"},
         "play_info": {"mime": "application/x-subrip", "url": "//podcast.video.weibocdn.com/a.srt"}}
      ]
    }
  }
}`

func TestWeiboVideoFromStatus(t *testing.T) {
	var st weiboStatus
	if err := json.Unmarshal([]byte(weiboStatusPayload), &st); err != nil {
		t.Fatal(err)
	}
	vid := weiboVideoFromStatus(st)
	if vid.ID != "5372794340641626" {
		t.Fatalf("id = %q", vid.ID)
	}
	if vid.Title != "first line" {
		t.Fatalf("title = %q", vid.Title)
	}
	if vid.Author != "tester" || vid.AuthorID != "6198648442" {
		t.Fatalf("author = %q / %q", vid.Author, vid.AuthorID)
	}
	if vid.DurationMS != 127000 {
		t.Fatalf("duration = %d", vid.DurationMS)
	}
	if vid.PublishedAt.Format("2006-01-02T15:04:05Z07:00") != "2026-12-05T15:57:35+08:00" {
		t.Fatalf("published = %s", vid.PublishedAt)
	}
	if vid.CoverURL != "https://wx2.sinaimg.cn/orj1080/cover.jpg" {
		t.Fatalf("cover = %q", vid.CoverURL)
	}
	if vid.WebpageURL != "https://weibo.com/6198648442/RuxIe2GUO" {
		t.Fatalf("webpage = %q", vid.WebpageURL)
	}
	if len(vid.Renditions) != 2 {
		t.Fatalf("renditions = %+v", vid.Renditions)
	}
	if vid.Renditions[0].URL != "https://f.video.weibocdn.com/1440.mp4" {
		t.Fatalf("url = %q", vid.Renditions[0].URL)
	}
	best, err := pickWeiboRendition(vid.Renditions)
	if err != nil || best.Name != "2K60" {
		t.Fatalf("best = %+v err = %v", best, err)
	}
}

const weiboTvPayload = `{"code":"100000","msg":"succ","data":{"Component_Play_Playinfo":{
  "mid":5372794340641626,"oid":"1034:5372794016301079","title":"tester video",
  "text":"tv text","duration":"2:07","real_date":1796457378,
  "cover_image":"//wx2.sinaimg.cn/orj480/cover.jpg","author":"tester","user":{"id":6198648442},
  "urls":{"2K60":"//f.video.weibocdn.com/1440.mp4","1080P":"//f.video.weibocdn.com/1080.mp4",
          "720P":"//f.video.weibocdn.com/720.mp4","480P":"//f.video.weibocdn.com/480.mp4"}}}}`

func TestWeiboVideoFromTV(t *testing.T) {
	var tv weiboTvComponent
	if err := json.Unmarshal([]byte(weiboTvPayload), &tv); err != nil {
		t.Fatal(err)
	}
	vid := weiboVideoFromTV(tv)
	if vid.ID != "5372794340641626" || vid.DurationMS != 127000 {
		t.Fatalf("id/duration = %q/%d", vid.ID, vid.DurationMS)
	}
	if vid.CoverURL != "https://wx2.sinaimg.cn/orj480/cover.jpg" {
		t.Fatalf("cover = %q", vid.CoverURL)
	}
	if len(vid.Renditions) != 4 {
		t.Fatalf("renditions = %+v", vid.Renditions)
	}
	best, err := pickWeiboRendition(vid.Renditions)
	if err != nil || best.Rank != 1440 {
		t.Fatalf("best = %+v err = %v", best, err)
	}
}

func TestWeiboPlatformDetection(t *testing.T) {
	if got := normalizePlatform("weibo"); got != platformWeibo {
		t.Fatalf("normalizePlatform = %q", got)
	}
	tl := &Timeline{Items: []Item{{AwemeID: "5372794340641626", URL: "https://weibo.com/1/RuxIe2GUO"}}}
	if got := detectPlatform(tl, "timeline.json", ""); got != platformWeibo {
		t.Fatalf("detect = %q", got)
	}
	if got := platformForItem(tl, tl.Items[0], "", ""); got != platformWeibo {
		t.Fatalf("per item = %q", got)
	}
	tl2 := &Timeline{Source: "weibo"}
	if got := detectPlatform(tl2, "", ""); got != platformWeibo {
		t.Fatalf("source = %q", got)
	}
}

func TestWeiboStatusRejectsMismatchedID(t *testing.T) {
	srv := newWeiboTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":1111111111111111,"mblogid":"Other"}`)
	})
	defer srv.Close()
	client := weiboClient(nil)
	_, err := weiboStatusByID(client, "5372794340641626")
	if err == nil || !strings.Contains(err.Error(), "returned status") {
		t.Fatalf("err = %v", err)
	}
}

func TestWeiboStatusBootstrapsVisitor(t *testing.T) {
	var statusCalls int
	srv := newWeiboTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		statusCalls++
		if _, err := r.Cookie("SUB"); err != nil {
			http.Redirect(w, r, "/visitor/visitor", http.StatusFound)
			return
		}
		fmt.Fprint(w, weiboStatusPayload)
	})
	defer srv.Close()
	client := weiboClient(nil)
	st, err := weiboStatusByID(client, "5372794340641626")
	if err != nil {
		t.Fatal(err)
	}
	if st.ID != 5372794340641626 {
		t.Fatalf("id = %d", st.ID)
	}
	if statusCalls != 2 {
		t.Fatalf("status calls = %d, want 2 (redirect + retry)", statusCalls)
	}
}

// newWeiboTestServer points the request bases at a local server that serves
// the visitor endpoints, and restores them when the test ends.
func newWeiboTestServer(t *testing.T, status http.HandlerFunc) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/visitor/genvisitor", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `gen_callback({"retcode":20000000,"tid":"tid-test"})`)
	})
	mux.HandleFunc("/visitor/visitor", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "SUB", Value: "visitor-test", Path: "/"})
		fmt.Fprint(w, `<html>visitor</html>`)
	})
	mux.HandleFunc("/ajax/statuses/show", status)
	srv := httptest.NewServer(mux)
	oldWeb, oldPassport := weiboWebBase, weiboPassportBase
	weiboWebBase, weiboPassportBase = srv.URL, srv.URL
	t.Cleanup(func() {
		weiboWebBase, weiboPassportBase = oldWeb, oldPassport
		srv.Close()
	})
	return srv
}
