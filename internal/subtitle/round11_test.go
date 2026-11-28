package subtitle

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
)

func TestRound11FeedCaptionDiscardsStaleInFlightTranslationOnConfigChange(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	oldSrv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		fmt.Fprint(w, `{"result":"旧中文译文"}`)
	})
	newSrv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"result":"新しい日本語"}`)
	})

	cfg := TranslatorConfig{Provider: ProviderMTranServer, MTranServerBaseURL: oldSrv.URL, TargetLang: "zh-Hans"}
	tr := NewTranslator(cfg)

	var mu sync.Mutex
	var got []LiveSubtitleLine
	sess := NewLiveASRSession(LiveASRConfig{Translator: tr}, func(line LiveSubtitleLine) {
		mu.Lock()
		got = append(got, line)
		mu.Unlock()
	})

	done := make(chan error, 1)
	go func() {
		done <- sess.FeedCaption(t.Context(), "Hello world", true)
	}()

	awaitSignal(t, started, "old translation start")
	cfg.MTranServerBaseURL = newSrv.URL
	cfg.TargetLang = "ja"
	tr.UpdateConfig(cfg)
	close(release)

	if err := <-done; err != nil {
		t.Fatalf("FeedCaption: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("expected 1 emitted line, got %+v", got)
	}
	if got[0].Translated != "新しい日本語" {
		t.Fatalf("expected updated language translation, got %q", got[0].Translated)
	}
	if got[0].TranslationGen != tr.ConfigVersion() {
		t.Fatalf("expected TranslationGen=%d, got %d", tr.ConfigVersion(), got[0].TranslationGen)
	}
}
