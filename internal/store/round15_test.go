package store

import (
	"testing"

	"kankan/internal/model"
)

func TestRound15DeleteUserProxyScrubsFavoritesAndRecentlyPlayed(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("OpenMemory: %v", err)
	}
	defer st.Close()

	proxy, err := st.SaveUserProxy(model.UserProxy{
		Name: "HK",
		Type: "SOCKS5",
		Host: "127.0.0.1",
		Port: "1080",
	})
	if err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}

	ch := model.Channel{
		model.KeyName:          "CCTV-1",
		model.KeyURL:           "http://example.com/1.m3u8",
		model.KeySourceProxyID: proxy.ID,
	}
	ch.SetSubChannels([]model.Channel{
		{
			model.KeyName:          "CCTV-1",
			model.KeyURL:           "http://example.com/2.m3u8",
			model.KeySourceProxyID: proxy.ID,
		},
	})
	ch.EnsureKey()

	if _, err := st.ToggleFavorite(ch); err != nil {
		t.Fatalf("ToggleFavorite: %v", err)
	}
	if err := st.RecordRecentlyPlayed("cfg-1", ch, 10); err != nil {
		t.Fatalf("RecordRecentlyPlayed: %v", err)
	}

	if _, err := st.DeleteUserProxyWithRevs(proxy.ID); err != nil {
		t.Fatalf("DeleteUserProxyWithRevs: %v", err)
	}

	favs, err := st.ListFavorites()
	if err != nil || len(favs) != 1 {
		t.Fatalf("ListFavorites: len=%d err=%v", len(favs), err)
	}
	if favs[0].Channel[model.KeySourceProxyID] != "" {
		t.Fatalf("favorite primary channel still holds deleted proxy ID: %q", favs[0].Channel[model.KeySourceProxyID])
	}
	if subs := favs[0].Channel.SubChannels(); len(subs) == 0 || subs[0][model.KeySourceProxyID] != "" {
		t.Fatalf("favorite sub-channel still holds deleted proxy ID: %+v", subs)
	}

	recs, err := st.ListRecentlyPlayed(10)
	if err != nil || len(recs) != 1 {
		t.Fatalf("ListRecentlyPlayed: len=%d err=%v", len(recs), err)
	}
	if recs[0].Channel[model.KeySourceProxyID] != "" {
		t.Fatalf("recently played primary channel still holds deleted proxy ID: %q", recs[0].Channel[model.KeySourceProxyID])
	}
	if subs := recs[0].Channel.SubChannels(); len(subs) == 0 || subs[0][model.KeySourceProxyID] != "" {
		t.Fatalf("recently played sub-channel still holds deleted proxy ID: %+v", subs)
	}
}
