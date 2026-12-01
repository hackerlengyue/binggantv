package dlna

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestOpenHomeTransportCommandsRequireOwnedEntry(t *testing.T) {
	for _, tc := range []struct {
		action string
		run    func(*Controller, context.Context) error
	}{
		{"Play", (*Controller).Play},
		{"Pause", (*Controller).Pause},
		{"SeekSecondAbsolute", func(c *Controller, ctx context.Context) error { return c.Seek(ctx, time.Minute) }},
	} {
		for _, state := range []string{"owned", "advanced", "unreachable"} {
			t.Run(tc.action+"/"+state, func(t *testing.T) {
				current := "7"
				var actions []string
				client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
					_, action, _ := strings.Cut(strings.Trim(req.Header.Get("SOAPAction"), `"`), "#")
					actions = append(actions, action)
					var reply string
					switch action {
					case "Insert":
						reply = "<NewId>7</NewId>"
					case "Id":
						if current == "" {
							return nil, errors.New("renderer offline")
						}
						reply = "<Value>" + current + "</Value>"
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(BuildSOAPEnvelope(OpenHomePlaylistServiceType, action+"Response", reply))), Request: req}, nil
				})})
				c := NewController(client)
				defer c.Close()
				c.SetPollInterval(time.Hour)
				dev := Device{ID: "uuid:" + t.Name(), OpenHomePlaylistControlURL: "http://192.0.2.10/control"}
				if err := c.Cast(t.Context(), dev, "Radio", "http://192.0.2.20/live", nil, false, nil); err != nil {
					t.Fatal(err)
				}
				actions = nil
				want := []string{"Id"}
				switch state {
				case "owned":
					want = append(want, tc.action)
				case "advanced":
					current = "8"
				case "unreachable":
					current = ""
				}
				err := tc.run(c, t.Context())
				if !slices.Equal(actions, want) {
					t.Errorf("actions = %v, want %v", actions, want)
				}
				if (err == nil) != (state == "owned") {
					t.Errorf("command error = %v for %s track", err, state)
				}
			})
		}
	}
}
