package subtitle

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

// Measure recognition-to-original delivery with a 5 ms translation provider.
func BenchmarkOriginalDelivery(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(5 * time.Millisecond)
		fmt.Fprint(w, `{"choices":[{"message":{"content":"translated"}}]}`)
	}))
	defer srv.Close()
	for _, async := range []bool{false, true} {
		name := "synchronous"
		if async {
			name = "queued"
		}
		b.Run(name, func(b *testing.B) {
			translator := NewTranslator(TranslatorConfig{Provider: ProviderLLM, LLMBaseURL: srv.URL, LLMModel: "test"})
			finished := make(chan struct{}, 1)
			var originalLatency time.Duration
			var submitted time.Time
			s := NewLiveASRSession(LiveASRConfig{Translator: translator}, func(line LiveSubtitleLine) {
				if !async || line.Translated == "" {
					originalLatency += time.Since(submitted)
				}
				if line.Translated != "" {
					finished <- struct{}{}
				}
			})
			var jobs chan captionTranslation
			if async {
				jobs = make(chan captionTranslation, 8)
				go s.translateCaptions(b.Context(), jobs)
				defer close(jobs)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				line := LiveSubtitleLine{Original: strconv.Itoa(i), Final: true}
				submitted = time.Now()
				if err := s.feedCaption(b.Context(), line, jobs); err != nil {
					b.Fatal(err)
				}
				<-finished
			}
			b.ReportMetric(float64(originalLatency.Nanoseconds())/float64(b.N), "ns/original")
		})
	}
}

func TestStalledTranslationLeavesOriginalsFlowing(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		fmt.Fprint(w, `{"choices":[{"message":{"content":"translated"}}]}`)
	}))
	defer srv.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	lines := make(chan LiveSubtitleLine, 20)
	s := NewLiveASRSession(LiveASRConfig{Translator: NewTranslator(TranslatorConfig{Provider: ProviderLLM, LLMBaseURL: srv.URL, LLMModel: "test"})}, func(line LiveSubtitleLine) { lines <- line })
	jobs := make(chan captionTranslation, 1)
	done := make(chan struct{})
	go func() { defer close(done); s.translateCaptions(t.Context(), jobs) }()
	for i := range 8 {
		if err := s.feedCaption(t.Context(), LiveSubtitleLine{Original: strconv.Itoa(i), Final: true}, jobs); err != nil {
			t.Fatal(err)
		}
		line := <-lines
		if line.ID != uint64(i+1) || line.Translated != "" {
			t.Fatalf("unexpected original %+v", line)
		}
		if i == 0 {
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("translator did not start")
			}
		}
	}
	close(jobs)
	unblock()
	<-done
	for id := range 2 {
		line := <-lines
		if line.ID != uint64(id+1) || line.Translated != "translated" {
			t.Fatalf("update %+v", line)
		}
	}
	if len(lines) != 0 {
		t.Fatal("unbounded translation backlog")
	}
}
