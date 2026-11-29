package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http/httpguts"

	"kankan/internal/model"
)

// r58PlaylistTokens extracts the opaque /p/<token><ext> targets from a rewritten playlist.
func r58PlaylistTokens(playlist string) []string {
	var tokens []string
	for _, line := range strings.Split(playlist, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "/p/") {
			continue
		}
		leaf := strings.TrimPrefix(line, "/p/")
		if dot := strings.IndexByte(leaf, '.'); dot > 0 {
			leaf = leaf[:dot]
		}
		tokens = append(tokens, leaf)
	}
	return tokens
}

func r58Manifest(segments int) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n")
	for i := 0; i < segments; i++ {
		fmt.Fprintf(&b, "#EXTINF:4.0,\nseg-%05d.ts\n", i)
	}
	return b.String()
}

// Item 1: a 206 Partial Content response must never replace the stored playlist.
func TestRound58FetchRemoteRejectsPartialContent(t *testing.T) {
	full := "#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://example.com/1.m3u8\n#EXTINF:-1,CCTV-2\nhttp://example.com/2.m3u8\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/full.m3u":
			_, _ = io.WriteString(w, full)
		case "/partial.m3u":
			w.Header().Set("Content-Range", "bytes 0-40/4096")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, full[:40])
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &model.Config{Type: model.ConfigTypeRemote, RemoteURL: srv.URL + "/full.m3u"}
	if err := RefreshConfig(context.Background(), srv.Client(), cfg, nil); err != nil {
		t.Fatalf("baseline refresh: %v", err)
	}
	if len(cfg.Channels) != 2 {
		t.Fatalf("baseline channels = %d, want 2", len(cfg.Channels))
	}

	cfg.RemoteURL = srv.URL + "/partial.m3u"
	err := RefreshConfig(context.Background(), srv.Client(), cfg, nil)
	if err == nil {
		t.Fatal("206 Partial Content refresh succeeded, want an HTTP status error")
	}
	var srcErr *model.SourceError
	if !errors.As(err, &srcErr) || srcErr.Kind != model.ErrKindHTTPStatus || srcErr.StatusCode != http.StatusPartialContent {
		t.Fatalf("error = %v (%+v), want kind=%s status=206", err, srcErr, model.ErrKindHTTPStatus)
	}
	if len(cfg.Channels) != 2 || cfg.Channels[0].Name() != "CCTV-1" {
		t.Fatalf("partial response replaced the stored playlist: %+v", cfg.Channels)
	}
	if _, directErr := FetchRemote(context.Background(), srv.Client(), srv.URL+"/partial.m3u", nil); directErr == nil {
		t.Fatal("FetchRemote accepted a 206 partial playlist")
	}
}

// Item 2: every segment a manifest hands to the player stays resolvable, and a manifest that
// cannot fit the registry fails as a whole instead of publishing already-evicted URLs.
func TestRound58HLSBatchKeepsManifestSegmentsResolvable(t *testing.T) {
	var targets HLSProxyTargets
	rootURL := "https://cdn.example.test/vod/master.m3u8"
	root := targets.RegisterRoot(rootURL, HLSVariables{})
	base, err := url.Parse("https://cdn.example.test/vod/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	register := func(batch *HLSProxyBatch) func(absURL, ext string, vars HLSVariables) (string, error) {
		return func(absURL, ext string, vars HLSVariables) (string, error) {
			token, rErr := batch.Register(absURL, vars)
			if rErr != nil {
				return "", rErr
			}
			return "/p/" + token + ext, nil
		}
	}

	const keep = 300
	batch := targets.NewBatch()
	rewritten, err := RewriteProxyHLSPlaylistWithVariablesBoundedErr(r58Manifest(keep), base, HLSVariables{}, MaxExpandedHLSPlaylistBytes, register(batch))
	if err != nil {
		t.Fatalf("in-budget manifest rewrite: %v", err)
	}
	if err := batch.Commit(); err != nil {
		t.Fatalf("in-budget manifest commit: %v", err)
	}
	tokens := r58PlaylistTokens(rewritten)
	if len(tokens) != keep {
		t.Fatalf("rewritten manifest has %d targets, want %d", len(tokens), keep)
	}
	for i, token := range tokens {
		target, _, ok := targets.Lookup(token)
		if !ok {
			t.Fatalf("segment %d of a %d-segment manifest was evicted before playback", i, keep)
		}
		if want := fmt.Sprintf("seg-%05d.ts", i); !strings.HasSuffix(target, want) {
			t.Fatalf("segment %d resolves to %q, want suffix %q", i, target, want)
		}
	}
	if target, _, ok := targets.Lookup(root); !ok || target != rootURL {
		t.Fatalf("root target after commit = %q, %t", target, ok)
	}

	// A 4,096-segment VOD manifest cannot coexist with the pinned root (4,096 entry cap).
	targets.mu.Lock()
	beforeTargets := len(targets.targets)
	targets.mu.Unlock()
	bigBatch := targets.NewBatch()
	_, err = RewriteProxyHLSPlaylistWithVariablesBoundedErr(r58Manifest(maxHLSProxyTargets), base, HLSVariables{}, MaxExpandedHLSPlaylistBytes, register(bigBatch))
	if !errors.Is(err, ErrHLSProxyBudgetExceeded) {
		t.Fatalf("oversized manifest error = %v, want ErrHLSProxyBudgetExceeded", err)
	}
	bigBatch.Abort()
	targets.mu.Lock()
	afterTargets := len(targets.targets)
	targets.mu.Unlock()
	if afterTargets != beforeTargets {
		t.Fatalf("aborted batch published %d targets", afterTargets-beforeTargets)
	}
	if _, _, ok := targets.Lookup(tokens[0]); !ok {
		t.Fatal("oversized manifest evicted the previous manifest's first segment")
	}
	if _, _, ok := targets.Lookup(root); !ok {
		t.Fatal("oversized manifest evicted the pinned root")
	}

	// Two manifests that staged the same target before either committed must both keep a
	// resolvable capability: a playlist already rewritten with its own token is never dead.
	const shared = "https://cdn.example.test/shared/seg.ts"
	first := targets.NewBatch()
	firstToken, err := first.Register(shared, HLSVariables{})
	if err != nil {
		t.Fatalf("first batch register: %v", err)
	}
	second := targets.NewBatch()
	secondToken, err := second.Register(shared, HLSVariables{})
	if err != nil {
		t.Fatalf("second batch register: %v", err)
	}
	if firstToken == secondToken {
		t.Fatal("concurrent batches reused a staged token before either committed")
	}
	if err := first.Commit(); err != nil {
		t.Fatalf("first commit: %v", err)
	}
	if err := second.Commit(); err != nil {
		t.Fatalf("second commit: %v", err)
	}
	for _, token := range []string{firstToken, secondToken} {
		if got, _, ok := targets.Lookup(token); !ok || got != shared {
			t.Fatalf("capability %q = %q, %t after concurrent commits", token, got, ok)
		}
	}
}

func TestRound58HLSProxyRejectsOversizedManifestAtomically(t *testing.T) {
	manifest := r58Manifest(maxHLSProxyTargets)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/vod/index.m3u8" {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, manifest)
			return
		}
		_, _ = io.WriteString(w, "SEGMENT")
	}))
	defer srv.Close()

	localURL, stop, err := StartSameOriginHTTPProxyWithOptions(context.Background(), srv.URL+"/vod/index.m3u8", SameOriginProxyOptions{DisableSystemProxy: true})
	if err != nil {
		t.Fatalf("StartSameOriginHTTPProxyWithOptions: %v", err)
	}
	defer stop()

	resp, err := http.Get(localURL)
	if err != nil {
		t.Fatalf("GET manifest: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("oversized manifest status = %d (%s), want 502", resp.StatusCode, strings.TrimSpace(string(body)))
	}
}

// Item 3: direct_source is only used when it is a supported stream URL.
func TestRound58XtreamDirectSourceValidation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/player_api.php" {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Query().Get("action") {
		case "":
			_, _ = io.WriteString(w, `{"user_info":{"auth":1,"status":"Active"}}`)
		case "get_live_categories":
			_, _ = io.WriteString(w, `[{"category_id":"1","category_name":"News"}]`)
		default:
			_, _ = io.WriteString(w, `[
				{"stream_id":11,"name":"InvalidDirect","category_id":"1","direct_source":"N/A"},
				{"stream_id":12,"name":"Direct","category_id":"1","direct_source":"http://direct.example/12.m3u8"},
				{"stream_id":[],"name":"Skipped","category_id":"1","direct_source":"N/A"},
				{"stream_id":"13","name":"UnsupportedDirect","category_id":"1","direct_source":"ftp://media.example/13"}]`)
		}
	}))
	defer srv.Close()

	x := &XtreamClient{ServerURL: srv.URL, Username: "demo", Password: "pw", Client: srv.Client()}
	res, err := x.FetchLive(context.Background())
	if err != nil {
		t.Fatalf("FetchLive: %v", err)
	}
	base := strings.TrimSuffix(srv.URL, "/")
	wantURLs := []string{
		base + "/live/demo/pw/11.ts",
		"http://direct.example/12.m3u8",
		base + "/live/demo/pw/13.ts",
	}
	wantNames := []string{"InvalidDirect", "Direct", "UnsupportedDirect"}
	if len(res.Channels) != len(wantURLs) {
		t.Fatalf("channels = %+v, want %d", res.Channels, len(wantURLs))
	}
	for i, ch := range res.Channels {
		if ch.URL() != wantURLs[i] || ch.Name() != wantNames[i] {
			t.Errorf("channel %d = %q (%q), want %q (%q)", i, ch.URL(), ch.Name(), wantURLs[i], wantNames[i])
		}
		if !isPlayableMergeRoute(ch) {
			t.Errorf("channel %d is not playable: %v", i, ch)
		}
	}
}

// Item 4: split Fusion routes (empty primary URL) survive as both primary and alternate.
func TestRound58MergePreservesSplitFusionRoutes(t *testing.T) {
	fusionA := model.Channel{
		model.KeyName:        "CCTV-1",
		model.KeyIsFusion:    "1",
		model.KeyFusionVideo: "http://cdn.example/video.m3u8",
		model.KeyFusionAudio: "http://cdn.example/audio-cn.m3u8",
	}
	fusionB := model.Channel{
		model.KeyName:        "CCTV-1",
		model.KeyIsFusion:    "1",
		model.KeyFusionVideo: "http://cdn.example/video.m3u8",
		model.KeyFusionAudio: "http://cdn.example/audio-en.m3u8",
	}
	audioOnly := model.Channel{model.KeyName: "AudioOnly", model.KeyFusionAudio: "http://cdn.example/audio.m3u8"}
	unsupported := model.Channel{model.KeyName: "Unsupported", model.KeyURL: "N/A"}
	src := &model.Config{ID: "fusion", Type: model.ConfigTypeLocal, Channels: []model.Channel{fusionA, fusionB, audioOnly, unsupported}}

	res, err := BuildMergeResult([]*model.Config{src})
	if err != nil {
		t.Fatalf("BuildMergeResult: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("merged channels = %d (%+v), want only the split fusion channel", len(res.Channels), res.Channels)
	}
	primary := res.Channels[0]
	if primary.URL() != "" || primary[model.KeyFusionAudio] != "http://cdn.example/audio-cn.m3u8" {
		t.Fatalf("primary split fusion route = %v", primary)
	}
	if !isPlayableMergeRoute(primary) {
		t.Fatal("split fusion primary is not considered playable")
	}
	subs := primary.SubChannels()
	if len(subs) != 1 || subs[0][model.KeyFusionAudio] != "http://cdn.example/audio-en.m3u8" {
		t.Fatalf("alternate split fusion routes = %+v", subs)
	}
	if !isPlayableMergeRoute(subs[0]) {
		t.Fatal("split fusion alternate is not considered playable")
	}
}

// Item 5: queued Stalker work aborts on context cancellation instead of waiting out the
// stalled in-flight handshake.
func TestRound58StalkerQueuedOperationHonorsContext(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce, releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startedOnce.Do(func() { close(started) })
		<-release
		_, _ = io.WriteString(w, `{"js":{"token":"r58-token"}}`)
	}))
	defer srv.Close()
	defer releaseAll()

	sc := &StalkerClient{PortalURL: srv.URL + "/portal.php", MAC: "00:1A:79:00:00:09", Client: srv.Client()}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = sc.FetchLive(context.Background())
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("FetchLive never reached the portal")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	begin := time.Now()
	_, err := sc.CreateLink(ctx, "ffmpeg http://portal.example/ch/1")
	elapsed := time.Since(begin)
	if err == nil {
		t.Fatal("queued CreateLink succeeded against a stalled portal")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued CreateLink error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("queued CreateLink blocked for %v instead of aborting on ctx.Done", elapsed)
	}

	releaseAll()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("FetchLive did not finish after the portal was released")
	}
}

// Item 6: concrete binds advertise their own address and concurrent uploads are bounded.
func TestRound58LANUploadBindsConcreteAddressAndBoundsConcurrency(t *testing.T) {
	ipv6, err := StartLANUploadServer("[::1]:0", nil)
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	defer ipv6.Close()
	if !strings.HasPrefix(ipv6.URL(), "http://[::1]:") || ipv6.Token() == "" ||
		!strings.HasSuffix(ipv6.URL(), "/?token="+ipv6.Token()) {
		t.Fatalf("IPv6 bind advertised %q, want http://[::1]:<port>/?token=...", ipv6.URL())
	}
	parsed, err := url.Parse(ipv6.URL())
	if err != nil || parsed.Hostname() != "::1" || parsed.Port() == "" {
		t.Fatalf("IPv6 bind URL does not parse as loopback: %q (%v)", ipv6.URL(), err)
	}

	loopback, err := StartLANUploadServer("127.0.0.1:0", func(string, []byte) error { return nil })
	if err != nil {
		t.Fatalf("StartLANUploadServer(127.0.0.1): %v", err)
	}
	defer loopback.Close()
	if !strings.HasPrefix(loopback.URL(), "http://127.0.0.1:") {
		t.Fatalf("loopback bind advertised %q", loopback.URL())
	}

	// Hold every upload slot by blocking inside the upload callback.
	blockUpload := make(chan struct{})
	var inFlight atomic.Int32
	var uploads sync.WaitGroup
	blocking, err := StartLANUploadServer("127.0.0.1:0", func(string, []byte) error {
		inFlight.Add(1)
		<-blockUpload
		return nil
	})
	if err != nil {
		t.Fatalf("StartLANUploadServer(blocking): %v", err)
	}
	defer blocking.Close()
	defer func() {
		close(blockUpload)
		uploads.Wait()
	}()

	for i := 0; i < maxConcurrentLANUploads; i++ {
		uploads.Add(1)
		go func() {
			defer uploads.Done()
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			_ = mw.WriteField("token", blocking.Token())
			_ = mw.WriteField("content", "#EXTM3U\n")
			_ = mw.Close()
			req, rErr := http.NewRequest(http.MethodPost, blocking.UploadURL(), &body)
			if rErr != nil {
				return
			}
			req.Header.Set("Content-Type", mw.FormDataContentType())
			resp, dErr := http.DefaultClient.Do(req)
			if dErr == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}()
	}
	waitDeadline := time.Now().Add(10 * time.Second)
	for inFlight.Load() < int32(maxConcurrentLANUploads) {
		if time.Now().After(waitDeadline) {
			t.Fatalf("only %d uploads reached the importer", inFlight.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}

	// A third concurrent upload is refused instead of buffering another playlist.
	var probe bytes.Buffer
	probeWriter := multipart.NewWriter(&probe)
	_ = probeWriter.WriteField("token", blocking.Token())
	_ = probeWriter.WriteField("content", "#EXTM3U\n")
	_ = probeWriter.Close()
	probeReq, rErr := http.NewRequest(http.MethodPost, blocking.UploadURL(), &probe)
	if rErr != nil {
		t.Fatal(rErr)
	}
	probeReq.Header.Set("Content-Type", probeWriter.FormDataContentType())
	probeClient := &http.Client{Timeout: 5 * time.Second}
	probeResp, dErr := probeClient.Do(probeReq)
	if dErr != nil {
		t.Fatalf("probe upload: %v", dErr)
	}
	_, _ = io.Copy(io.Discard, probeResp.Body)
	_ = probeResp.Body.Close()
	if probeResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("saturated upload status = %d, want 503", probeResp.StatusCode)
	}
}

// Item 7: the proxy cookie jar strips header-splitting bytes, enforces its caps, purges
// expired cookies, and clamps Max-Age before converting it to a duration.
func TestRound58OriginScopedProxyJarHardening(t *testing.T) {
	origin, err := url.Parse("https://cdn.example.test/vod/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	orig := CanonicalOrigin(origin.String())
	jar := newOriginScopedProxyJar()

	jar.SetCookies(origin, []*http.Cookie{
		{Name: "sid", Value: "ok\r\nX-Injected: 1\x00", Path: "/"},
		{Name: "bad\r\nname", Value: "v", Path: "/"},
		{Name: "bad name", Value: "v", Path: "/"},
	})
	cookies := jar.Cookies(origin)
	if len(cookies) != 2 {
		t.Fatalf("jar cookies = %+v, want the sanitized sid pair plus the sanitized name", cookies)
	}
	byName := make(map[string]string, len(cookies))
	for _, ck := range cookies {
		if !httpguts.ValidHeaderFieldName(ck.Name) || strings.ContainsAny(ck.Name+ck.Value, "\r\n\x00") {
			t.Fatalf("stored cookie kept header-splitting bytes: %+v", ck)
		}
		byName[ck.Name] = ck.Value
	}
	if byName["sid"] != "okX-Injected: 1" || byName["badname"] != "v" {
		t.Fatalf("sanitized cookie pairs = %+v", byName)
	}

	// Max-Age = math.MaxInt32 must be clamped, not overflowed into the past.
	jar.SetCookies(origin, []*http.Cookie{{Name: "aged", Value: "1", Path: "/", MaxAge: math.MaxInt32}})
	jar.mu.Lock()
	var aged storedProxyCookie
	for _, sc := range jar.origins[orig] {
		if sc.name == "aged" {
			aged = sc
		}
	}
	jar.mu.Unlock()
	if aged.expiry.IsZero() {
		t.Fatal("clamped Max-Age did not produce an expiry")
	}
	wantExpiry := time.Now().Add(time.Duration(maxProxyCookieMaxAgeSeconds) * time.Second)
	if delta := aged.expiry.Sub(wantExpiry); delta < -time.Minute || delta > time.Minute {
		t.Fatalf("clamped expiry = %v, want about %v", aged.expiry, wantExpiry)
	}
	foundAged := false
	for _, ck := range jar.Cookies(origin) {
		if ck.Name == "aged" {
			foundAged = true
		}
	}
	if !foundAged {
		t.Fatal("far-future cookie was dropped")
	}

	// Per-origin cookie cap.
	flood := make([]*http.Cookie, maxProxyJarCookies+50)
	for i := range flood {
		flood[i] = &http.Cookie{Name: fmt.Sprintf("c%03d", i), Value: "v", Path: "/"}
	}
	jar.SetCookies(origin, flood)
	jar.mu.Lock()
	perOrigin := len(jar.origins[orig])
	jar.mu.Unlock()
	if perOrigin != maxProxyJarCookies {
		t.Fatalf("per-origin cookies = %d, want %d", perOrigin, maxProxyJarCookies)
	}

	// Origin cap.
	for i := 0; i < maxProxyJarOrigins+8; i++ {
		u, uErr := url.Parse(fmt.Sprintf("https://o%d.example.test/live.m3u8", i))
		if uErr != nil {
			t.Fatal(uErr)
		}
		jar.SetCookies(u, []*http.Cookie{{Name: "sid", Value: "x", Path: "/"}})
	}
	jar.mu.Lock()
	origins := len(jar.origins)
	jar.mu.Unlock()
	if origins > maxProxyJarOrigins {
		t.Fatalf("jar tracks %d origins, cap is %d", origins, maxProxyJarOrigins)
	}

	// Expired cookies are purged on read, not merely skipped.
	jar.mu.Lock()
	jar.origins[orig] = append(jar.origins[orig], storedProxyCookie{name: "expired", value: "1", path: "/", expiry: time.Now().Add(-time.Second)})
	jar.mu.Unlock()
	for _, ck := range jar.Cookies(origin) {
		if ck.Name == "expired" {
			t.Fatal("expired cookie was served")
		}
	}
	jar.mu.Lock()
	for _, sc := range jar.origins[orig] {
		if sc.name == "expired" {
			jar.mu.Unlock()
			t.Fatal("expired cookie was not purged from the jar")
		}
	}
	jar.mu.Unlock()
}

// Item 8: provider transport errors never expose usernames, password, or tokens.
func TestRound58ProviderErrorsNeverLeakCredentials(t *testing.T) {
	const secret = "r58-SECRET-PW"
	const bearer = "r58-SECRET-TOKEN"
	closed := "http://127.0.0.1:1" // nothing listens here, so Do fails immediately

	// Direct scrub keeps the chain and drops userinfo plus the query.
	raw := &url.Error{
		Op:  "Get",
		URL: "http://user:" + secret + "@panel.example/player_api.php?username=u&password=" + secret + "&action=x",
		Err: context.DeadlineExceeded,
	}
	scrubbed := scrubURLError(raw)
	if scrubbed == raw {
		t.Fatal("scrubURLError returned the original error")
	}
	text := scrubbed.Error()
	if strings.Contains(text, secret) || strings.Contains(text, "password=") || strings.Contains(text, "user:") {
		t.Fatalf("scrubbed error leaked credentials: %q", text)
	}
	if !strings.Contains(text, "http://panel.example/player_api.php") {
		t.Fatalf("scrubbed error lost its endpoint: %q", text)
	}
	if !errors.Is(scrubbed, context.DeadlineExceeded) {
		t.Fatal("scrubbed error lost the timeout chain")
	}
	var netErr net.Error
	if !errors.As(scrubbed, &netErr) || !netErr.Timeout() {
		t.Fatal("scrubbed error lost its net.Error timeout classification")
	}

	// Xtream: panel_api credentials live in the query string.
	x := &XtreamClient{ServerURL: closed, Username: "r58user", Password: secret, Client: &http.Client{Timeout: 5 * time.Second}}
	_, err := x.FetchLive(context.Background())
	if err == nil {
		t.Fatal("Xtream FetchLive against a closed port succeeded")
	}
	r58AssertNoCredential(t, err, secret, "password=", "username=")

	// Stalker: the session token lives in the query string of every portal request.
	sc := &StalkerClient{PortalURL: closed + "/portal.php", MAC: "00:1A:79:00:00:09", Client: &http.Client{Timeout: 5 * time.Second}}
	_, err = sc.FetchLive(context.Background())
	if err == nil {
		t.Fatal("Stalker FetchLive against a closed port succeeded")
	}
	r58AssertNoCredential(t, err, bearer, "token=")
}

func r58AssertNoCredential(t *testing.T, err error, secret string, fragments ...string) {
	t.Helper()
	texts := []string{err.Error()}
	var srcErr *model.SourceError
	if errors.As(err, &srcErr) && srcErr.Err != nil {
		texts = append(texts, srcErr.Err.Error())
	}
	for _, text := range texts {
		if secret != "" && strings.Contains(text, secret) {
			t.Fatalf("error text exposed a credential: %q", text)
		}
		for _, fragment := range fragments {
			if strings.Contains(text, fragment) {
				t.Fatalf("error text exposed %q: %q", fragment, text)
			}
		}
	}
}

// Item 9: transports are pooled per proxy policy while timeouts stay per client, and the
// live NO_PROXY resolver merges spellings without an os.Environ() snapshot.
func TestRound58HTTPClientTransportPooling(t *testing.T) {
	directA, err := NewHTTPClient(time.Second, ProxyConfig{})
	if err != nil {
		t.Fatal(err)
	}
	directB, err := NewHTTPClient(9*time.Second, ProxyConfig{})
	if err != nil {
		t.Fatal(err)
	}
	trA, trB := BaseHTTPTransport(directA.Transport), BaseHTTPTransport(directB.Transport)
	if trA == nil || trB == nil || trA != trB {
		t.Fatal("clients with the same proxy policy do not share a pooled transport")
	}
	if directA.Transport != directB.Transport {
		t.Fatal("clients with the same proxy policy do not share a pooled retrying transport")
	}
	if directA.Timeout != time.Second || directB.Timeout != 9*time.Second {
		t.Fatalf("per-client timeouts were not preserved: %v / %v", directA.Timeout, directB.Timeout)
	}
	if trA.MaxIdleConnsPerHost != pooledHTTPMaxIdleConnsPerHost {
		t.Fatalf("MaxIdleConnsPerHost = %d, want %d", trA.MaxIdleConnsPerHost, pooledHTTPMaxIdleConnsPerHost)
	}
	if trA.Proxy != nil {
		t.Fatal("direct transport kept a proxy resolver")
	}

	sysClient, err := NewHTTPClient(time.Second, ProxyConfig{UseSystemProxy: true})
	if err != nil {
		t.Fatal(err)
	}
	if sysClient.Transport == directA.Transport {
		t.Fatal("system-proxy client reused the direct transport")
	}

	custom, err := NewHTTPClient(time.Second, ProxyConfig{UseCustomProxy: true, CustomProxyType: "HTTP", CustomProxyAddr: "127.0.0.1:18888"})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, "http://target.example/list.m3u", nil)
	proxyURL, err := BaseHTTPTransport(custom.Transport).Proxy(req)
	if err != nil || proxyURL == nil || proxyURL.String() != "http://127.0.0.1:18888" {
		t.Fatalf("custom proxy resolver = %v, %v", proxyURL, err)
	}

	for i := 0; i < maxPooledHTTPTransports+4; i++ {
		if _, cErr := NewHTTPClient(time.Second, ProxyConfig{UseCustomProxy: true, CustomProxyType: "HTTP", CustomProxyAddr: fmt.Sprintf("127.0.0.1:%d", 19100+i)}); cErr != nil {
			t.Fatal(cErr)
		}
	}
	pooledHTTPTransports.mu.Lock()
	pooled := len(pooledHTTPTransports.entries)
	pooledHTTPTransports.mu.Unlock()
	if pooled > maxPooledHTTPTransports {
		t.Fatalf("transport cache holds %d entries, cap is %d", pooled, maxPooledHTTPTransports)
	}

	env := map[string]string{"NO_PROXY": "upper.example", "No_Proxy": "python.example", "no_proxy": "lower.example, upper.example"}
	rules, found := systemNoProxyEnvGetenv(func(key string) string { return env[key] })
	if !found || rules != "upper.example,lower.example,python.example" {
		t.Fatalf("merged NO_PROXY rules = %q, found=%t", rules, found)
	}
	if _, found := systemNoProxyEnvGetenv(func(string) string { return "" }); found {
		t.Fatal("empty environment reported a NO_PROXY policy")
	}
}
