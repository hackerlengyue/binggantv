package dlna

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func round61DescriptionXML(udn string) string {
	return fmt.Sprintf("<root><device><UDN>%s</UDN><friendlyName>%s</friendlyName><serviceList>"+
		"<service><serviceType>%s</serviceType><controlURL>/control</controlURL></service></serviceList></device></root>",
		udn, udn, avTransportType)
}

func round60DescriptionServer(t *testing.T, udn string, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		fmt.Fprintf(w, "<root><device><UDN>%s</UDN><friendlyName>%s</friendlyName><serviceList>"+
			"<service><serviceType>%s</serviceType><controlURL>/control</controlURL></service></serviceList></device></root>",
			udn, udn, avTransportType)
	}))
	t.Cleanup(server.Close)
	return server
}

func round58aRun(t *testing.T, receiver *Receiver) *receiverRun {
	t.Helper()
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	if receiver.run == nil {
		t.Fatal("receiver is not running")
	}
	return receiver.run
}

type round58aRoundTripper func(*http.Request) (*http.Response, error)

func (f round58aRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// pinAwareTransport marks the fake as an inert, package-test-local transport:
// it performs no I/O, so it cannot bypass a verified peer pin, and the
// enforcement path may hand it the original advertised URL. The method is
// unexported, so only types in this package can opt in; no caller-supplied
// production transport can.
func (round58aRoundTripper) pinAwareTransport() {}
