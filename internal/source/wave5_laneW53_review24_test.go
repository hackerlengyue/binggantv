package source

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func TestReview24SnifferEdgeCases(t *testing.T) {
	t.Run("whole_body_206_malformed_utf16_does_not_cache_playlist", func(t *testing.T) {
		encodeUTF16 := func(s string, le bool) []byte {
			var out []byte
			if le {
				out = append(out, 0xFF, 0xFE)
			} else {
				out = append(out, 0xFE, 0xFF)
			}
			for _, r := range s {
				u := uint16(r)
				if le {
					out = append(out, byte(u), byte(u>>8))
				} else {
					out = append(out, byte(u>>8), byte(u))
				}
			}
			return out
		}
		base := "News,https://example.test/live\n"
		variants := []struct {
			name string
			body []byte
		}{
			{"utf16le_odd_byte", append(encodeUTF16(base, true), 0x41)},
			{"utf16be_odd_byte", append(encodeUTF16(base, false), 0x41)},
			{"utf16le_dangling_high_surrogate", append(encodeUTF16(base, true), 0x00, 0xD8)},
			{"utf16be_dangling_high_surrogate", append(encodeUTF16(base, false), 0xD8, 0x00)},
		}
		for _, tc := range variants {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "audio/L16")
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(tc.body)-1, len(tc.body)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(tc.body)
				}))
				defer srv.Close()

				sniffer := NewPlaylistSniffer(srv.Client())
				out := sniffer.Sniff(t.Context(), srv.URL+"/stream", nil, "")
				if out.Kind != SniffOutcomeSingleStream {
					t.Fatalf("whole-body 206 %s = %+v, want single_stream", tc.name, out)
				}
				direct := ClassifyPrefix("audio/L16", tc.body)
				if direct.Kind != SniffOutcomeSingleStream {
					t.Fatalf("ClassifyPrefix %s = %+v, want single_stream", tc.name, direct)
				}
			})
		}
	})

	t.Run("partial_206_impossible_utf16be_surrogate_pair_not_cached_as_playlist", func(t *testing.T) {
		var body []byte
		body = append(body, 0xFE, 0xFF)
		for _, r := range "News,https://example.test/live\n" {
			u := uint16(r)
			body = append(body, byte(u>>8), byte(u))
		}
		// High surrogate 0xD800 followed by 0x20 (cannot be high byte of low surrogate 0xDC..0xDF).
		body = append(body, 0xD8, 0x00, 0x20)
		total := len(body) + 100

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/L16")
			if r.Header.Get("Range") != "" {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(body)-1, total))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(body)
				return
			}
			full := append(append([]byte(nil), body...), make([]byte, 100)...)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(full)
		}))
		defer srv.Close()

		sniffer := NewPlaylistSniffer(srv.Client())
		out := sniffer.Sniff(t.Context(), srv.URL+"/stream", nil, "")
		if out.Kind != SniffOutcomeSingleStream {
			t.Fatalf("impossible UTF-16BE surrogate pair = %+v, want single_stream", out)
		}
	})

	t.Run("gbk_and_gb18030_trail_byte_digit_prefix_retries_full_get", func(t *testing.T) {
		gbkLine, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("新闻中央电视台卫视综合经济科技纪录教育,https://example.test/视2台/live\n"))
		if err != nil {
			t.Fatalf("encode gbk line: %v", err)
		}
		// Cut after first byte of "台" (suffix ends in CA D3 32 CC).
		gbkCut := len(gbkLine) - len("/live\n") - 1
		if gbkLine[gbkCut-1] != 0xCC {
			t.Fatalf("unexpected cut byte 0x%X in %X", gbkLine[gbkCut-1], gbkLine[:gbkCut])
		}

		gb18030Line, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("新闻中央电视台卫视综合经济科技纪录教育,https://example.test/视2𠀀/live\n"))
		if err != nil {
			t.Fatalf("encode gb18030 line: %v", err)
		}
		// Cut after first byte (0x95) of 4-byte 𠀀.
		gb18030Cut := len(gb18030Line) - len("/live\n") - 3
		if gb18030Line[gb18030Cut-1] != 0x95 {
			t.Fatalf("unexpected cut byte 0x%X in %X", gb18030Line[gb18030Cut-1], gb18030Line[:gb18030Cut])
		}

		for _, tc := range []struct {
			name string
			full []byte
			cut  int
		}{
			{"gbk_trail_digit_lead", gbkLine, gbkCut},
			{"gb18030_trail_digit_lead", gb18030Line, gb18030Cut},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var ranged, fullHits int
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "audio/L16")
					if r.Header.Get("Range") != "" {
						ranged++
						w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", tc.cut-1, len(tc.full)))
						w.WriteHeader(http.StatusPartialContent)
						_, _ = w.Write(tc.full[:tc.cut])
						return
					}
					fullHits++
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(tc.full)
				}))
				defer srv.Close()

				sniffer := NewPlaylistSniffer(srv.Client())
				out := sniffer.Sniff(t.Context(), srv.URL+"/list", nil, "")
				if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
					t.Fatalf("%s = %+v, want cacheable playlist", tc.name, out)
				}
				if ranged != 1 || fullHits != 1 {
					t.Fatalf("%s hits = (ranged=%d, full=%d), want (1, 1)", tc.name, ranged, fullHits)
				}
			})
		}
	})

	t.Run("complete_bodies_reject_trailing_incomplete_utf8_byte_under_raw_media", func(t *testing.T) {
		bomM3U := append([]byte{0xEF, 0xBB, 0xBF}, []byte("#EXTM3U\nhttps://example.test/live\n")...)
		bomM3U = append(bomM3U, 0xC2)
		bomlessUTF8TXT := append([]byte("新闻,https://example.test/live\n"), 0xC2)
		bomlessASCIITXT := append([]byte("News,https://example.test/live\n"), 0xF0, 0x90, 0x8D)

		for _, tc := range []struct {
			name string
			body []byte
		}{
			{"bom_m3u_trailing_c2", bomM3U},
			{"bomless_utf8_txt_trailing_c2", bomlessUTF8TXT},
			{"bomless_ascii_txt_trailing_f0_90_8d", bomlessASCIITXT},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if got := ClassifyPrefix("audio/L16", tc.body); got.Kind != SniffOutcomeSingleStream {
					t.Fatalf("ClassifyPrefix %s = %+v, want single_stream", tc.name, got)
				}
				for _, mode := range []string{"200", "whole206"} {
					t.Run(mode, func(t *testing.T) {
						srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							w.Header().Set("Content-Type", "audio/L16")
							if mode == "whole206" && r.Header.Get("Range") != "" {
								w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(tc.body)-1, len(tc.body)))
								w.WriteHeader(http.StatusPartialContent)
								_, _ = w.Write(tc.body)
								return
							}
							w.WriteHeader(http.StatusOK)
							_, _ = w.Write(tc.body)
						}))
						defer srv.Close()

						sniffer := NewPlaylistSniffer(srv.Client())
						out := sniffer.Sniff(t.Context(), srv.URL+"/stream", nil, "")
						if out.Kind != SniffOutcomeSingleStream {
							t.Fatalf("%s/%s = %+v, want single_stream", tc.name, mode, out)
						}
					})
				}
			})
		}
	})

	t.Run("cr_only_txt_lines_respect_comments", func(t *testing.T) {
		if got := ClassifyPrefix("audio/L16", []byte("# comment\rNews,https://example.test/live\r")); got.Kind != SniffOutcomePlaylist {
			t.Fatalf("CR-only comment then channel = %+v, want playlist", got)
		}
		if got := ClassifyPrefix("audio/L16", []byte("Label\r# Comment,https://example.test/live\r")); got.Kind != SniffOutcomeSingleStream {
			t.Fatalf("CR-only label then commented channel = %+v, want single_stream", got)
		}
	})
}
