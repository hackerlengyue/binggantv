package player

import (
	"bytes"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func buildSyntheticFLV(tags ...struct {
	tagType byte
	payload []byte
}) []byte {
	var b bytes.Buffer
	// FLV header: "FLV", version 1, flags=0x05 (audio+video), DataOffset=9
	b.Write([]byte{'F', 'L', 'V', 0x01, 0x05, 0x00, 0x00, 0x00, 0x09})
	prevSize := uint32(0)
	for _, tag := range tags {
		var sz [4]byte
		binary.BigEndian.PutUint32(sz[:], prevSize)
		b.Write(sz[:])
		n := len(tag.payload)
		b.Write([]byte{
			tag.tagType,
			byte(n >> 16), byte(n >> 8), byte(n),
			0, 0, 0, 0, // timestamp + extended
			0, 0, 0, // streamID
		})
		b.Write(tag.payload)
		prevSize = uint32(11 + n)
	}
	return b.Bytes()
}

func TestRound62ProbeFLVMediaFastPath(t *testing.T) {
	t.Run("H.264 High + AAC", func(t *testing.T) {
		raw := buildSyntheticFLV(
			struct {
				tagType byte
				payload []byte
			}{tagType: 18, payload: []byte("onMetaData-placeholder")},
			struct {
				tagType byte
				payload []byte
			}{tagType: 9, payload: []byte{0x17, 0x00, 0x00, 0x00, 0x00, 0x01, 100, 0x00, 0x29}}, // keyframe + AVC + seq header + High profile (100)
			struct {
				tagType byte
				payload []byte
			}{tagType: 8, payload: []byte{0xAF, 0x00, 0x12, 0x10}}, // AAC
		)
		p := mediaPrefix{data: raw[:16], rest: bytes.NewReader(raw[16:])}
		got := probeFLVMedia(&p)
		if !got.recognized || !got.hasVideo || !got.hasAudio || got.videoCodec != "h264" || got.audioCodec != "aac" || !got.h264EightBit || got.transcodeVideo {
			t.Fatalf("probeFLVMedia(H264+AAC) = %+v", got)
		}
	})

	t.Run("Enhanced FLV HEVC", func(t *testing.T) {
		raw := buildSyntheticFLV(
			struct {
				tagType byte
				payload []byte
			}{tagType: 9, payload: []byte{0x90, 'h', 'v', 'c', '1', 0x01}},
			struct {
				tagType byte
				payload []byte
			}{tagType: 8, payload: []byte{0xAF, 0x00}},
		)
		p := mediaPrefix{data: raw, rest: bytes.NewReader(nil)}
		got := probeFLVMedia(&p)
		if !got.recognized || got.videoCodec != "hevc" || got.audioCodec != "aac" || got.transcodeVideo {
			t.Fatalf("probeFLVMedia(Enhanced HEVC) = %+v", got)
		}
	})

	t.Run("Legacy VP6 triggers transcode", func(t *testing.T) {
		raw := buildSyntheticFLV(
			struct {
				tagType byte
				payload []byte
			}{tagType: 9, payload: []byte{0x14, 0x00}}, // codecID=4 (VP6)
		)
		p := mediaPrefix{data: raw, rest: bytes.NewReader(nil)}
		got := probeFLVMedia(&p)
		if !got.recognized || !got.transcodeVideo || got.videoCodec != "" {
			t.Fatalf("probeFLVMedia(VP6) = %+v", got)
		}
	})
}

func TestRound62FFmpegLiveHLSAtomicTempFileAndReconnect(t *testing.T) {
	liveFLV := StreamOptions{
		URL:            "https://example.test/live/room.flv",
		SecondOpen:     true,
		CopyVideoCodec: "h264",
		CopyAudioAAC:   true,
	}
	args := BuildFFmpegHLSArgs(liveFLV, "http://127.0.0.1:9999/proxy/id/stream.flv?t=tok", "seg_%05d.ts", "index.m3u8", true)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-reconnect 1",
		"-reconnect_streamed 1",
		"-reconnect_on_network_error 1",
		"-reconnect_delay_max 2",
		"-reconnect_at_eof 1",
		"-c:a copy",
		"-hls_delete_threshold 4",
		"-hls_flags delete_segments+independent_segments+temp_file",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("live FLV args missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "append_list") {
		t.Fatalf("live FLV args must not contain append_list:\n%s", joined)
	}

	// Playlist live input must NOT set -reconnect_at_eof (HLS demuxer reloads playlists itself).
	liveHLS := liveFLV
	liveHLS.URL = "https://example.test/live/index.m3u8"
	liveHLS.probedPlaylist = true
	hlsArgs := BuildFFmpegHLSArgs(liveHLS, liveHLS.URL, "seg_%05d.ts", "index.m3u8", false)
	if slices.Contains(hlsArgs, "-reconnect_at_eof") {
		t.Fatalf("HLS playlist args must not set -reconnect_at_eof: %v", hlsArgs)
	}
	if !slices.Contains(hlsArgs, "-reconnect") {
		t.Fatalf("HLS playlist args should still enable -reconnect: %v", hlsArgs)
	}

	// Finite VOD must NOT set -reconnect_at_eof and must use temp_file on EVENT playlists.
	vod := StreamOptions{
		URL:      "https://example.test/movie.mp4",
		IsFinite: true,
	}
	vodArgs := BuildFFmpegHLSArgs(vod, vod.URL, "seg_%05d.ts", "index.m3u8", false)
	if slices.Contains(vodArgs, "-reconnect_at_eof") || slices.Contains(vodArgs, "-reconnect") {
		t.Fatalf("finite VOD args must not set live reconnect flags: %v", vodArgs)
	}
	if !strings.Contains(strings.Join(vodArgs, " "), "-hls_flags independent_segments+temp_file") {
		t.Fatalf("finite VOD args missing temp_file: %v", vodArgs)
	}
}

func TestRound62HandleLocalHLSEmptyManifestFallback(t *testing.T) {
	dir := t.TempDir()
	playlistPath := filepath.Join(dir, "index.m3u8")
	valid := "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg_00000.ts\n"
	if err := os.WriteFile(playlistPath, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	relay := NewRelayServer(false)
	defer relay.Close()
	sess := &Session{ID: "s1", tempDir: dir}
	relay.mu.Lock()
	relay.sessions[sess.ID] = sess
	relay.mu.Unlock()

	// First fetch caches the valid playlist.
	rec1 := httptest.NewRecorder()
	relay.handleLocalHLS(rec1, httptest.NewRequest(http.MethodGet, "/hls/s1/index.m3u8", nil))
	if rec1.Code != http.StatusOK || !strings.Contains(rec1.Body.String(), "seg_00000.ts") {
		t.Fatalf("first fetch = %d %q", rec1.Code, rec1.Body.String())
	}

	// Simulate an empty/truncated index.m3u8 on disk: handleLocalHLS must fall
	// back to the cached valid playlist instead of serving an empty 200 OK.
	if err := os.WriteFile(playlistPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rec2 := httptest.NewRecorder()
	relay.handleLocalHLS(rec2, httptest.NewRequest(http.MethodGet, "/hls/s1/index.m3u8", nil))
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "seg_00000.ts") {
		t.Fatalf("truncated fallback fetch = %d %q; want cached valid playlist", rec2.Code, rec2.Body.String())
	}
}

func TestRound62ParseStreamMetricsSkipsFLVTextPseudoSubtitle(t *testing.T) {
	raw := []byte(`{"streams":[
		{"index":0,"codec_type":"subtitle","codec_name":"text"},
		{"index":1,"codec_type":"subtitle","codec_name":"mov_text","tags":{"language":"eng"}},
		{"index":2,"codec_type":"video","codec_name":"h264","width":1280,"height":720}
	]}`)
	m := parseStreamMetrics(raw)
	if len(m.SubtitleTracks) != 1 || m.SubtitleTracks[0].Codec != "mov_text" {
		t.Fatalf("SubtitleTracks = %+v, want only real mov_text track", m.SubtitleTracks)
	}
}
