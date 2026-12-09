//go:build !(darwin && !ios && (amd64 || arm64))

package source

import (
	"net/http"
	"net/url"

	"github.com/egoist/mygo/netproxy"
)

func defaultNativeSystemProxy(req *http.Request) (*url.URL, error) {
	return netproxy.Proxy(req)
}

// InvalidateSystemProxyCaches clears any cached OS proxy settings and PAC scripts.
// Non-Darwin platforms query netproxy directly without a local proxy cache.
func InvalidateSystemProxyCaches() {}
