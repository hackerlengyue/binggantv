package source

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"binggantv/internal/model"
)

func TestLocalImportRejectsSingleHLSManifest(t *testing.T) {
	for name, manifest := range map[string]string{
		"media":  "#EXTM3U\n#EXT-X-TARGETDURATION:5\n#EXTINF:5,\nhttps://cdn.test/seg1.ts\n#EXTINF:5,\nhttps://cdn.test/seg2.ts\n",
		"master": "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1280000\nhttps://cdn.test/low.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2560000\nhttps://cdn.test/high.m3u8\n",
	} {
		t.Run(name, func(t *testing.T) {
			assertInvalid := func(err error) {
				t.Helper()
				var sourceErr *model.SourceError
				if !errors.As(err, &sourceErr) || sourceErr.Kind != model.ErrKindInvalidContent {
					t.Fatalf("manifest import error = %v, want invalid content", err)
				}
			}
			cfg, err := ImportLocalBytes("Upload", []byte(manifest))
			assertInvalid(err)
			if cfg != nil {
				t.Fatalf("manifest upload produced %+v", cfg.Channels)
			}
			cfg = NewBlankConfig("Existing", nil)
			count, err := AddBatchChannels(cfg, manifest)
			assertInvalid(err)
			if count != 0 || len(cfg.Channels) != 0 {
				t.Fatalf("manifest paste added %d channels: %+v", count, cfg.Channels)
			}
			path := filepath.Join(t.TempDir(), "manifest.m3u8")
			if err := os.WriteFile(path, []byte(manifest), 0600); err != nil {
				t.Fatal(err)
			}
			_, err = ImportLocalFile(path, "")
			assertInvalid(err)
		})
	}
	cfg, err := ImportLocalBytes("IPTV", []byte("#EXTM3U\n#EXTINF:-1,News\nhttps://cdn.test/news.m3u8\n#EXTINF:-1,Sports\nhttps://cdn.test/sports.m3u8\n"))
	if err != nil || len(cfg.Channels) != 2 {
		t.Fatalf("IPTV playlist import = %+v, %v", cfg, err)
	}
}
