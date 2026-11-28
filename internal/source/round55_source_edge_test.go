package source

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"

	"kankan/internal/model"
	"kankan/internal/parser/m3u"
)

var r55srcMarkupHooks = regexp.MustCompile(`(?i)\son[a-z]+\s*=|innerHTML|insertAdjacentHTML|outerHTML|document\.write|\beval\s*\(|javascript:`)

// r55srcPanel is a minimal Xtream Codes panel that answers player_api.php and
// records the query of every API request.
type r55srcPanel struct {
	handler func(action string) string

	mu       sync.Mutex
	rawQuery []string
	requests []url.Values
}

func (p *r55srcPanel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/player_api.php") {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	p.mu.Lock()
	p.requests = append(p.requests, q)
	p.rawQuery = append(p.rawQuery, r.URL.RawQuery)
	p.mu.Unlock()
	_, _ = io.WriteString(w, p.handler(q.Get("action")))
}

func (p *r55srcPanel) client(t *testing.T) *XtreamClient {
	t.Helper()
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	return &XtreamClient{
		ServerURL: srv.URL + "/panel/",
		Username:  "u ser/+?=&#%user",
		Password:  `p@ss word/1?2#3&4=5%6+7;8,9:0~"x'`,
		Client:    srv.Client(),
	}
}

// r55srcCheckQuery verifies the credentials of an API-style query.
func r55srcCheckQuery(t *testing.T, q url.Values, user, pass, action string) {
	t.Helper()
	if q.Get("username") != user || q.Get("action") != action {
		t.Fatalf("query = %s, want username %q and action %q", q.Encode(), user, action)
	}
	if got := q.Get("password"); got != pass {
		t.Fatalf("credential parameter = %q, want %q", got, pass)
	}
}

func TestRound55SourceXtreamIgnoresNonTextFieldValues(t *testing.T) {
	panel := &r55srcPanel{handler: func(action string) string {
		switch action {
		case "":
			return `{"user_info":{"auth":1,"status":"Active","exp_date":[],"message":{"note":"renew"},"max_connections":[]},
				"server_info":{"url":[],"port":[]}}`
		case "get_live_categories":
			return `[{"category_id":"1","category_name":"News"},{"category_id":[],"category_name":"Broken"},
				{"category_id":2,"category_name":"Sports"},{"category_id":true,"category_name":"Other"}]`
		default:
			return `[{"stream_id":1,"name":"One","category_id":2,"direct_source":[],"stream_icon":[],"epg_channel_id":[],"tv_archive":1},
				{"stream_id":"2","name":[],"category_id":"1","direct_source":"http://direct.example/two.m3u8","stream_icon":{"url":"x"}},
				{"stream_id":[],"name":"Three","direct_source":"http://direct.example/three.ts"},
				{"stream_id":[],"name":"Four","direct_source":[]},
				{"stream_id":5,"name":"Five","category_id":"1","direct_source":true,"stream_icon":false,"epg_channel_id":{},"tv_archive":1},
				{"stream_id":6,"name":"Six","direct_source":"   ","category_id":"7"}]`
		}
	}}
	x := panel.client(t)
	res, err := x.FetchLive(t.Context())
	if err != nil {
		t.Fatalf("FetchLive: %v", err)
	}
	base := strings.TrimSuffix(x.ServerURL, "/")
	live := func(id string) string {
		return base + "/live/" + url.PathEscape(x.Username) + "/" + url.PathEscape(x.Password) + "/" + id + ".ts"
	}
	wantURLs := []string{live("1"), "http://direct.example/two.m3u8", "http://direct.example/three.ts", live("5"), live("6")}
	wantNames := []string{"One", model.DefaultUntitledChannel, "Three", "Five", "Six"}
	wantGroups := []string{"Sports", "News", model.DefaultUncategorizedGroup, "News", model.DefaultUncategorizedGroup}
	wantIDs := []string{"1", "2", "", "5", "6"}
	if len(res.Channels) != len(wantURLs) {
		t.Fatalf("got %d channels, want %d: %+v", len(res.Channels), len(wantURLs), res.Channels)
	}
	for i, ch := range res.Channels {
		if ch.URL() != wantURLs[i] || ch.Name() != wantNames[i] || ch.Group() != wantGroups[i] ||
			ch[model.KeyStreamID] != wantIDs[i] {
			t.Errorf("channel %d = %v, want name %q group %q stream %q url %q", i, ch, wantNames[i], wantGroups[i], wantIDs[i], wantURLs[i])
		}
		// An unset field that the panel renders as [] / {} / a boolean must never
		// survive into any channel attribute.
		for key, value := range ch {
			if value == "[]" || value == "{}" || value == "true" || value == "false" {
				t.Errorf("channel %d carries raw JSON %q in %q", i, value, key)
			}
		}
		wantCatchup := ""
		if i == 0 || i == 3 {
			wantCatchup = "xtream"
		}
		if ch[model.KeyCatchup] != wantCatchup || (wantCatchup == "") != (ch[model.KeyCatchupSource] == "") {
			t.Errorf("channel %d catchup = %q / %q, want mode %q", i, ch[model.KeyCatchup], ch[model.KeyCatchupSource], wantCatchup)
		}
	}

	baseURL, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse base URL: %v", err)
	}
	stream, err := url.Parse(res.Channels[0].URL())
	if err != nil || strings.Count(stream.EscapedPath(), "/") != 5 || !strings.HasPrefix(stream.EscapedPath(), "/panel/live/") ||
		stream.RawQuery != "" || stream.Fragment != "" || stream.Host != baseURL.Host {
		t.Fatalf("stream URL does not keep the credentials inside their own path segments: %+v (%v)", stream, err)
	}
	if det := DetectURL(res.Channels[0].URL()); det.Kind != URLKindXtreamChannel || det.ServerURL != base ||
		det.Username != x.Username || det.Password != x.Password || det.StreamID != "1" {
		t.Errorf("DetectURL(%s) = %+v", res.Channels[0].URL(), det)
	}

	timeshift, err := url.Parse(res.Channels[0][model.KeyCatchupSource])
	if err != nil || timeshift.Path != "/panel/streaming/timeshift.php" || timeshift.Query().Get("stream") != "1" ||
		timeshift.Query().Get("start") != "${(b)yyyy-MM-dd:HH-mm}" || timeshift.Query().Get("duration") != "${duration_min}" {
		t.Fatalf("timeshift URL = %+v, %v", timeshift, err)
	}
	r55srcCheckQuery(t, timeshift.Query(), x.Username, x.Password, "")

	if len(res.URLTvgs) != 1 {
		t.Fatalf("guide URLs = %v, want exactly one XMLTV URL", res.URLTvgs)
	}
	epg, err := url.Parse(res.URLTvgs[0])
	if err != nil || epg.Path != "/panel/xmltv.php" {
		t.Fatalf("XMLTV URL = %+v, %v", epg, err)
	}
	r55srcCheckQuery(t, epg.Query(), x.Username, x.Password, "")

	if got := res.Categories; len(got) != 3 || got[0] != "News" || got[1] != "Sports" || got[2] != model.DefaultUncategorizedGroup {
		t.Errorf("categories = %v, want [News Sports %s]", got, model.DefaultUncategorizedGroup)
	}
	if res.ExpDate != "" || res.ExtraInfo != "" || res.MetaData["max_connections"] != "" || res.MetaData["status"] != "active" {
		t.Errorf("account summary = exp %q info %q meta %v, want empty non-text fields", res.ExpDate, res.ExtraInfo, res.MetaData)
	}

	panel.mu.Lock()
	defer panel.mu.Unlock()
	wantActions := []string{"", "get_live_categories", "get_live_streams"}
	if len(panel.requests) != len(wantActions) {
		t.Fatalf("got %d API requests, want %d", len(panel.requests), len(wantActions))
	}
	for i, q := range panel.requests {
		r55srcCheckQuery(t, q, x.Username, x.Password, wantActions[i])
		// Three parameters for an action request, two for the account request.
		wantAmpersands := 2
		if wantActions[i] == "" {
			wantAmpersands = 1
		}
		if got := panel.rawQuery[i]; strings.ContainsAny(got, " /?#\"'") || strings.Count(got, "&") != wantAmpersands {
			t.Errorf("raw query %q exposes unescaped credential characters", got)
		}
	}
}

func TestRound55SourceXtreamOnlyNonTextStreamsIsZeroChannels(t *testing.T) {
	panel := &r55srcPanel{handler: func(action string) string {
		switch action {
		case "":
			return `{"user_info":{"auth":1,"status":"Active"}}`
		case "get_live_categories":
			return `[]`
		default:
			return `[{"stream_id":[],"direct_source":[]},{"stream_id":{},"direct_source":"","name":"Broken"},{"stream_id":"","direct_source":false}]`
		}
	}}
	_, err := panel.client(t).FetchLive(t.Context())
	var srcErr *model.SourceError
	if !errors.As(err, &srcErr) || srcErr.Kind != model.ErrKindZeroChannels || srcErr.Stage != "channels" {
		t.Fatalf("FetchLive over unusable streams = %v, want a zero-channels error", err)
	}
}

func TestRound55SourceXtreamServerInfoFieldTypes(t *testing.T) {
	const fallback = "http://panel.example:8080/sub"
	tests := []struct{ name, serverInfo, want string }{
		{"missing", `{}`, fallback},
		{"not an object", `[]`, fallback},
		{"array host", `{"url":[],"port":9090}`, fallback},
		{"object host", `{"url":{"host":"cdn.example"},"port":9090}`, fallback},
		{"boolean host", `{"url":true,"port":9090}`, fallback},
		{"null host", `{"url":null,"port":9090}`, fallback},
		{"host without scheme", `{"url":"cdn.example","port":9090}`, "http://cdn.example:9090/sub"},
		{"array port", `{"url":"cdn.example","port":[]}`, "http://cdn.example/sub"},
		{"boolean port", `{"url":"cdn.example","port":true}`, "http://cdn.example/sub"},
		{"numeric https port", `{"url":"https://cdn.example","https_port":8443}`, "https://cdn.example:8443/sub"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveXtreamStreamBase(fallback, ojson.Parse(tt.serverInfo)); got != tt.want {
				t.Errorf("resolveXtreamStreamBase(%s) = %q, want %q", tt.serverInfo, got, tt.want)
			}
		})
	}
}

func TestRound55SourceXtreamExpirationFormatting(t *testing.T) {
	tests := []struct{ raw, want string }{
		{"", ""},
		{"null", ""},
		{"not a date", "not a date"},
		{"2027-01-01", "2027-01-01"},
		{"99999999999999999999", "99999999999999999999"},
		{" 1798807200 ", time.Unix(1798807200, 0).Format("2006-01-02")},
	}
	for _, tt := range tests {
		if got := formatXtreamExpDate(tt.raw); got != tt.want {
			t.Errorf("formatXtreamExpDate(%q) = %q, want %q", tt.raw, got, tt.want)
		}
	}
}

func TestRound55SourceXtreamRedirectCredentialScoping(t *testing.T) {
	type seen struct {
		header http.Header
		query  url.Values
	}
	var (
		mu        sync.Mutex
		foreign   []seen
		sameOrigi []seen
	)
	account := func(host string) string {
		return `{"user_info":{"auth":1,"status":"Active"},"server_info":{"url":"` + host + `"}}`
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		foreign = append(foreign, seen{r.Header.Clone(), r.URL.Query()})
		mu.Unlock()
		_, _ = io.WriteString(w, `[{"category_id":"1","category_name":"News"}]`)
	}))
	t.Cleanup(other.Close)

	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/player_api.php" {
			// Same-origin hop: the client may keep every header it was given.
			mu.Lock()
			sameOrigi = append(sameOrigi, seen{r.Header.Clone(), r.URL.Query()})
			mu.Unlock()
			if r.URL.Query().Get("action") == "" {
				_, _ = io.WriteString(w, account(r.Host))
				return
			}
			_, _ = io.WriteString(w, `[{"stream_id":"1","name":"News","category_id":"1"}]`)
			return
		}
		switch r.URL.Query().Get("action") {
		case "":
			http.Redirect(w, r, "/api/player_api.php?"+r.URL.RawQuery, http.StatusFound)
		case "get_live_categories":
			http.Redirect(w, r, other.URL+"/player_api.php", http.StatusTemporaryRedirect)
		default:
			http.Redirect(w, r, "/api/player_api.php?"+r.URL.RawQuery, http.StatusPermanentRedirect)
		}
	}))
	t.Cleanup(panel.Close)

	x := &XtreamClient{
		ServerURL: panel.URL,
		Username:  "alice",
		Password:  "panel-secret",
		Headers: map[string]string{
			"Authorization": "Bearer panel-token",
			"Cookie":        "sid=panel-session",
			"Referer":       "http://panel.example/",
			"X-Token":       "xt-123",
		},
		Client: panel.Client(),
	}
	res, err := x.FetchLive(t.Context())
	if err != nil {
		t.Fatalf("FetchLive across redirects: %v", err)
	}
	panelHost := strings.TrimPrefix(panel.URL, "http://")
	if len(res.Channels) != 1 || res.Channels[0].URL() != "http://"+panelHost+"/live/alice/panel-secret/1.ts" {
		t.Fatalf("channels = %+v, want one stream on the advertised host", res.Channels)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(sameOrigi) != 2 {
		t.Fatalf("got %d same-origin API requests, want 2", len(sameOrigi))
	}
	for i, s := range sameOrigi {
		r55srcCheckQuery(t, s.query, x.Username, x.Password, []string{"", "get_live_streams"}[i])
		for name, want := range x.Headers {
			if got := s.header.Get(name); got != want {
				t.Errorf("same-origin request %d lost %s: got %q, want %q", i, name, got, want)
			}
		}
	}
	if len(foreign) != 1 {
		t.Fatalf("got %d cross-origin API requests, want 1", len(foreign))
	}
	for _, name := range []string{"Authorization", "Cookie", "Referer"} {
		if got := foreign[0].header.Get(name); got != "" {
			t.Errorf("cross-origin redirect leaked %s: %q", name, got)
		}
	}
	if got := foreign[0].query.Encode(); strings.Contains(got, x.Username) || strings.Contains(got, x.Password) {
		t.Errorf("cross-origin redirect re-attached query credentials: %s", got)
	}
}

// r55srcUploadServer starts an upload listener on loopback for one test.
func r55srcUploadServer(t *testing.T, onUpload func(title string, raw []byte) error) (*LANUploadServer, string) {
	t.Helper()
	srv, err := StartLANUploadServer("127.0.0.1:0", onUpload)
	if err != nil {
		t.Fatalf("StartLANUploadServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv, "http://" + srv.listener.Addr().String()
}

type r55srcReply struct {
	status int
	header http.Header
	body   string
}

// r55srcHTTPClient keeps a stalled request from hanging a test.
var r55srcHTTPClient = &http.Client{Timeout: 15 * time.Second}

func r55srcTry(client *http.Client, req *http.Request) (r55srcReply, error) {
	resp, err := client.Do(req)
	if err != nil {
		return r55srcReply{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return r55srcReply{resp.StatusCode, resp.Header, string(body)}, err
}

// r55srcDo sends req and never aborts the test: a transport failure comes back
// as a reply with status 0 and the error in the body, so the caller reports it
// from its own test goroutine.
func r55srcDo(t *testing.T, client *http.Client, req *http.Request) r55srcReply {
	t.Helper()
	reply, err := r55srcTry(client, req)
	if err != nil {
		return r55srcReply{body: fmt.Sprintf("%s %s: %v", req.Method, req.URL.Path, err)}
	}
	return reply
}

// r55srcSend posts body with the given content type and headers.
func r55srcSend(t *testing.T, client *http.Client, target string, body io.Reader, contentType string, header http.Header) r55srcReply {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, target, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	for name, values := range header {
		req.Header[name] = values
	}
	if client == nil {
		client = r55srcHTTPClient
	}
	return r55srcDo(t, client, req)
}

// r55srcAssertInert requires the content type and the headers that keep a reply
// from being sniffed, cached, or rendered as anything but its declared type.
func r55srcAssertInert(t *testing.T, reply r55srcReply, contentType string) {
	t.Helper()
	if got := reply.header.Get("Content-Type"); got != contentType {
		t.Errorf("Content-Type = %q, want %q", got, contentType)
	}
	if reply.header.Get("X-Content-Type-Options") != "nosniff" || reply.header.Get("Cache-Control") != "no-store" ||
		reply.header.Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("reply lacks the hardening headers: %v", reply.header)
	}
}

// r55srcForm builds a multipart body whose parts keep the given order.
type r55srcForm struct {
	buf bytes.Buffer
	mw  *multipart.Writer
}

func newR55srcForm() *r55srcForm {
	f := &r55srcForm{}
	f.mw = multipart.NewWriter(&f.buf)
	return f
}

func (f *r55srcForm) field(name, value string) {
	if err := f.mw.WriteField(name, value); err != nil {
		panic(err)
	}
}

func (f *r55srcForm) file(fieldname, filename string, raw []byte) {
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, fieldname, filename))
	part, err := f.mw.CreatePart(h)
	if err != nil {
		panic(err)
	}
	_, _ = part.Write(raw)
}

func (f *r55srcForm) finish() (string, *bytes.Buffer) {
	_ = f.mw.Close()
	return f.mw.FormDataContentType(), &f.buf
}

// r55srcBlockingReader ends a request body once release is closed, so the
// server sees an upload that never delivers the rest of its payload. Should the
// reply not come, the body gives up on its own: the Go client waits for a
// request body write to finish before it can report a timeout, so a body that
// never returns would turn a failed assertion into a hung test binary.
type r55srcBlockingReader struct {
	release chan struct{}
}

func (r r55srcBlockingReader) Read([]byte) (int, error) {
	select {
	case <-r.release:
		return 0, io.EOF
	case <-time.After(10 * time.Second):
		return 0, errors.New("stalled request body abandoned")
	}
}

// r55srcPartialPost sends the head of a request whose body then stalls until
// the server has replied, and reports how long the reply took.
func r55srcPartialPost(t *testing.T, target, contentType, head string, contentLength int64, header http.Header) (r55srcReply, time.Duration) {
	t.Helper()
	release := make(chan struct{})
	defer close(release)
	req, err := http.NewRequest(http.MethodPost, target, io.MultiReader(strings.NewReader(head), r55srcBlockingReader{release}))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	req.ContentLength = contentLength
	for name, values := range header {
		req.Header[name] = values
	}
	started := time.Now()
	reply := r55srcDo(t, r55srcHTTPClient, req)
	return reply, time.Since(started)
}

func TestRound55SourceLANUploadTokenCarriers(t *testing.T) {
	// net/http drains an unread chunked body up to the read deadline before it
	// writes a reply, so a short deadline keeps the stalled-body case prompt.
	r55srcSetUploadPacing(t, 300*time.Millisecond, 5*time.Second, 5*time.Second)
	const playlist = "#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://example.com/1.m3u8\n"
	const title = "手机传来的源"
	var uploads atomic.Int32
	srv, base := r55srcUploadServer(t, func(gotTitle string, raw []byte) error {
		uploads.Add(1)
		// Pasted text is trimmed before it reaches the desktop.
		if gotTitle != title || string(raw) != strings.TrimSpace(playlist) {
			t.Errorf("upload = %q / %q, want %q / %q", gotTitle, raw, title, strings.TrimSpace(playlist))
		}
		return nil
	})
	client, token := r55srcHTTPClient, srv.Token()
	if len(token) != 24 {
		t.Fatalf("session token has %d characters, want a 96-bit hex token", len(token))
	}
	if _, err := hex.DecodeString(token); err != nil {
		t.Fatalf("session token %q is not hexadecimal: %v", token, err)
	}
	form := url.Values{"title": {title}, "content": {playlist}}
	multipartBody := func(names ...string) (string, *bytes.Buffer) {
		f := newR55srcForm()
		for _, name := range names {
			switch name {
			case "token":
				f.field("token", token)
			case "title":
				f.field("title", title)
			default:
				f.field("content", playlist)
			}
		}
		return f.finish()
	}
	accepted := []struct {
		name string
		send func() r55srcReply
	}{
		{"query parameter", func() r55srcReply {
			return r55srcSend(t, client, base+"/upload?token="+token, strings.NewReader(form.Encode()), "application/x-www-form-urlencoded", nil)
		}},
		{"X-Upload-Token header", func() r55srcReply {
			return r55srcSend(t, client, base+"/upload", strings.NewReader(form.Encode()), "application/x-www-form-urlencoded",
				http.Header{"X-Upload-Token": {token}})
		}},
		{"multipart token field", func() r55srcReply {
			contentType, body := multipartBody("token", "title", "content")
			return r55srcSend(t, client, base+"/upload", body, contentType, nil)
		}},
		{"urlencoded token field", func() r55srcReply {
			return r55srcSend(t, client, base+"/upload", strings.NewReader((url.Values{"token": {token}}).Encode()+"&"+form.Encode()),
				"application/x-www-form-urlencoded", nil)
		}},
	}
	for _, tt := range accepted {
		t.Run(tt.name, func(t *testing.T) {
			reply := tt.send()
			if reply.status != http.StatusOK || reply.body != "已上传至桌面端，请在桌面端确认导入："+title {
				t.Fatalf("reply = %d %q, want 200 with the imported title", reply.status, reply.body)
			}
			r55srcAssertInert(t, reply, "text/plain; charset=utf-8")
		})
	}
	if got := uploads.Load(); got != int32(len(accepted)) {
		t.Fatalf("%d uploads reached the desktop, want %d", got, len(accepted))
	}

	other := "0" + token[1:]
	if token[0] == '0' {
		other = "1" + token[1:]
	}
	viaQuery := func(tok string) r55srcReply {
		return r55srcSend(t, client, base+"/upload?token="+tok, strings.NewReader(form.Encode()), "application/x-www-form-urlencoded", nil)
	}
	rejected := []struct {
		name string
		send func() r55srcReply
	}{
		{"no token", func() r55srcReply {
			contentType, body := multipartBody("title", "content")
			return r55srcSend(t, client, base+"/upload", body, contentType, nil)
		}},
		{"unknown token", func() r55srcReply { return viaQuery(other) }},
		{"truncated token", func() r55srcReply { return viaQuery(token[:len(token)-1]) }},
		{"extended token", func() r55srcReply { return viaQuery(token + "0") }},
		{"partial token", func() r55srcReply { return viaQuery(token[:8]) }},
		{"upper-cased token", func() r55srcReply { return viaQuery(strings.ToUpper(token)) }},
		{"payload before multipart token", func() r55srcReply {
			contentType, body := multipartBody("title", "content", "token")
			return r55srcSend(t, client, base+"/upload", body, contentType, nil)
		}},
		{"token in an unsupported header", func() r55srcReply {
			return r55srcSend(t, client, base+"/upload", strings.NewReader(form.Encode()), "application/x-www-form-urlencoded",
				http.Header{"Authorization": {"Bearer " + token}})
		}},
		{"urlencoded token behind an undelimited body", func() r55srcReply {
			release := make(chan struct{})
			defer close(release)
			head := "content=" + url.QueryEscape(playlist) + "&token=" + token
			body := io.MultiReader(strings.NewReader(head), r55srcBlockingReader{release})
			return r55srcSend(t, client, base+"/upload", body, "application/x-www-form-urlencoded", nil)
		}},
	}
	for _, tt := range rejected {
		t.Run(tt.name, func(t *testing.T) {
			reply := tt.send()
			if reply.status != http.StatusForbidden || !strings.Contains(reply.body, "令牌") {
				t.Fatalf("reply = %d %q, want 403 naming the upload token", reply.status, reply.body)
			}
			r55srcAssertInert(t, reply, "text/plain; charset=utf-8")
		})
	}
	if got := uploads.Load(); got != int32(len(accepted)) {
		t.Fatalf("a rejected request reached the desktop: %d uploads, want %d", got, len(accepted))
	}
}

func TestRound55SourceLANUploadRefusesUndeliveredPayloadWithoutReading(t *testing.T) {
	// net/http drains an unread chunked body up to the read deadline before it
	// writes a reply unless the connection is closed; set short deadlines before starting.
	r55srcSetUploadPacing(t, 300*time.Millisecond, 5*time.Second, 300*time.Millisecond)
	var uploads atomic.Int32
	srv, base := r55srcUploadServer(t, func(title string, raw []byte) error {
		uploads.Add(1)
		return nil
	})
	const (
		boundary   = "r55srcboundary"
		multipart  = "multipart/form-data; boundary=" + boundary
		urlencoded = "application/x-www-form-urlencoded"
	)
	// The head carries a part header or form key and a stand-in for the first
	// kilobyte of a playlist; the rest of the payload never arrives.
	payload := "--" + boundary + "\r\nContent-Disposition: form-data; name=\"content\"\r\n\r\n" + strings.Repeat("#EXTM3U\n", 1024)
	authed := http.Header{"X-Upload-Token": {srv.Token()}}
	tests := []struct {
		name          string
		target        string
		contentType   string
		head          string
		contentLength int64
		header        http.Header
		want          int
	}{
		{"multipart payload before any token", base + "/upload", multipart, payload, -1, nil, http.StatusForbidden},
		{"urlencoded payload of unknown size", base + "/upload", urlencoded, "content=" + strings.Repeat("x", 1024), -1, nil, http.StatusForbidden},
		{"urlencoded payload above the unverified size", base + "/upload", urlencoded, "content=", lanPreAuthFormBytes + 1, nil, http.StatusForbidden},
		{"declared length above the request cap", base + "/upload", multipart, payload, lanMaxRequestBodyBytes + 1, authed, http.StatusRequestEntityTooLarge},
		{"declared length above the cap without token", base + "/upload", multipart, payload, lanMaxRequestBodyBytes + 1, nil, http.StatusRequestEntityTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reply, elapsed := r55srcPartialPost(t, tt.target, tt.contentType, tt.head, tt.contentLength, tt.header)
			if reply.status != tt.want {
				t.Fatalf("reply = %d %q, want %d", reply.status, reply.body, tt.want)
			}
			if elapsed > 5*time.Second {
				t.Fatalf("reply arrived after %s: the server waited for the payload", elapsed)
			}
			r55srcAssertInert(t, reply, "text/plain; charset=utf-8")
		})
	}
	if uploads.Load() != 0 {
		t.Fatalf("an unverified or oversized request reached the desktop")
	}
}

func TestRound55SourceLANUploadCapsStreamedPayload(t *testing.T) {
	var uploads atomic.Int32
	srv, base := r55srcUploadServer(t, func(title string, raw []byte) error {
		uploads.Add(1)
		return nil
	})
	const boundary = "r55srccap"
	opening := "--" + boundary + "\r\nContent-Disposition: form-data; name=\"token\"\r\n\r\n" + srv.Token() +
		"\r\n--" + boundary + "\r\nContent-Disposition: form-data; name=\"content\"\r\n\r\n"
	closing := "\r\n--" + boundary + "--\r\n"
	mebibyte := strings.Repeat("#", 1<<20)
	parts := []io.Reader{strings.NewReader(opening)}
	for range maxPlaylistBytes>>20 + 1 {
		parts = append(parts, strings.NewReader(mebibyte))
	}
	parts = append(parts, strings.NewReader(closing))

	req, err := http.NewRequest(http.MethodPost, base+"/upload", io.MultiReader(parts...))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	started := time.Now()
	reply, sendErr := r55srcTry(r55srcHTTPClient, req)
	if uploads.Load() != 0 {
		t.Fatalf("an upload above the playlist cap reached the desktop")
	}
	if elapsed := time.Since(started); elapsed > 30*time.Second {
		t.Fatalf("oversized upload was not cut off promptly: %s", elapsed)
	}
	if sendErr != nil {
		// The server closes the connection with payload still inbound, which can
		// surface client-side as a reset instead of the reply.
		t.Logf("client saw %v instead of the 413 reply", sendErr)
		return
	}
	if reply.status != http.StatusRequestEntityTooLarge || !strings.Contains(reply.body, "超过上限") {
		t.Fatalf("reply = %d %q, want 413 naming the size limit", reply.status, reply.body)
	}
	r55srcAssertInert(t, reply, "text/plain; charset=utf-8")
}

func r55srcUTF16(text string, endian unicode.Endianness) []byte {
	out, _, err := transform.Bytes(unicode.UTF16(endian, unicode.IgnoreBOM).NewEncoder(), []byte(text))
	if err != nil {
		panic(err)
	}
	return out
}

// r55srcDecoded normalizes the trailing newlines an upload trims from pasted text.
func r55srcDecoded(raw []byte) string {
	return strings.TrimRight(m3u.DecodeToUTF8(raw), "\r\n")
}

func TestRound55SourceLANUploadKeepsPlaylistBytes(t *testing.T) {
	const text = "#EXTM3U\n#EXTINF:-1 tvg-name=\"央视新闻\" group-title=\"国内\",央视新闻\nhttp://example.com/news.m3u8\n"
	gbk, _, err := transform.Bytes(simplifiedchinese.GB18030.NewEncoder(), []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	encodings := []struct {
		name string
		raw  []byte
	}{
		{"UTF-8 with BOM", append([]byte{0xEF, 0xBB, 0xBF}, text...)},
		{"UTF-16LE", append([]byte{0xFF, 0xFE}, r55srcUTF16(text, unicode.LittleEndian)...)},
		{"UTF-16BE", append([]byte{0xFE, 0xFF}, r55srcUTF16(text, unicode.BigEndian)...)},
		{"UTF-16LE without BOM", r55srcUTF16(text, unicode.LittleEndian)},
		{"GBK", gbk},
	}
	type expectation struct {
		raw   []byte
		exact bool
	}
	// The handler runs on a server goroutine, so the expectation travels by atomics.
	var expected atomic.Pointer[expectation]
	srv, base := r55srcUploadServer(t, func(title string, raw []byte) error {
		want := expected.Load()
		switch {
		case want.exact && !bytes.Equal(raw, want.raw):
			t.Errorf("uploaded file = % x, want % x", raw, want.raw)
		case !want.exact && r55srcDecoded(raw) != r55srcDecoded(want.raw):
			t.Errorf("pasted text decodes to %q, want %q", r55srcDecoded(raw), r55srcDecoded(want.raw))
		}
		return nil
	})
	for _, enc := range encodings {
		t.Run(enc.name, func(t *testing.T) {
			if want := m3u.DecodeToUTF8(enc.raw); !strings.Contains(want, "央视新闻") {
				t.Fatalf("sample playlist decodes to %q, want its channel name", want)
			}
			target := base + "/upload?token=" + srv.Token()

			expected.Store(&expectation{raw: enc.raw, exact: true})
			f := newR55srcForm()
			f.file("file", "手机.m3u", enc.raw)
			contentType, body := f.finish()
			if reply := r55srcSend(t, nil, target, body, contentType, nil); reply.status != http.StatusOK {
				t.Fatalf("file upload = %d %q", reply.status, reply.body)
			}

			expected.Store(&expectation{raw: enc.raw})
			f = newR55srcForm()
			f.field("title", "手机")
			f.field("content", string(enc.raw))
			contentType, body = f.finish()
			if reply := r55srcSend(t, nil, target, body, contentType, nil); reply.status != http.StatusOK {
				t.Fatalf("multipart paste = %d %q", reply.status, reply.body)
			}
			form := url.Values{"title": {"手机"}, "content": {string(enc.raw)}}
			if reply := r55srcSend(t, nil, target, strings.NewReader(form.Encode()), "application/x-www-form-urlencoded", nil); reply.status != http.StatusOK {
				t.Fatalf("urlencoded paste = %d %q", reply.status, reply.body)
			}
		})
	}
}

func TestRound55SourceLANUploadErrorStatuses(t *testing.T) {
	reject := errors.New("不支持的播放列表")
	var fail atomic.Bool
	var uploads atomic.Int32
	srv, base := r55srcUploadServer(t, func(title string, raw []byte) error {
		uploads.Add(1)
		if fail.Load() {
			return reject
		}
		return nil
	})
	const (
		urlencoded = "application/x-www-form-urlencoded"
		playlist   = "content=%23EXTM3U%0A"
	)
	upload := "/upload?token=" + srv.Token()
	tests := []struct {
		name        string
		method      string
		target      string
		contentType string
		body        string
		build       func() (string, *bytes.Buffer)
		wantStatus  int
		wantBody    string
	}{
		{"GET on the upload route", http.MethodGet, upload, "", "", nil, http.StatusMethodNotAllowed, ""},
		{"POST on the page route", http.MethodPost, "/?token=" + srv.Token(), "", playlist, nil, http.StatusMethodNotAllowed, ""},
		{"empty body", http.MethodPost, upload, "", "", nil, http.StatusBadRequest, "请选择文件或粘贴直播源文本"},
		{"blank content", http.MethodPost, upload, "", "content=+%09%0A%0D", nil, http.StatusBadRequest, "请选择文件或粘贴直播源文本"},
		{"malformed multipart", http.MethodPost, upload, "multipart/form-data; boundary=r55",
			"--r55\r\nContent-Disposition: form-data; name=\"content\"\r\n", nil, http.StatusBadRequest, "解析表单失败"},
		{"invalid urlencoding", http.MethodPost, upload, "", "content=%zz", nil, http.StatusBadRequest, "解析表单失败"},
		{"unsupported content type", http.MethodPost, upload, "text/plain", "#EXTM3U\n", nil,
			http.StatusBadRequest, "请选择文件或粘贴直播源文本"},
		{"file part without bytes", http.MethodPost, upload, "", "", func() (string, *bytes.Buffer) {
			f := newR55srcForm()
			f.file("file", "empty.m3u", nil)
			return f.finish()
		}, http.StatusBadRequest, "请选择文件或粘贴直播源文本"},
		{"desktop rejects the import", http.MethodPost, upload, "", playlist, nil,
			http.StatusUnprocessableEntity, "导入失败：不支持的播放列表"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			contentType, body := urlencoded, io.Reader(strings.NewReader(tt.body))
			if tt.contentType != "" {
				contentType = tt.contentType
			}
			if tt.build != nil {
				builtType, buf := tt.build()
				contentType, body = builtType, buf
			}
			req, err := http.NewRequest(tt.method, base+tt.target, body)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", contentType)
			before := uploads.Load()
			rejected := tt.wantStatus == http.StatusUnprocessableEntity
			fail.Store(rejected)
			reply := r55srcDo(t, r55srcHTTPClient, req)
			fail.Store(false)
			if reply.status != tt.wantStatus || (tt.wantBody != "" && !strings.Contains(reply.body, tt.wantBody)) {
				t.Fatalf("reply = %d %q, want %d containing %q", reply.status, reply.body, tt.wantStatus, tt.wantBody)
			}
			r55srcAssertInert(t, reply, "text/plain; charset=utf-8")
			var wantUploads int32
			if rejected {
				wantUploads = 1
			}
			if got := uploads.Load() - before; got != wantUploads {
				t.Fatalf("%d uploads reached the desktop, want %d", got, wantUploads)
			}
		})
	}
}

// r55srcSetUploadPacing shortens the server deadlines for one test and restores them after.
func r55srcSetUploadPacing(t *testing.T, read, write, idle time.Duration) {
	t.Helper()
	read0, write0, idle0 := lanUploadReadTimeout, lanUploadWriteTimeout, lanUploadIdleTimeout
	lanUploadReadTimeout, lanUploadWriteTimeout, lanUploadIdleTimeout = read, write, idle
	t.Cleanup(func() {
		lanUploadReadTimeout, lanUploadWriteTimeout, lanUploadIdleTimeout = read0, write0, idle0
	})
}

// r55srcSlowReader hands out a request body in small pieces with a pause before
// every piece after the first, like a phone on a weak link.
type r55srcSlowReader struct {
	data   []byte
	gap    time.Duration
	offset int
}

func (r *r55srcSlowReader) Read(p []byte) (int, error) {
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	if r.offset > 0 {
		time.Sleep(r.gap)
	}
	n := copy(p, r.data[r.offset:min(r.offset+64, len(r.data))])
	r.offset += n
	return n, nil
}

func TestRound55SourceLANUploadSurvivesSlowLink(t *testing.T) {
	// Whole-request deadlines far shorter than the transfer, with an idle
	// allowance longer than any pause: the upload can only finish if the read
	// deadline is renewed while the client keeps making progress, and the reply
	// can only be written if the write deadline is renewed after the transfer.
	r55srcSetUploadPacing(t, 200*time.Millisecond, 200*time.Millisecond, 5*time.Second)
	var uploads atomic.Int32
	srv, base := r55srcUploadServer(t, func(title string, raw []byte) error {
		uploads.Add(1)
		return nil
	})
	f := newR55srcForm()
	f.field("token", srv.Token())
	f.field("content", strings.Repeat("#EXTINF:-1,CCTV-1\nhttp://example.com/1.m3u8\n", 16))
	contentType, body := f.finish()
	req, err := http.NewRequest(http.MethodPost, base+"/upload", &r55srcSlowReader{data: body.Bytes(), gap: 150 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	started := time.Now()
	reply := r55srcDo(t, r55srcHTTPClient, req)
	elapsed := time.Since(started)
	if reply.status != http.StatusOK || uploads.Load() != 1 {
		t.Fatalf("slow upload = %d %q after %s, want 200", reply.status, reply.body, elapsed)
	}
	if elapsed < time.Second {
		t.Fatalf("upload finished in %s, too fast to cross a 200 ms whole-request deadline", elapsed)
	}
}

func TestRound55SourceLANUploadDropsStalledClient(t *testing.T) {
	// Only the idle limit is short: a client that stops sending must not hold
	// its request, and whatever it buffered, until the whole-request deadline.
	r55srcSetUploadPacing(t, 10*time.Second, 10*time.Second, 250*time.Millisecond)
	var uploads atomic.Int32
	srv, base := r55srcUploadServer(t, func(title string, raw []byte) error {
		uploads.Add(1)
		return nil
	})
	head := "--r55stall\r\nContent-Disposition: form-data; name=\"content\"\r\n\r\n#EXTM3U\n"
	reply, elapsed := r55srcPartialPost(t, base+"/upload?token="+srv.Token(), "multipart/form-data; boundary=r55stall", head, -1, nil)
	if reply.status != http.StatusBadRequest || uploads.Load() != 0 {
		t.Fatalf("stalled upload = %d %q, want 400 and no upload", reply.status, reply.body)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("stalled upload was answered after %s, want shortly after the 250 ms idle limit", elapsed)
	}
	r55srcAssertInert(t, reply, "text/plain; charset=utf-8")
}

func TestRound55SourceLANUploadCloseStopsInFlightUpload(t *testing.T) {
	var uploads atomic.Int32
	srv, base := r55srcUploadServer(t, func(title string, raw []byte) error {
		uploads.Add(1)
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	head := "--r55close\r\nContent-Disposition: form-data; name=\"content\"\r\n\r\n#EXTM3U\n"
	slowBody := &r55srcSlowReader{
		data: []byte(head + strings.Repeat("#EXTINF:-1,Slow\nhttp://example.com/slow.m3u8\n", 128)),
		gap:  100 * time.Millisecond,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/upload?token="+srv.Token(), slowBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "multipart/form-data; boundary=r55close")
	clientDone := make(chan error, 1)
	go func() {
		resp, err := r55srcHTTPClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		clientDone <- err
	}()
	time.Sleep(150 * time.Millisecond)

	// A stalled request outlives the grace period, so Close force-closes it and
	// reports that the graceful drain did not finish.
	closedAt := time.Now()
	if err := srv.Close(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close during an upload = %v", err)
	}
	if elapsed := time.Since(closedAt); elapsed > 4*time.Second {
		t.Fatalf("Close took %s with an upload in flight", elapsed)
	}
	select {
	case <-clientDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the stalled upload outlived Close")
	}
	if uploads.Load() != 0 {
		t.Fatal("a stalled upload reached the desktop")
	}
	page, err := http.NewRequest(http.MethodGet, "http://"+srv.listener.Addr().String()+"/?token="+srv.Token(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r55srcTry(r55srcHTTPClient, page); err == nil {
		t.Error("the upload server still accepts connections after Close")
	}
	if err := srv.Close(); err != nil {
		t.Errorf("second Close = %v, want nil", err)
	}
	var none *LANUploadServer
	if err := none.Close(); err != nil || none.URL() != "" || none.Token() != "" || none.UploadURL() != "" {
		t.Errorf("a nil server is not inert: %v %q %q %q", err, none.URL(), none.Token(), none.UploadURL())
	}
}

func TestRound55SourceLANUploadPageCannotRenderUploadAsMarkup(t *testing.T) {
	var lastTitle atomic.Value
	srv, base := r55srcUploadServer(t, func(title string, raw []byte) error {
		lastTitle.Store(title)
		return nil
	})
	token := srv.Token()
	getPage := func(tok string) r55srcReply {
		req, err := http.NewRequest(http.MethodGet, base+"/?token="+tok, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r55srcDo(t, r55srcHTTPClient, req)
	}
	denied := getPage(strings.ToUpper(token))
	if denied.status != http.StatusForbidden || strings.Contains(denied.body, token) {
		t.Fatalf("page request with a wrong token = %d %q", denied.status, denied.body)
	}
	r55srcAssertInert(t, denied, "text/plain; charset=utf-8")

	page := getPage(token)
	if page.status != http.StatusOK || page.body != strings.ReplaceAll(lanUploadHTML, "__UPLOAD_TOKEN__", token) {
		t.Fatalf("page = %d, %d bytes", page.status, len(page.body))
	}
	r55srcAssertInert(t, page, "text/html; charset=utf-8")
	if hooks := r55srcMarkupHooks.FindAllString(page.body, -1); len(hooks) != 0 {
		t.Errorf("upload page can interpret text as markup: %v", hooks)
	}
	if !strings.Contains(page.body, "msg.textContent = txt") || strings.Count(page.body, token) != 1 {
		t.Error("upload page does not show replies as text, or embeds the token more than once")
	}

	// A title made of markup is echoed verbatim, in a reply a browser cannot render.
	f := newR55srcForm()
	f.field("token", token)
	f.field("title", "<img src=x onerror=alert(1)>\n<script>alert(2)</script>")
	f.field("content", "#EXTM3U\n")
	contentType, body := f.finish()
	reply := r55srcSend(t, nil, base+"/upload", body, contentType, nil)
	const stored = "<img src=x onerror=alert(1)> <script>alert(2)</script>"
	if reply.status != http.StatusOK || !strings.Contains(reply.body, "已上传至桌面端，请在桌面端确认导入："+stored) ||
		lastTitle.Load() != stored {
		t.Fatalf("reply = %d %q, stored title %v", reply.status, reply.body, lastTitle.Load())
	}
	r55srcAssertInert(t, reply, "text/plain; charset=utf-8")
}

func TestRound55SourceSanitizesUploadTitle(t *testing.T) {
	nul, del := string(rune(0)), string(rune(0x7F))
	replacement := string(rune(0xFFFD))
	tests := []struct{ in, want string }{
		{"", ""},
		{"  家庭 源\r\n", "家庭 源"},
		{"a\tb", "a b"},
		{"a" + nul + "b" + del + "c", "abc"},
		{"a" + string(rune(0x2028)) + "b" + string(rune(0x2029)) + "c", "abc"},
		{"a" + string(rune(0x202E)) + "b" + string(rune(0xAD)) + "c", "abc"},
		{"a" + string(rune(0x200B)) + "b", "ab"},
		{"x" + string([]byte{0xFF, 0xFE}) + " y", "x" + replacement + " y"},
		{"📺 家庭 📡", "📺 家庭 📡"},
		{"CCTV-5+ 体育", "CCTV-5+ 体育"},
		{"</title><script>alert(1)</script>", "</title><script>alert(1)</script>"},
		{string(rune(0x202E)) + nul + "\n", ""},
	}
	for _, tt := range tests {
		if got := sanitizeLANUploadTitle(tt.in); got != tt.want {
			t.Errorf("sanitizeLANUploadTitle(%q) = %q, want %q", tt.in, got, tt.want)
		}
		if got := sanitizeLANUploadTitle(tt.want); got != tt.want {
			t.Errorf("sanitizeLANUploadTitle is not idempotent for %q: got %q", tt.want, got)
		}
	}

	var lastTitle atomic.Value
	srv, base := r55srcUploadServer(t, func(title string, raw []byte) error {
		lastTitle.Store(title)
		return nil
	})
	token := srv.Token()
	// send uploads content under a title, or as a file called name when titled is false.
	send := func(name, content string, titled bool) r55srcReply {
		f := newR55srcForm()
		f.field("token", token)
		if titled {
			f.field("title", name)
			f.field("content", content)
		} else {
			f.file("file", name, []byte(content))
		}
		contentType, body := f.finish()
		return r55srcSend(t, nil, base+"/upload", body, contentType, nil)
	}
	storedTitle := func() string { return lastTitle.Load().(string) }
	const content = "#EXTM3U\n"

	hostile := "家庭\n\n导入完成？" + nul + "<script>alert(1)</script>" + string(rune(0x202E))
	if reply := send(hostile, content, true); reply.status != http.StatusOK ||
		storedTitle() != "家庭  导入完成？<script>alert(1)</script>" {
		t.Fatalf("reply = %d %q, stored title %q", reply.status, reply.body, storedTitle())
	}
	if reply := send(nul+string(rune(0x202E))+"\n", content, true); reply.status != http.StatusOK ||
		storedTitle() != "局域网上传配置" {
		t.Fatalf("a title without visible text was stored as %q (%d %q)", storedTitle(), reply.status, reply.body)
	}
	if reply := send("", content, true); reply.status != http.StatusOK || storedTitle() != "局域网上传配置" {
		t.Fatalf("an empty title was stored as %q (%d %q)", storedTitle(), reply.status, reply.body)
	}
	// The title may be 4096 bytes; one byte more is refused in both encodings.
	if reply := send(strings.Repeat("标", 1366), content, true); reply.status != http.StatusBadRequest ||
		!strings.Contains(reply.body, "标题长度超出限制") {
		t.Fatalf("oversized multipart title = %d %q, want 400", reply.status, reply.body)
	}
	if reply := send(strings.Repeat("a", 4096), content, true); reply.status != http.StatusOK {
		t.Fatalf("4096-byte title = %d %q, want 200", reply.status, reply.body)
	}
	form := url.Values{"title": {strings.Repeat("标", 1366)}, "content": {content}}
	if reply := r55srcSend(t, nil, base+"/upload?token="+token, strings.NewReader(form.Encode()),
		"application/x-www-form-urlencoded", nil); reply.status != http.StatusBadRequest ||
		!strings.Contains(reply.body, "标题长度超出限制") {
		t.Fatalf("oversized urlencoded title = %d %q, want 400", reply.status, reply.body)
	}
	// Without a title the file name is used, reduced to its base name.
	if reply := send("../../etc/passwd/../我的 台.m3u8", content, false); reply.status != http.StatusOK ||
		storedTitle() != "我的 台" {
		t.Fatalf("file name title = %q, want %q (%d %q)", storedTitle(), "我的 台", reply.status, reply.body)
	}
}

// r55src:end
