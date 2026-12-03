package dlna

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestWave5Review13OpenHomeInsertRejectsAmbiguousNewId covers Review #13 P2 #2:
// duplicate or nested <NewId> elements in an OpenHome Insert response must fail
// before any SeekId or Play command is issued.
func TestWave5Review13OpenHomeInsertRejectsAmbiguousNewId(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "duplicate_new_id",
			body: `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:InsertResponse xmlns:u="urn:av-openhome-org:service:Playlist:1"><NewId>41</NewId><NewId>42</NewId></u:InsertResponse></s:Body></s:Envelope>`,
		},
		{
			name: "nested_element_in_new_id",
			body: `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:InsertResponse xmlns:u="urn:av-openhome-org:service:Playlist:1"><NewId>41<extra/></NewId></u:InsertResponse></s:Body></s:Envelope>`,
		},
		{
			name: "missing_new_id",
			body: `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:InsertResponse xmlns:u="urn:av-openhome-org:service:Playlist:1"></u:InsertResponse></s:Body></s:Envelope>`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var actions []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				action := r.Header.Get("SOAPACTION")
				actions = append(actions, action)
				w.Header().Set("Content-Type", "text/xml; charset=utf-8")
				if strings.Contains(action, "#Insert\"") {
					_, _ = w.Write([]byte(tc.body))
					return
				}
				_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:OkResponse xmlns:u="urn:av-openhome-org:service:Playlist:1"/></s:Body></s:Envelope>`))
			}))
			defer srv.Close()

			client := &Client{HTTPClient: srv.Client()}
			id, err := client.OpenHomeInsert(t.Context(), srv.URL+"/playlist", 0, "http://127.0.0.1/stream.mp4", "")
			if err == nil || id != 0 {
				t.Fatalf("OpenHomeInsert(%s) = (%d, %v), want error and id=0", tc.name, id, err)
			}
			if len(actions) != 1 || !strings.Contains(actions[0], "#Insert\"") {
				t.Fatalf("unexpected actions = %v, want only Insert", actions)
			}
		})
	}
}
